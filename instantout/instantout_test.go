package instantout

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/instantout/reservation"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightninglabs/loop/utils"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type invalidFinalSigSigner struct {
	lndclient.SignerClient
}

func (s *invalidFinalSigSigner) MuSig2CombineSig(context.Context, [32]byte,
	[][]byte) (bool, []byte, error) {

	return true, make([]byte, 64), nil
}

type cleanupTrackingSigner struct {
	lndclient.SignerClient

	cleaned [][32]byte
}

type fixedHeightLightningClient struct {
	lndclient.LightningClient

	height uint32
	err    error
}

func (c *fixedHeightLightningClient) GetInfo(context.Context) (
	*lndclient.Info, error) {

	if c.err != nil {
		return nil, c.err
	}

	return &lndclient.Info{BlockHeight: c.height}, nil
}

func (s *cleanupTrackingSigner) MuSig2Cleanup(_ context.Context,
	sessionID [32]byte) error {

	s.cleaned = append(s.cleaned, sessionID)
	return nil
}

// TestMuSig2VectorLengthValidation verifies that malformed server-controlled
// vectors are rejected before they can be indexed.
func TestMuSig2VectorLengthValidation(t *testing.T) {
	_, pubKey := btcec.PrivKeyFromBytes([]byte{1})
	instantOut := &InstantOut{
		Reservations: []*reservation.Reservation{
			{
				ClientPubkey: pubKey,
				ServerPubkey: pubKey,
				Value:        btcutil.Amount(100_000),
				Expiry:       200,
				Outpoint:     &wire.OutPoint{},
			},
		},
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	sessions := []*input.MuSig2SessionInfo{{}}

	require.NotPanics(t, func() {
		_, err := instantOut.signMusig2Tx(
			context.Background(), nil, tx, sessions, nil,
		)
		require.ErrorContains(t, err, "server nonces")
	})

	require.NotPanics(t, func() {
		_, err := instantOut.finalizeMusig2Transaction(
			context.Background(), nil, sessions, tx, nil,
		)
		require.ErrorContains(t, err, "server signatures")
	})
}

// TestFinalizeMuSig2TransactionVerifiesSignature verifies that a combined
// signature is validated locally before the transaction can be used as the
// instant-out safety net.
func TestFinalizeMuSig2TransactionVerifiesSignature(t *testing.T) {
	_, pubKey := btcec.PrivKeyFromBytes([]byte{1})
	res := &reservation.Reservation{
		ClientPubkey: pubKey,
		ServerPubkey: pubKey,
		Value:        btcutil.Amount(100_000),
		Expiry:       200,
		Outpoint:     &wire.OutPoint{},
	}
	instantOut := &InstantOut{
		Reservations: []*reservation.Reservation{res},
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: *res.Outpoint})
	tx.AddTxOut(&wire.TxOut{Value: 90_000})

	sessions := []*input.MuSig2SessionInfo{{}}
	_, err := instantOut.finalizeMusig2Transaction(
		context.Background(), &invalidFinalSigSigner{},
		sessions, tx, [][]byte{{1}},
	)
	require.ErrorContains(t, err, "invalid final MuSig2 signature")
	require.Nil(t, sessions[0])
}

// TestCleanupMuSig2Sessions verifies that all allocated sessions are released
// while nil entries from partial session creation are skipped.
func TestCleanupMuSig2Sessions(t *testing.T) {
	firstID := [32]byte{1}
	secondID := [32]byte{2}
	signer := &cleanupTrackingSigner{}

	err := cleanupMuSig2Sessions(
		t.Context(), signer, []*input.MuSig2SessionInfo{
			{SessionID: firstID}, nil, {SessionID: secondID},
		},
	)
	require.NoError(t, err)
	require.Equal(t, [][32]byte{firstID, secondID}, signer.cleaned)
}

