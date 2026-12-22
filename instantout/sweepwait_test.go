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

// publishedInputs returns the inputs of all txs published so far.
func publishedInputs(w *sweepWaitWallet) []wire.OutPoint {
	var inputs []wire.OutPoint
	for {
		select {
		case tx := <-w.published:
			for _, txIn := range tx.TxIn {
				inputs = append(inputs, txIn.PreviousOutPoint)
			}

		default:
			return inputs
		}
	}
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
			name: "spend registration error",
			setup: func(f *sweepWaitFixture) {
				f.notifier.spendRegErr = errTest
			},
			wantEvent: OnRecover,
		},
		{
			name: "spend error",
			inject: func(t *testing.T, f *sweepWaitFixture) {
				send(t, f.notifier.spendErrs, errTest)
			},
			wantEvent: OnRecover,
		},
		{
			name: "epoch registration error",
			setup: func(f *sweepWaitFixture) {
				f.notifier.epochRegErr = errTest
			},
			wantEvent: OnRecover,
		},
		{
			name: "epoch error",
			inject: func(t *testing.T, f *sweepWaitFixture) {
				send(t, f.notifier.epochErrs, errTest)
			},
			wantEvent: OnRecover,
		},
		{
			name: "nil spend",
			inject: func(t *testing.T, f *sweepWaitFixture) {
				send(t, f.notifier.spends, nil)
			},
			wantEvent: OnRecover,
		},
		{
			name: "spend without tx",
			inject: func(t *testing.T, f *sweepWaitFixture) {
				send(
					t, f.notifier.spends,
					&chainntnfs.SpendDetail{},
				)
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

// TestSweeplessSweepWaitSpends checks how a confirmed spend of the
// reservation outpoint ends the wait.
func TestSweeplessSweepWaitSpends(t *testing.T) {
	tests := []struct {
		name string

		// spender returns the tx that spends the reservation.
		spender func(f *sweepWaitFixture) *wire.MsgTx

		wantState fsm.StateType
	}{
		{
			// The server replaced our sweep with the htlc tx.
			name: "htlc tx",
			spender: func(f *sweepWaitFixture) *wire.MsgTx {
				return f.htlcTx
			},
			wantState: WaitForHtlcSweepConfirmed,
		},
		{
			// A sweep with another hash than SweepTxHash that
			// spends the reservation through the key path and
			// pays to our sweep address.
			name: "our sweep",
			spender: func(f *sweepWaitFixture) *wire.MsgTx {
				tx := f.sweepTx.Copy()
				tx.TxOut[0].Value--
				tx.TxIn[0].Witness = wire.TxWitness{
					make([]byte, 64),
				}

				return tx
			},
			wantState: FinishedSweeplessSweep,
		},
		{
			// The server spends the reservation through the
			// expiry leaf and pays something to our address.
			name: "expiry leaf paying to our address",
			spender: func(f *sweepWaitFixture) *wire.MsgTx {
				tx := f.sweepTx.Copy()
				tx.TxIn[0].Witness = wire.TxWitness{
					make([]byte, 64), {0x51},
					make([]byte, 33),
				}

				return tx
			},
			wantState: Failed,
		},
		{
			name: "unknown tx",
			spender: func(f *sweepWaitFixture) *wire.MsgTx {
				tx := f.htlcTx.Copy()
				tx.TxOut[0].Value--

				return tx
			},
			wantState: Failed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepWaitFixture(t, 400, 440)
			res := f.fsm.InstantOut.Reservations[0]

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			go func() {
				_ = f.fsm.SendEvent(
					ctx, OnRecover,
					&RecoverInstantOutCtx{},
				)
			}()

			outpoint := receive(t, f.notifier.spendRegs)
			require.Equal(t, res.Outpoint, outpoint)

			spendTx := tc.spender(f)
			spendTxHash := spendTx.TxHash()
			send(t, f.notifier.spends, &chainntnfs.SpendDetail{
				SpentOutPoint:  res.Outpoint,
				SpenderTxHash:  &spendTxHash,
				SpendingTx:     spendTx,
				SpendingHeight: 350,
			})

			err := f.fsm.DefaultObserver.WaitForState(
				ctx, sweepWaitTimeout, tc.wantState,
			)
			require.NoError(t, err)

			switch tc.wantState {
			// We swept the htlc output with the preimage.
			case WaitForHtlcSweepConfirmed:
				htlcOutpoint := wire.OutPoint{
					Hash: f.htlcTx.TxHash(),
				}
				require.Contains(
					t, publishedInputs(f.wallet),
					htlcOutpoint,
				)

			case FinishedSweeplessSweep:
				require.Equal(
					t, spendTxHash,
					*f.fsm.InstantOut.SweepTxHash,
				)
				require.EqualValues(
					t, 350, f.fsm.InstantOut.
						sweepConfirmationHeight,
				)
				require.Empty(t, f.wallet.published)

			// We did not publish the htlc tx or anything else.
			case Failed:
				require.Empty(t, f.wallet.published)
			}
		})
	}
}

// addReservation adds a second reservation to the instant out, and as the
// second input to its sweep and htlc tx.
func (f *sweepWaitFixture) addReservation() *reservation.Reservation {
	res := *f.fsm.InstantOut.Reservations[0]
	res.ID = reservation.ID{2}
	res.Outpoint = &wire.OutPoint{Hash: chainhash.Hash{2}}

	f.fsm.InstantOut.Reservations = append(
		f.fsm.InstantOut.Reservations, &res,
	)
	f.sweepTx.AddTxIn(&wire.TxIn{PreviousOutPoint: *res.Outpoint})
	f.htlcTx.AddTxIn(&wire.TxIn{PreviousOutPoint: *res.Outpoint})

	sweepTxHash := f.sweepTx.TxHash()
	f.fsm.InstantOut.SweepTxHash = &sweepTxHash

	return &res
}

// TestSweeplessSweepWaitSpendInputIndex checks that a spend only counts as
// our sweep if the input that spends the reservation, not another input of
// the spending tx, is a key path spend.
func TestSweeplessSweepWaitSpendInputIndex(t *testing.T) {
	keyPath := wire.TxWitness{make([]byte, 64)}
	expiryLeaf := wire.TxWitness{
		make([]byte, 64), {0x51}, make([]byte, 33),
	}

	tests := []struct {
		name string

		// spender returns the tx that spends the second reservation
		// and the index of the input that spends it.
		spender func(f *sweepWaitFixture,
			res *reservation.Reservation) (*wire.MsgTx, uint32)

		wantState fsm.StateType
	}{
		{
			// Our sweep of both reservations, reported for the
			// second input.
			name: "our sweep",
			spender: func(f *sweepWaitFixture,
				_ *reservation.Reservation) (*wire.MsgTx,
				uint32) {

				tx := f.sweepTx.Copy()
				tx.TxOut[0].Value--
				tx.TxIn[0].Witness = keyPath
				tx.TxIn[1].Witness = keyPath

				return tx, 1
			},
			wantState: FinishedSweeplessSweep,
		},
		{
			// After the reservation expiry, the server spends it
			// through the expiry leaf, puts a key path input of
			// its own first and pays something to our address.
			name: "expiry leaf behind a key path input",
			spender: func(f *sweepWaitFixture,
				res *reservation.Reservation) (*wire.MsgTx,
				uint32) {

				tx := wire.NewMsgTx(2)
				tx.AddTxIn(&wire.TxIn{
					PreviousOutPoint: wire.OutPoint{
						Hash: chainhash.Hash{9},
					},
					Witness: keyPath,
				})
				tx.AddTxIn(&wire.TxIn{
					PreviousOutPoint: *res.Outpoint,
					Witness:          expiryLeaf,
				})
				tx.AddTxOut(f.sweepTx.TxOut[0])

				return tx, 1
			},
			wantState: Failed,
		},
		{
			name: "input index out of range",
			spender: func(f *sweepWaitFixture,
				_ *reservation.Reservation) (*wire.MsgTx,
				uint32) {

				tx := f.sweepTx.Copy()
				tx.TxIn[0].Witness = keyPath
				tx.TxIn[1].Witness = keyPath

				return tx, 2
			},
			wantState: Failed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepWaitFixture(t, 400, 440)
			res := f.addReservation()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			go func() {
				_ = f.fsm.SendEvent(
					ctx, OnRecover,
					&RecoverInstantOutCtx{},
				)
			}()

			receive(t, f.notifier.spendRegs)
			receive(t, f.notifier.spendRegs)

			spendTx, inputIndex := tc.spender(f, res)
			spendTxHash := spendTx.TxHash()
			send(t, f.notifier.spends, &chainntnfs.SpendDetail{
				SpentOutPoint:     res.Outpoint,
				SpenderTxHash:     &spendTxHash,
				SpendingTx:        spendTx,
				SpenderInputIndex: inputIndex,
				SpendingHeight:    450,
			})

			err := f.fsm.DefaultObserver.WaitForState(
				ctx, sweepWaitTimeout, tc.wantState,
			)
			require.NoError(t, err)
			require.Empty(t, f.wallet.published)
		})
	}
}

