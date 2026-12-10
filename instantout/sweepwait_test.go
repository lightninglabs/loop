package instantout

import (
	"context"
	"errors"
	"testing"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/instantout/reservation"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
)

const sweepWaitTimeout = 5 * time.Second

// sweepWaitNotifier lets a test drive the notifications of the sweepless
// sweep wait state. Like lndclient, every registration reports the context
// error on its error channel once its context is canceled.
type sweepWaitNotifier struct {
	lndclient.ChainNotifierClient

	confs     chan *chainntnfs.TxConfirmation
	confErrs  chan error
	blocks    chan int32
	epochErrs chan error
	spends    chan *chainntnfs.SpendDetail
	spendErrs chan error
	spendRegs chan *wire.OutPoint

	// confRegErr, epochRegErr and spendRegErr, if set, fail the
	// registration of that notification.
	confRegErr  error
	epochRegErr error
	spendRegErr error
}

func newSweepWaitNotifier() *sweepWaitNotifier {
	return &sweepWaitNotifier{
		confs:     make(chan *chainntnfs.TxConfirmation),
		confErrs:  make(chan error),
		blocks:    make(chan int32),
		epochErrs: make(chan error),
		spends:    make(chan *chainntnfs.SpendDetail),
		spendErrs: make(chan error),
		spendRegs: make(chan *wire.OutPoint, 10),
	}
}

// forward sends the next test value, or the next test error or, on shutdown,
// the context error to errChan. It returns false once it sent an error.
func forward[T any](ctx context.Context, from <-chan T, errs <-chan error,
	to chan<- T, errChan chan<- error) bool {

	select {
	case v := <-from:
		select {
		case to <- v:
			return true

		case <-ctx.Done():
			errChan <- ctx.Err()
		}

	case err := <-errs:
		errChan <- err

	case <-ctx.Done():
		errChan <- ctx.Err()
	}

	return false
}

func (n *sweepWaitNotifier) RegisterConfirmationsNtfn(ctx context.Context,
	_ *chainhash.Hash, _ []byte, _, _ int32,
	_ ...lndclient.NotifierOption) (chan *chainntnfs.TxConfirmation,
	chan error, error) {

	if n.confRegErr != nil {
		return nil, nil, n.confRegErr
	}

	confChan := make(chan *chainntnfs.TxConfirmation)
	errChan := make(chan error, 1)
	go func() {
		select {
		case err := <-n.confErrs:
			errChan <- err

		case conf := <-n.confs:
			confChan <- conf

		case <-ctx.Done():
			errChan <- ctx.Err()
		}
	}()

	return confChan, errChan, nil
}

func (n *sweepWaitNotifier) RegisterBlockEpochNtfn(ctx context.Context) (
	chan int32, chan error, error) {

	if n.epochRegErr != nil {
		return nil, nil, n.epochRegErr
	}

	blockChan := make(chan int32)
	errChan := make(chan error, 1)
	go func() {
		for {
			ok := forward(
				ctx, n.blocks, n.epochErrs, blockChan, errChan,
			)
			if !ok {
				return
			}
		}
	}()

	return blockChan, errChan, nil
}

func (n *sweepWaitNotifier) RegisterSpendNtfn(ctx context.Context,
	outpoint *wire.OutPoint, _ []byte, _ int32,
	_ ...lndclient.NotifierOption) (chan *chainntnfs.SpendDetail,
	chan error, error) {

	if n.spendRegErr != nil {
		return nil, nil, n.spendRegErr
	}

	n.spendRegs <- outpoint

	spendChan := make(chan *chainntnfs.SpendDetail)
	errChan := make(chan error, 1)
	go forward(ctx, n.spends, n.spendErrs, spendChan, errChan)

	return spendChan, errChan, nil
}

// sweepWaitWallet records every transaction the client publishes.
type sweepWaitWallet struct {
	lndclient.WalletKitClient

	published chan *wire.MsgTx
}

func (w *sweepWaitWallet) PublishTransaction(_ context.Context,
	tx *wire.MsgTx, _ string) error {

	w.published <- tx

	return nil
}

func (w *sweepWaitWallet) EstimateFeeRate(context.Context, int32) (
	chainfee.SatPerKWeight, error) {

	return chainfee.SatPerKWeight(1000), nil
}

// sweepWaitSigner returns a dummy signature for the htlc sweep.
type sweepWaitSigner struct {
	lndclient.SignerClient
}

func (s *sweepWaitSigner) SignOutputRaw(_ context.Context, _ *wire.MsgTx,
	descs []*lndclient.SignDescriptor, _ []*wire.TxOut) ([][]byte,
	error) {

	sigs := make([][]byte, len(descs))
	for i := range descs {
		sigs[i] = make([]byte, 64)
	}

	return sigs, nil
}

type sweepWaitStore struct {
	InstantLoopOutStore
}

func (s *sweepWaitStore) UpdateInstantLoopOut(context.Context,
	*InstantOut) error {

	return nil
}

// sweepWaitFixture is an instant out that has revealed its preimage and
// published its sweepless sweep.
type sweepWaitFixture struct {
	fsm      *FSM
	notifier *sweepWaitNotifier
	wallet   *sweepWaitWallet
	sweepTx  *wire.MsgTx
	htlcTx   *wire.MsgTx
}