// recordingWallet records the txs the FSM publishes. Publishing the tx with
// hash failHash fails. coopFeeErr fails the fee estimate for the coop sweep
// and relayErr fails the min relay fee query.
type recordingWallet struct {
	lndclient.WalletKitClient

	failHash   *chainhash.Hash
	coopFeeErr error
	relayErr   error
	published  []*wire.MsgTx
}

func (w *recordingWallet) PublishTransaction(_ context.Context,
	tx *wire.MsgTx, _ string) error {

	w.published = append(w.published, tx)

	txHash := tx.TxHash()
	if w.failHash != nil && *w.failHash == txHash {
		return errors.New("publish failed")
	}

	return nil
}

func (w *recordingWallet) EstimateFeeRate(_ context.Context,
	confTarget int32) (chainfee.SatPerKWeight, error) {

	if confTarget == normalConfTarget && w.coopFeeErr != nil {
		return 0, w.coopFeeErr
	}

	return chainfee.SatPerKWeight(1000), nil
}

func (w *recordingWallet) MinRelayFee(context.Context) (
	chainfee.SatPerKWeight, error) {

	if w.relayErr != nil {
		return 0, w.relayErr
	}

	return chainfee.SatPerKWeight(253), nil
}

// dummySigSigner returns a dummy signature for every raw signing request and
// empty MuSig2 sessions. Session creation fails with createErr if it is set.
type dummySigSigner struct {
	lndclient.SignerClient

	createErr error
}

func (s *dummySigSigner) MuSig2CreateSession(context.Context,
	input.MuSig2Version, *keychain.KeyLocator, [][]byte,
	...lndclient.MuSig2SessionOpts) (*input.MuSig2SessionInfo, error) {

	if s.createErr != nil {
		return nil, s.createErr
	}

	return &input.MuSig2SessionInfo{}, nil
}

func (s *dummySigSigner) MuSig2Cleanup(context.Context, [32]byte) error {
	return nil
}

func (s *dummySigSigner) SignOutputRaw(context.Context, *wire.MsgTx,
	[]*lndclient.SignDescriptor, []*wire.TxOut) ([][]byte, error) {

	return [][]byte{make([]byte, 64)}, nil
}

// confirmingNotifier confirms every tx it is asked about at once.
type confirmingNotifier struct {
	lndclient.ChainNotifierClient
}

func (n *confirmingNotifier) RegisterConfirmationsNtfn(context.Context,
	*chainhash.Hash, []byte, int32, int32,
	...lndclient.NotifierOption) (chan *chainntnfs.TxConfirmation,
	chan error, error) {

	confChan := make(chan *chainntnfs.TxConfirmation, 1)
	confChan <- &chainntnfs.TxConfirmation{BlockHeight: 101}

	return confChan, make(chan error), nil
}

// recordingReservations counts reservation unlocks.
type recordingReservations struct {
	ReservationManager

	unlocks int
}

func (m *recordingReservations) UnlockReservation(context.Context,
	reservation.ID) error {

	m.unlocks++

	return nil
}

// recordingServer signals every swap cancel request on canceled.
type recordingServer struct {
	swapserverrpc.InstantSwapServerClient

	canceled chan struct{}
}

func (c *recordingServer) CancelInstantSwap(context.Context,
	*swapserverrpc.CancelInstantSwapRequest, ...grpc.CallOption) (
	*swapserverrpc.CancelInstantSwapResponse, error) {

	c.canceled <- struct{}{}

	return &swapserverrpc.CancelInstantSwapResponse{}, nil
}

// noopStore accepts every instant out update.
type noopStore struct {
	InstantLoopOutStore
}

func (s *noopStore) UpdateInstantLoopOut(context.Context, *InstantOut) error {
	return nil
}