// TestSweeplessSweepWaitRebroadcast checks that the sweep is published on
// every block, that the htlc tx replaces it once the htlc is about to expire,
// and that the sweep is published again once the htlc and its sweep can no
// longer both confirm before the htlc expiry.
func TestSweeplessSweepWaitRebroadcast(t *testing.T) {
	const (
		sweep = "sweep"
		htlc  = "htlc"
	)

	tests := []struct {
		name    string
		heights []int32
		want    []string
	}{
		{
			name:    "every block",
			heights: []int32{300, 301, 302},
			want:    []string{sweep, sweep, sweep},
		},
		{
			// From 394, htlcRecoverySafetyDelta blocks or fewer
			// are left before the htlc expiry at 400. From 399,
			// fewer than htlcMinRecoveryBlocks are left. 440 is
			// the lowest reservation expiry init accepts, so
			// the reservation check trips from 401 on, when the
			// htlc has already expired.
			name:    "htlc expiry",
			heights: []int32{392, 393, 394, 398, 399, 400, 401},
			want: []string{
				sweep, sweep, htlc, htlc, sweep, sweep, sweep,
			},
		},
		{
			name:    "restart after htlc expiry",
			heights: []int32{420},
			want:    []string{sweep},
		},
		{
			name:    "restart just before htlc expiry",
			heights: []int32{399},
			want:    []string{sweep},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSweepWaitFixture(t, 400, 440)
			txs := map[chainhash.Hash]string{
				f.sweepTx.TxHash(): sweep,
				f.htlcTx.TxHash():  htlc,
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			result := f.runWait(ctx)
			for i, height := range tc.heights {
				send(t, f.notifier.blocks, height)

				tx := receive(t, f.wallet.published)
				require.Equal(
					t, tc.want[i], txs[tx.TxHash()],
					"height %d", height,
				)
			}

			// We keep waiting for a spend until shutdown.
			cancel()
			require.Equal(t, fsm.NoOp, receive(t, result))
		})
	}
}