func newSweepWaitFixture(t *testing.T, cltvExpiry int32,
	resExpiry uint32) *sweepWaitFixture {

	t.Helper()

	_, clientKey := btcec.PrivKeyFromBytes([]byte{1})
	_, serverKey := btcec.PrivKeyFromBytes([]byte{2})

	sweepAddr, err := btcaddr.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	sweepPkScript, err := txscript.PayToAddrScript(sweepAddr)
	require.NoError(t, err)

	res := &reservation.Reservation{
		ID:               reservation.ID{1},
		ClientPubkey:     clientKey,
		ServerPubkey:     serverKey,
		Value:            100_000,
		Expiry:           resExpiry,
		Outpoint:         &wire.OutPoint{Hash: chainhash.Hash{1}},
		InitiationHeight: 50,
	}

	htlcTx := wire.NewMsgTx(2)
	htlcTx.AddTxIn(&wire.TxIn{PreviousOutPoint: *res.Outpoint})
	htlcTx.AddTxOut(&wire.TxOut{Value: 99_000, PkScript: []byte{0x51}})

	sweepTx := wire.NewMsgTx(2)
	sweepTx.AddTxIn(&wire.TxIn{PreviousOutPoint: *res.Outpoint})
	sweepTx.AddTxOut(&wire.TxOut{Value: 99_500, PkScript: sweepPkScript})
	sweepTxHash := sweepTx.TxHash()

	preimage := lntypes.Preimage{7}
	notifier := newSweepWaitNotifier()
	wallet := &sweepWaitWallet{published: make(chan *wire.MsgTx, 10)}

	cfg := &Config{
		Store:         &sweepWaitStore{},
		ChainNotifier: notifier,
		Wallet:        wallet,
		Signer:        &sweepWaitSigner{},
		LndClient:     &fixedHeightLightningClient{height: 300},
		Network:       &chaincfg.RegressionNetParams,
	}

	instantOut := &InstantOut{
		SwapHash:                  preimage.Hash(),
		swapPreimage:              preimage,
		State:                     WaitForSweeplessSweepConfirmed,
		protocolVersion:           ProtocolVersionFullReservation,
		CltvExpiry:                cltvExpiry,
		Reservations:              []*reservation.Reservation{res},
		Value:                     res.Value,
		clientPubkey:              clientKey,
		serverPubkey:              serverKey,
		sweepAddress:              sweepAddr,
		finalizedHtlcTx:           htlcTx,
		FinalizedSweeplessSweepTx: sweepTx,
		SweepTxHash:               &sweepTxHash,
		initiationHeight:          50,
	}

	instantOutFSM, err := NewFSMFromInstantOut(cfg, instantOut)
	require.NoError(t, err)

	return &sweepWaitFixture{
		fsm:      instantOutFSM,
		notifier: notifier,
		wallet:   wallet,
		sweepTx:  sweepTx,
		htlcTx:   htlcTx,
	}
}

// runWait runs the wait action in the background and returns its event.
func (f *sweepWaitFixture) runWait(ctx context.Context) chan fsm.EventType {
	result := make(chan fsm.EventType, 1)
	go func() {
		result <- f.fsm.WaitForSweeplessSweepConfirmedAction(ctx, nil)
	}()

	return result
}

func send[T any](t *testing.T, c chan<- T, v T) {
	t.Helper()

	select {
	case c <- v:

	case <-time.After(sweepWaitTimeout):
		t.Fatalf("timeout sending %T", v)
	}
}

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()

	select {
	case v := <-c:
		return v

	case <-time.After(sweepWaitTimeout):
		t.Fatalf("timeout waiting for %T", *new(T))

		return *new(T)
	}
}

// TestSweeplessSweepWaitErrors checks that an error retries the wait, while a
// shutdown leaves the swap in the wait state. The wait state has no OnError
// transition, so it never falls back to PublishHtlc, which would publish the
// htlc tx without checking the htlc expiry.
func TestSweeplessSweepWaitErrors(t *testing.T) {
	errTest := errors.New("notifier down")

	tests := []struct {
		name string

		// setup runs before the wait starts.
		setup func(f *sweepWaitFixture)

		// inject runs once the wait has started.
		inject func(t *testing.T, f *sweepWaitFixture)

		shutdown  bool
		wantEvent fsm.EventType
	}{
		{
			name: "invalid sweep address",
			setup: func(f *sweepWaitFixture) {
				f.fsm.InstantOut.sweepAddress = nil
			},
			wantEvent: OnRecover,
		},
		{
			name: "conf registration error",
			setup: func(f *sweepWaitFixture) {
				f.notifier.confRegErr = errTest
			},
			wantEvent: OnRecover,
		},
		{
			name: "conf error",
			inject: func(t *testing.T, f *sweepWaitFixture) {
				send(t, f.notifier.confErrs, errTest)
			},
			wantEvent: OnRecover,
		},
		{
			name:      "shutdown",
			shutdown:  true,
			wantEvent: fsm.NoOp,
		},
	}

	retryDelay := sweepWaitRetryDelay
	sweepWaitRetryDelay = 0
	t.Cleanup(func() {
		sweepWaitRetryDelay = retryDelay
	})

	states := (&FSM{}).GetV1ReservationStates()
	transitions := states[WaitForSweeplessSweepConfirmed].Transitions
	require.NotContains(t, transitions, fsm.OnError)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepWaitFixture(t, 400, 440)
			if tc.setup != nil {
				tc.setup(f)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			result := f.runWait(ctx)
			if tc.inject != nil {
				tc.inject(t, f)
			}
			if tc.shutdown {
				cancel()
			}

			event := receive(t, result)
			require.Equal(t, tc.wantEvent, event)
			require.Empty(t, f.wallet.published)

			if event == fsm.NoOp {
				return
			}

			require.Equal(
				t, WaitForSweeplessSweepConfirmed,
				transitions[event],
			)
		})
	}
}