// newHtlcTestInstantOut returns an instant out in the given state that has a
// finalized htlc tx paying to its real htlc script on regtest.
func newHtlcTestInstantOut(t *testing.T, state fsm.StateType) *InstantOut {
	_, serverPub := btcec.PrivKeyFromBytes([]byte{1})
	_, clientPub := btcec.PrivKeyFromBytes([]byte{2})

	var preimage lntypes.Preimage
	preimage[0] = 1

	keyLocator := keychain.KeyLocator{Family: 1, Index: 1}
	instantOut := &InstantOut{
		SwapHash:         preimage.Hash(),
		swapPreimage:     preimage,
		State:            state,
		CltvExpiry:       500,
		protocolVersion:  ProtocolVersionFullReservation,
		initiationHeight: 100,
		Value:            100_000,
		clientPubkey:     clientPub,
		serverPubkey:     serverPub,
		keyLocator:       keyLocator,
		Reservations: []*reservation.Reservation{{
			ID:           reservation.ID{1},
			State:        reservation.Locked,
			ClientPubkey: clientPub,
			ServerPubkey: serverPub,
			Value:        100_000,
			Expiry:       800,
			Outpoint:     &wire.OutPoint{Hash: chainhash.Hash{1}},
			KeyLocator:   keyLocator,
		}},
	}

	htlc, err := instantOut.getHtlc(&chaincfg.RegressionNetParams)
	require.NoError(t, err)
	instantOut.sweepAddress = htlc.Address

	htlcTx := wire.NewMsgTx(2)
	htlcTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: *instantOut.Reservations[0].Outpoint,
	})
	htlcTx.AddTxOut(&wire.TxOut{
		Value:    99_000,
		PkScript: htlc.PkScript,
	})
	instantOut.finalizedHtlcTx = htlcTx

	return instantOut
}

// heldConfNotifier holds back the confirmation of the tx with hash held until
// confirm is called. It confirms every other tx at once.
type heldConfNotifier struct {
	lndclient.ChainNotifierClient

	held       chainhash.Hash
	registered chan struct{}
	confChan   chan *chainntnfs.TxConfirmation
	blockChan  chan int32
	spendChan  chan *chainntnfs.SpendDetail

	mu        sync.Mutex
	confirmed bool
}

func newHeldConfNotifier(held chainhash.Hash) *heldConfNotifier {
	return &heldConfNotifier{
		held:       held,
		registered: make(chan struct{}, 1),
		confChan:   make(chan *chainntnfs.TxConfirmation, 1),
		blockChan:  make(chan int32),
		spendChan:  make(chan *chainntnfs.SpendDetail),
	}
}

func (n *heldConfNotifier) RegisterConfirmationsNtfn(ctx context.Context,
	txid *chainhash.Hash, pkScript []byte, numConfs, heightHint int32,
	opts ...lndclient.NotifierOption) (chan *chainntnfs.TxConfirmation,
	chan error, error) {

	if *txid != n.held {
		return (&confirmingNotifier{}).RegisterConfirmationsNtfn(
			ctx, txid, pkScript, numConfs, heightHint, opts...,
		)
	}

	select {
	case n.registered <- struct{}{}:
	default:
	}

	return n.confChan, make(chan error), nil
}

// confirm confirms the held tx.
func (n *heldConfNotifier) confirm() {
	n.mu.Lock()
	n.confirmed = true
	n.mu.Unlock()

	n.confChan <- &chainntnfs.TxConfirmation{BlockHeight: 101}
}

// isConfirmed returns whether the tx with the given hash confirmed.
func (n *heldConfNotifier) isConfirmed(hash chainhash.Hash) bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return hash != n.held || n.confirmed
}

// RegisterBlockEpochNtfn returns a channel that never delivers a block.
func (n *confirmingNotifier) RegisterBlockEpochNtfn(context.Context) (
	chan int32, chan error, error) {

	return make(chan int32), make(chan error), nil
}

// RegisterSpendNtfn returns a channel that never delivers a spend.
func (n *confirmingNotifier) RegisterSpendNtfn(context.Context,
	*wire.OutPoint, []byte, int32, ...lndclient.NotifierOption) (
	chan *chainntnfs.SpendDetail, chan error, error) {

	return make(chan *chainntnfs.SpendDetail), make(chan error), nil
}

// RegisterBlockEpochNtfn returns the channel the test sends blocks on.
func (n *heldConfNotifier) RegisterBlockEpochNtfn(context.Context) (
	chan int32, chan error, error) {

	return n.blockChan, make(chan error), nil
}

// RegisterSpendNtfn returns the channel the test sends spends on.
func (n *heldConfNotifier) RegisterSpendNtfn(context.Context,
	*wire.OutPoint, []byte, int32, ...lndclient.NotifierOption) (
	chan *chainntnfs.SpendDetail, chan error, error) {

	return n.spendChan, make(chan error), nil
}

// finalityWallet is a recordingWallet that rejects a tx which spends an
// output of an unconfirmed tx. bitcoind rejects the htlc sweep like that
// before the htlc tx confirmed, because of the sweep's relative timelock.
type finalityWallet struct {
	*recordingWallet

	isConfirmed func(chainhash.Hash) bool
}

func (w *finalityWallet) PublishTransaction(ctx context.Context,
	tx *wire.MsgTx, label string) error {

	err := w.recordingWallet.PublishTransaction(ctx, tx, label)
	if err != nil {
		return err
	}

	for _, txIn := range tx.TxIn {
		if !w.isConfirmed(txIn.PreviousOutPoint.Hash) {
			return errors.New("non-BIP68-final")
		}
	}

	return nil
}

// TestFailedHtlcSweepRecoveryRepublishesHtlc verifies that recovery from
// FailedHtlcSweep publishes the htlc tx again and publishes the htlc sweep
// once the htlc tx confirmed, and that a failed republish does not stop the
// sweep.
func TestFailedHtlcSweepRecoveryRepublishesHtlc(t *testing.T) {
	tests := []struct {
		name            string
		failHtlcPublish bool
	}{
		{
			name: "htlc republish succeeds",
		},
		{
			name:            "htlc republish fails",
			failHtlcPublish: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			instantOut := newHtlcTestInstantOut(t, FailedHtlcSweep)
			htlcHash := instantOut.finalizedHtlcTx.TxHash()

			notifier := newHeldConfNotifier(htlcHash)
			wallet := &finalityWallet{
				recordingWallet: &recordingWallet{},
				isConfirmed:     notifier.isConfirmed,
			}
			if tc.failHtlcPublish {
				wallet.failHash = &htlcHash
			}

			lndClient := &fixedHeightLightningClient{height: 100}
			instantOutFSM, err := NewFSMFromInstantOut(&Config{
				Store:         &noopStore{},
				LndClient:     lndClient,
				Wallet:        wallet,
				Signer:        &dummySigSigner{},
				ChainNotifier: notifier,
				Network:       &chaincfg.RegressionNetParams,
			}, instantOut)
			require.NoError(t, err)

			errChan := make(chan error, 1)
			go func() {
				errChan <- instantOutFSM.SendEvent(
					t.Context(), OnRecover,
					&RecoverInstantOutCtx{},
				)
			}()

			// Recovery waits for the htlc tx to confirm.
			select {
			case <-notifier.registered:

			case err := <-errChan:
				t.Fatalf("recovery ended in %v (err %v) "+
					"before the htlc tx confirmed",
					instantOutFSM.InstantOut.State, err)

			case <-time.After(5 * time.Second):
				t.Fatal("recovery did not wait for the htlc tx")
			}

			// Recovery must not go on before the htlc tx
			// confirmed.
			select {
			case err := <-errChan:
				t.Fatalf("recovery ended in %v (err %v) "+
					"before the htlc tx confirmed",
					instantOutFSM.InstantOut.State, err)

			case <-time.After(100 * time.Millisecond):
			}

			// Only the htlc tx went out so far.
			require.Len(t, wallet.published, 1)
			require.Equal(t, htlcHash, wallet.published[0].TxHash())

			// If the republish failed, the htlc tx can still
			// confirm, for example because the server published it.
			notifier.confirm()

			select {
			case err := <-errChan:
				require.NoError(t, err)

			case <-time.After(5 * time.Second):
				t.Fatal("recovery did not finish")
			}

			// The sweep that spends the htlc tx follows.
			require.Len(t, wallet.published, 2)
			sweepIn := wallet.published[1].TxIn[0]
			require.Equal(
				t, htlcHash, sweepIn.PreviousOutPoint.Hash,
			)
			require.Equal(
				t, FinishedHtlcPreimageSweep,
				instantOutFSM.InstantOut.State,
			)
		})
	}
}

// TestPushPreimagePrePushFailure verifies that a failure before the preimage
// push falls back to the htlc on recovery, since the preimage may already be
// with the server, and that outside recovery it still unlocks the
// reservations and fails the swap.
func TestPushPreimagePrePushFailure(t *testing.T) {
	errTest := errors.New("test error")

	tests := []struct {
		name       string
		recovering bool
		createErr  error
		coopFeeErr error
		relayErr   error
	}{
		{
			name:       "recovery musig2 session fails",
			recovering: true,
			createErr:  errTest,
		},
		{
			name:       "recovery fee estimate fails",
			recovering: true,
			coopFeeErr: errTest,
		},
		{
			name:       "recovery min relay fee fails",
			recovering: true,
			relayErr:   errTest,
		},
		{
			name:      "no recovery musig2 session fails",
			createErr: errTest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Recovery enters PushPreimage from its stored state,
			// the normal flow from BuildHtlc.
			startState := BuildHtlc
			event := OnHtlcSigReceived
			var eventCtx fsm.EventContext
			if tc.recovering {
				startState = PushPreimage
				event = OnRecover
				eventCtx = &RecoverInstantOutCtx{}
			}

			instantOut := newHtlcTestInstantOut(t, startState)
			htlcHash := instantOut.finalizedHtlcTx.TxHash()

			wallet := &recordingWallet{
				coopFeeErr: tc.coopFeeErr,
				relayErr:   tc.relayErr,
			}
			reservations := &recordingReservations{}
			server := &recordingServer{
				canceled: make(chan struct{}, 1),
			}

			lndClient := &fixedHeightLightningClient{height: 100}
			network := &chaincfg.RegressionNetParams
			instantOutFSM, err := NewFSMFromInstantOut(&Config{
				Store:     &noopStore{},
				LndClient: lndClient,
				Wallet:    wallet,
				Signer: &dummySigSigner{
					createErr: tc.createErr,
				},
				ChainNotifier:      &confirmingNotifier{},
				InstantOutClient:   server,
				ReservationManager: reservations,
				Network:            network,
			}, instantOut)
			require.NoError(t, err)

			err = instantOutFSM.SendEvent(
				t.Context(), event, eventCtx,
			)
			require.NoError(t, err)

			finalState := instantOutFSM.InstantOut.State
			if !tc.recovering {
				require.Equal(t, Failed, finalState)
				require.Equal(t, 1, reservations.unlocks)
				require.Empty(t, wallet.published)

				select {
				case <-server.canceled:
				case <-time.After(5 * time.Second):
					t.Fatal("swap not canceled")
				}

				return
			}

			// The swap falls back to the htlc and sweeps it.
			require.Equal(t, FinishedHtlcPreimageSweep, finalState)
			require.Zero(t, reservations.unlocks)
			require.NotEmpty(t, wallet.published)
			require.Equal(t, htlcHash, wallet.published[0].TxHash())
			require.ErrorIs(
				t, instantOutFSM.LastActionError, errTest,
			)

			select {
			case <-server.canceled:
				t.Fatal("swap canceled")
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// TestPushPreimageRejectsExpiringReservation verifies that recovery takes the
// on-chain fallback before revealing the preimage when a reservation is too
// close to its server-controlled timeout.
func TestPushPreimageRejectsExpiringReservation(t *testing.T) {
	instantOutFSM := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			LndClient: &fixedHeightLightningClient{height: 100},
		},
		InstantOut: &InstantOut{
			CltvExpiry: 200,
			Reservations: []*reservation.Reservation{
				{
					ID:     reservation.ID{1},
					Expiry: 139,
				},
			},
		},
	}

	event := instantOutFSM.PushPreimageAction(
		t.Context(), &RecoverInstantOutCtx{},
	)
	require.Equal(t, OnErrorPublishHtlc, event)
	require.ErrorContains(
		t, instantOutFSM.LastActionError, "before recovery safety height",
	)
}

// TestPushPreimageRejectsExpiringHtlc verifies that recovery uses a fresh
// chain height and leaves time to confirm both fallback transactions.
func TestPushPreimageRejectsExpiringHtlc(t *testing.T) {
	instantOutFSM := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			LndClient: &fixedHeightLightningClient{height: 100},
		},
		InstantOut: &InstantOut{
			CltvExpiry: 105,
			Reservations: []*reservation.Reservation{
				{
					ID:     reservation.ID{1},
					Expiry: 200,
				},
			},
		},
	}

	event := instantOutFSM.PushPreimageAction(
		t.Context(), &RecoverInstantOutCtx{},
	)
	require.Equal(t, OnErrorPublishHtlc, event)
	require.ErrorContains(
		t, instantOutFSM.LastActionError,
		"instant out HTLC expires at height 105",
	)
}

// TestValidateInstantOutInvoiceAmount verifies enforcement of the fee cap at
// millisatoshi precision.
func TestValidateInstantOutInvoiceAmount(t *testing.T) {
	const swapAmount = btcutil.Amount(100_000)

	maxSwapFee := btcutil.Amount(200)
	zeroSwapFee := btcutil.Amount(0)
	negativeSwapFee := btcutil.Amount(-1)

	tests := []struct {
		name          string
		invoiceAmount lnwire.MilliSatoshi
		maxSwapFee    btcutil.Amount
		expectErr     bool
	}{
		{
			name: "exact fee cap",
			invoiceAmount: lnwire.NewMSatFromSatoshis(
				swapAmount + maxSwapFee,
			),
			maxSwapFee: maxSwapFee,
		},
		{
			name: "one millisatoshi over fee cap",
			invoiceAmount: lnwire.NewMSatFromSatoshis(
				swapAmount+maxSwapFee,
			) + 1,
			maxSwapFee: maxSwapFee,
			expectErr:  true,
		},
		{
			name: "discounted invoice",
			invoiceAmount: lnwire.NewMSatFromSatoshis(
				swapAmount - 1,
			),
			maxSwapFee: zeroSwapFee,
		},
		{
			name: "negative cap",
			invoiceAmount: lnwire.NewMSatFromSatoshis(
				swapAmount,
			),
			maxSwapFee: negativeSwapFee,
			expectErr:  true,
		},
		{
			name:          "swap fee exceeds signed range",
			invoiceAmount: lnwire.MaxMilliSatoshi,
			maxSwapFee:    maxSwapFee,
			expectErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateInstantOutInvoiceAmount(
				tc.invoiceAmount, swapAmount, tc.maxSwapFee,
			)
			if tc.expectErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
		})
	}
}

// TestNewInstantOutRejectsNegativeMaxSwapFee verifies that callers cannot
// initiate an instant out with a negative maximum swap fee.
func TestNewInstantOutRejectsNegativeMaxSwapFee(t *testing.T) {
	// An unconfigured manager verifies that fee validation happens before
	// any manager dependencies are accessed.
	manager := &Manager{}

	_, err := manager.NewInstantOut(t.Context(), nil, "", -1)
	require.ErrorContains(t, err, "maximum swap fee must not be negative")
}

// TestNewInstantOutRejectsUnsupportedDestAddr verifies that an instant out
// cannot pay to a destination type that loop out rejects.
func TestNewInstantOutRejectsUnsupportedDestAddr(t *testing.T) {
	tests := []struct {
		name string
		addr string
	}{
		{
			// The compressed secp256k1 generator point.
			name: "raw public key",
			addr: "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce" +
				"28d959f2815b16f81798",
		},
		{
			// Anyone can spend a pay-to-anchor output.
			name: "pay to anchor",
			addr: "bc1pfeessrawgf",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// A manager that only knows the network verifies that
			// the destination is rejected before the swap starts.
			manager := &Manager{
				cfg: &Config{Network: &chaincfg.MainNetParams},
			}

			_, err := manager.NewInstantOut(
				t.Context(), nil, test.addr, 0,
			)
			require.ErrorContains(
				t, err, "unsupported destination address type",
			)
			require.Empty(t, manager.activeInstantOuts)
		})
	}
}

// TestNewInstantOutRejectsWrongNetworkDestAddr verifies that an instant out
// cannot pay to an address of another network.
func TestNewInstantOutRejectsWrongNetworkDestAddr(t *testing.T) {
	addr, err := btcaddr.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.TestNet3Params,
	)
	require.NoError(t, err)

	// A manager that only knows the network verifies that the destination
	// is rejected before the swap starts.
	manager := &Manager{cfg: &Config{Network: &chaincfg.MainNetParams}}

	_, err = manager.NewInstantOut(
		t.Context(), nil, addr.EncodeAddress(), 0,
	)
	require.ErrorIs(t, err, utils.ErrWrongNetwork)
	require.Empty(t, manager.activeInstantOuts)
}

// signalingWallet is a finalityWallet that also sends every tx it publishes
// on publishedChan.
type signalingWallet struct {
	*finalityWallet

	publishedChan chan *wire.MsgTx
}

func (w *signalingWallet) PublishTransaction(ctx context.Context,
	tx *wire.MsgTx, label string) error {

	err := w.finalityWallet.PublishTransaction(ctx, tx, label)
	w.publishedChan <- tx

	return err
}

// startHtlcSweepRecovery recovers an instant out in FailedHtlcSweep in the
// background. It returns the FSM, its notifier and wallet and a channel with
// the result of the recovery.
func startHtlcSweepRecovery(t *testing.T) (*FSM, *heldConfNotifier,
	*signalingWallet, chan error) {

	instantOut := newHtlcTestInstantOut(t, FailedHtlcSweep)
	htlcHash := instantOut.finalizedHtlcTx.TxHash()

	notifier := newHeldConfNotifier(htlcHash)
	wallet := &signalingWallet{
		finalityWallet: &finalityWallet{
			recordingWallet: &recordingWallet{
				failHash: &htlcHash,
			},
			isConfirmed: notifier.isConfirmed,
		},
		publishedChan: make(chan *wire.MsgTx, 10),
	}

	instantOutFSM, err := NewFSMFromInstantOut(&Config{
		Store:         &noopStore{},
		LndClient:     &fixedHeightLightningClient{height: 100},
		Wallet:        wallet,
		Signer:        &dummySigSigner{},
		ChainNotifier: notifier,
		Network:       &chaincfg.RegressionNetParams,
	}, instantOut)
	require.NoError(t, err)

	errChan := make(chan error, 1)
	go func() {
		errChan <- instantOutFSM.SendEvent(
			t.Context(), OnRecover, &RecoverInstantOutCtx{},
		)
	}()

	return instantOutFSM, notifier, wallet, errChan
}

// requirePublished waits for the wallet to publish a tx and returns it.
func requirePublished(t *testing.T, wallet *signalingWallet) *wire.MsgTx {
	select {
	case tx := <-wallet.publishedChan:
		return tx

	case <-time.After(5 * time.Second):
		t.Fatal("no tx published")
		return nil
	}
}

// TestHtlcSweepRecoveryRepublishesHtlcEachBlock verifies that recovery from
// FailedHtlcSweep publishes the htlc tx again on every new block until it
// confirms, ignores the htlc tx's own spend of the reservation output, and
// then publishes the htlc sweep.
func TestHtlcSweepRecoveryRepublishesHtlcEachBlock(t *testing.T) {
	instantOutFSM, notifier, wallet, errChan := startHtlcSweepRecovery(t)
	htlcHash := instantOutFSM.InstantOut.finalizedHtlcTx.TxHash()

	// The first publish is rejected, as lnd rejects a tx below the min
	// mempool fee.
	require.Equal(t, htlcHash, requirePublished(t, wallet).TxHash())

	for height := int32(101); height < 104; height++ {
		select {
		case notifier.blockChan <- height:

		case <-time.After(5 * time.Second):
			t.Fatalf("block %d not received", height)
		}

		tx := requirePublished(t, wallet)
		require.Equal(t, htlcHash, tx.TxHash())
	}

	// The htlc tx spending the reservation output does not stop the wait.
	reservationOutpoint := instantOutFSM.InstantOut.finalizedHtlcTx.
		TxIn[0].PreviousOutPoint
	select {
	case notifier.spendChan <- &chainntnfs.SpendDetail{
		SpentOutPoint: &reservationOutpoint,
		SpenderTxHash: &htlcHash,
	}:

	case <-time.After(5 * time.Second):
		t.Fatal("spend not received")
	}

	select {
	case err := <-errChan:
		t.Fatalf("recovery ended in %v (err %v) after the htlc spend",
			instantOutFSM.InstantOut.State, err)

	case <-time.After(100 * time.Millisecond):
	}

	notifier.confirm()

	sweepTx := requirePublished(t, wallet)
	require.Equal(t, htlcHash, sweepTx.TxIn[0].PreviousOutPoint.Hash)

	select {
	case err := <-errChan:
		require.NoError(t, err)

	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not finish")
	}

	require.Equal(
		t, FinishedHtlcPreimageSweep, instantOutFSM.InstantOut.State,
	)
}

// TestHtlcSweepRecoveryReservationSpentByOtherTx verifies that recovery from
// FailedHtlcSweep stops waiting for the htlc tx and returns to
// FailedHtlcSweep if another tx spent a reservation output.
func TestHtlcSweepRecoveryReservationSpentByOtherTx(t *testing.T) {
	instantOutFSM, notifier, wallet, errChan := startHtlcSweepRecovery(t)
	htlcTx := instantOutFSM.InstantOut.finalizedHtlcTx
	htlcHash := htlcTx.TxHash()
	reservationOutpoint := htlcTx.TxIn[0].PreviousOutPoint

	require.Equal(t, htlcHash, requirePublished(t, wallet).TxHash())

	sendSpend := func(spender chainhash.Hash) {
		select {
		case notifier.spendChan <- &chainntnfs.SpendDetail{
			SpentOutPoint: &reservationOutpoint,
			SpenderTxHash: &spender,
		}:

		case <-time.After(5 * time.Second):
			t.Fatal("spend not received")
		}
	}

	// A spend by another tx, such as the sweepless sweep, means the htlc
	// tx can never confirm.
	sendSpend(chainhash.Hash{2})

	select {
	case err := <-errChan:
		require.NoError(t, err)

	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not stop")
	}

	require.Equal(t, FailedHtlcSweep, instantOutFSM.InstantOut.State)
	require.ErrorContains(
		t, instantOutFSM.LastActionError, "not by the htlc tx",
	)
	require.Empty(t, wallet.publishedChan)
}
