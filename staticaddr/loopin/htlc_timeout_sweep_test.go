package loopin

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/staticaddr/version"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
)

const (
	testStandardHtlcFeeRate = chainfee.SatPerKWeight(200)
	testHighHtlcFeeRate     = chainfee.SatPerKWeight(1_000)
	testExtremeHtlcFeeRate  = chainfee.SatPerKWeight(4_000)
	testMaxHtlcFeePct       = 0.2
	testMaxHtlcBackupFeePct = 0.5
)

// notSpentErr is part of the error of a spend lookup that timed out.
const notSpentErr = "was not spent within"

// recordingSweepSigner records the sign descriptors of the htlc timeout sweep
// and returns dummy signatures.
type recordingSweepSigner struct {
	lndclient.SignerClient

	descs chan *lndclient.SignDescriptor
}

// SignOutputRaw records the sign descriptors and returns dummy 64-byte
// signatures.
func (s *recordingSweepSigner) SignOutputRaw(_ context.Context, _ *wire.MsgTx,
	descs []*lndclient.SignDescriptor, _ []*wire.TxOut) ([][]byte, error) {

	sigs := make([][]byte, len(descs))
	for i, desc := range descs {
		sigs[i] = make([]byte, 64)

		select {
		case s.descs <- desc:
		default:
		}
	}

	return sigs, nil
}

// testHtlcSweepPreimage is the swap preimage of the loop-in that
// newHtlcVariantTestLoopIn returns.
var testHtlcSweepPreimage = lntypes.Preimage{7, 7, 7}

// newHtlcVariantTestLoopIn returns a loop-in over two deposits with a change
// output and the three htlc tx variants the client co-signs for it.
func newHtlcVariantTestLoopIn(t *testing.T,
	mockLnd *test.LndMockServices) (*StaticAddressLoopIn,
	map[chainfee.SatPerKWeight]*wire.MsgTx) {

	t.Helper()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	staticAddr, err := newStaticAddress(
		clientKey.PubKey(), serverKey.PubKey(), 4032,
	)
	require.NoError(t, err)

	pkScript, err := staticAddr.StaticAddressScript()
	require.NoError(t, err)

	deposits := []*deposit.Deposit{
		{
			Hash:  chainhash.Hash{0x11},
			Index: 1,
			Value: btcutil.Amount(600_000),
		},
		{
			Hash:  chainhash.Hash{0x22},
			Index: 0,
			Value: btcutil.Amount(400_000),
		},
	}

	sweepAddr, err := btcaddr.NewAddressTaproot(
		make([]byte, 32), mockLnd.ChainParams,
	)
	require.NoError(t, err)

	loopIn := &StaticAddressLoopIn{
		SwapHash:         testHtlcSweepPreimage.Hash(),
		HtlcCltvExpiry:   mockLnd.Height + 10,
		InitiationHeight: uint32(mockLnd.Height),
		InitiationTime:   time.Now(),
		ProtocolVersion:  version.ProtocolVersion_V0,
		ClientPubkey:     clientKey.PubKey(),
		ServerPubkey:     serverKey.PubKey(),
		Deposits:         deposits,
		SelectedAmount:   btcutil.Amount(800_000),
		ChangeAddressParams: &script.Parameters{
			ClientPubkey:    clientKey.PubKey(),
			ServerPubkey:    serverKey.PubKey(),
			PkScript:        pkScript,
			Expiry:          4032,
			ProtocolVersion: version.ProtocolVersion_V0,
		},
		HtlcTxFeeRate:              testStandardHtlcFeeRate,
		HtlcTxHighFeeRate:          testHighHtlcFeeRate,
		HtlcTxExtremelyHighFeeRate: testExtremeHtlcFeeRate,
		HtlcTimeoutSweepAddress:    sweepAddr,
		PaymentTimeoutSeconds:      3_600,
	}

	// Give the input its own script so a lookup using the change script
	// would fail the spend registration assertion.
	inputAddr, err := newStaticAddress(
		clientKey.PubKey(), serverKey.PubKey(), 2016,
	)
	require.NoError(t, err)
	inputScript, err := inputAddr.StaticAddressScript()
	require.NoError(t, err)
	for _, d := range deposits {
		d.AddressParams = &script.Parameters{PkScript: inputScript}
	}

	variants := make(map[chainfee.SatPerKWeight]*wire.MsgTx, 3)
	for _, rate := range []chainfee.SatPerKWeight{
		testStandardHtlcFeeRate, testHighHtlcFeeRate,
		testExtremeHtlcFeeRate,
	} {
		maxFeePct := testMaxHtlcBackupFeePct
		if rate == testStandardHtlcFeeRate {
			maxFeePct = testMaxHtlcFeePct
		}

		htlcTx, err := loopIn.createHtlcTx(
			mockLnd.ChainParams, rate, maxFeePct,
		)
		require.NoError(t, err)

		variants[rate] = htlcTx
	}

	return loopIn, variants
}

// TestHtlcTimeoutSweepSpendsPublishedVariant verifies that the htlc timeout
// sweep spends the htlc output of the htlc tx variant that spent the deposits
// on chain. The client co-signs a standard, a high fee and an extremely high
// fee variant and the server may publish any of them. Only the standard fee
// rate is persisted, so the sweep must not depend on the backup fee rates
// either.
func TestHtlcTimeoutSweepSpendsPublishedVariant(t *testing.T) {
	tests := []struct {
		name string
		rate chainfee.SatPerKWeight
	}{
		{
			name: "standard fee variant",
			rate: testStandardHtlcFeeRate,
		},
		{
			name: "high fee variant",
			rate: testHighHtlcFeeRate,
		},
		{
			name: "extremely high fee variant",
			rate: testExtremeHtlcFeeRate,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testHtlcTimeoutSweepSpendsVariant(t, tc.rate)
		})
	}
}

// testHtlcTimeoutSweepSpendsVariant publishes the htlc timeout sweep of a
// recovered loop-in after the htlc tx variant with the given fee rate spent
// the deposits.
func testHtlcTimeoutSweepSpendsVariant(t *testing.T,
	publishedRate chainfee.SatPerKWeight) {

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	mockLnd := test.NewMockLnd()
	loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)

	// The three variants are distinct transactions.
	require.NotEqual(
		t, variants[testStandardHtlcFeeRate].TxHash(),
		variants[testHighHtlcFeeRate].TxHash(),
	)
	require.NotEqual(
		t, variants[testHighHtlcFeeRate].TxHash(),
		variants[testExtremeHtlcFeeRate].TxHash(),
	)

	publishedTx := variants[publishedRate]

	// Simulate a restart. The backup fee rates are not persisted, so a
	// recovered loop-in only knows the standard fee rate.
	loopIn.HtlcTxHighFeeRate = 0
	loopIn.HtlcTxExtremelyHighFeeRate = 0

	signer := &recordingSweepSigner{
		descs: make(chan *lndclient.SignDescriptor, 1),
	}

	f := newHtlcSweepTestFSM(t, ctx, mockLnd, loopIn, signer)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.SweepHtlcTimeoutAction(ctx, nil)
	}()

	// The sweep looks up the tx that spent the first deposit.
	spendReg := receiveDepositSpendReg(t, ctx, mockLnd, loopIn)
	require.Equal(t, loopIn.Deposits[0].AddressParams.PkScript, spendReg.PkScript)
	require.Equal(t, int32(loopIn.InitiationHeight), spendReg.HeightHint)

	deliverDepositSpend(t, ctx, spendReg, publishedTx)

	var sweepTx *wire.MsgTx
	select {
	case sweepTx = <-mockLnd.TxPublishChannel:
	case <-ctx.Done():
		t.Fatalf("htlc timeout sweep not published: %v", ctx.Err())
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnHtlcTimeoutSweepPublished, event)

	case <-ctx.Done():
		t.Fatalf("sweep action did not finish: %v", ctx.Err())
	}

	htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
	require.NoError(t, err)

	// The htlc output is at index 0 and the change output at index 1.
	require.Len(t, publishedTx.TxOut, 2)
	require.Equal(t, htlc.PkScript, publishedTx.TxOut[0].PkScript)

	require.Len(t, sweepTx.TxIn, 1)
	require.Equal(t, wire.OutPoint{
		Hash:  publishedTx.TxHash(),
		Index: 0,
	}, sweepTx.TxIn[0].PreviousOutPoint)

	sweepHash := sweepTx.TxHash()
	require.Equal(t, &sweepHash, loopIn.HtlcTimeoutSweepTxHash)

	// The sweep is signed for the value of the published htlc output.
	select {
	case desc := <-signer.descs:
		require.Equal(t, publishedTx.TxOut[0].Value, desc.Output.Value)
		require.Equal(t, htlc.PkScript, desc.Output.PkScript)

	default:
		t.Fatalf("htlc timeout sweep was not signed")
	}
	require.Less(t, sweepTx.TxOut[0].Value, publishedTx.TxOut[0].Value)
}

// TestHtlcOutput verifies that only a tx that spends exactly the swap's
// deposits and pays the htlc once is accepted as htlc tx.
func TestHtlcOutput(t *testing.T) {
	t.Parallel()

	mockLnd := test.NewMockLnd()
	loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)

	htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
	require.NoError(t, err)

	tests := []struct {
		name      string
		modify    func(tx *wire.MsgTx) *wire.MsgTx
		htlcIndex uint32
		err       string
	}{
		{
			name: "published variant",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				return tx
			},
		},
		{
			name: "deposits in a different order",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				tx.TxIn[0], tx.TxIn[1] = tx.TxIn[1], tx.TxIn[0]
				return tx
			},
		},
		{
			name: "htlc output after the change output",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				out := tx.TxOut
				out[0], out[1] = out[1], out[0]

				return tx
			},
			htlcIndex: 1,
		},
		{
			name: "no tx",
			modify: func(*wire.MsgTx) *wire.MsgTx {
				return nil
			},
			err: "no htlc tx provided",
		},
		{
			name: "missing deposit",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				tx.TxIn = tx.TxIn[:1]
				return tx
			},
			err: "expected the 2 deposits",
		},
		{
			name: "same deposit twice",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				tx.TxIn[1].PreviousOutPoint =
					tx.TxIn[0].PreviousOutPoint

				return tx
			},
			err: "not a remaining deposit",
		},
		{
			name: "foreign input",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				tx.TxIn[1].PreviousOutPoint.Index++
				return tx
			},
			err: "not a remaining deposit",
		},
		{
			name: "no htlc output",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				tx.TxOut = tx.TxOut[1:]
				return tx
			},
			err: "has no htlc output",
		},
		{
			name: "two htlc outputs",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				tx.TxOut[1].PkScript = htlc.PkScript
				return tx
			},
			err: "more than one htlc output",
		},
		{
			name: "htlc output without value",
			modify: func(tx *wire.MsgTx) *wire.MsgTx {
				tx.TxOut[0].Value = 0
				return tx
			},
			err: "without value",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			htlcTx := tc.modify(
				variants[testHighHtlcFeeRate].Copy(),
			)

			outpoint, txOut, err := loopIn.htlcOutput(
				htlcTx, htlc.PkScript,
			)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, wire.OutPoint{
				Hash:  htlcTx.TxHash(),
				Index: tc.htlcIndex,
			}, outpoint)
			require.Equal(t, htlcTx.TxOut[tc.htlcIndex], txOut)
		})
	}
}

// TestCreateHtlcSweepTxRejectsDust verifies that the sweep is only signed if
// the fee leaves an output at or above the dust limit.
func TestCreateHtlcSweepTxRejectsDust(t *testing.T) {
	t.Parallel()

	const feeRate = chainfee.SatPerKWeight(50_000)

	mockLnd := test.NewMockLnd()
	loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)

	htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
	require.NoError(t, err)

	var weightEstimator input.TxWeightEstimator
	weightEstimator.AddP2TROutput()
	require.NoError(t, htlc.AddSuccessToEstimator(&weightEstimator))

	fee := int64(feeRate.FeeForWeight(weightEstimator.Weight()))
	dustLimit := int64(lnwallet.DustLimitForSize(input.P2TRSize))

	tests := []struct {
		name      string
		htlcValue int64
		err       string
	}{
		{
			name:      "output at dust limit",
			htlcValue: fee + dustLimit,
		},
		{
			name:      "output below dust limit",
			htlcValue: fee + dustLimit - 1,
			err:       "too small to pay the sweep fee",
		},
		{
			name:      "fee above htlc value",
			htlcValue: fee - 1,
			err:       "too small to pay the sweep fee",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			htlcTx := variants[testExtremeHtlcFeeRate].Copy()
			htlcTx.TxOut[0].Value = tc.htlcValue

			sweepTx, err := loopIn.createHtlcSweepTx(
				t.Context(), &noopSigner{}, htlcTx,
				loopIn.HtlcTimeoutSweepAddress, feeRate,
				mockLnd.ChainParams,
				uint32(loopIn.HtlcCltvExpiry),
			)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}

			require.NoError(t, err)
			require.Equal(
				t, dustLimit, sweepTx.TxOut[0].Value,
			)
		})
	}
}

// newHtlcSweepTestFSM returns a loop-in FSM that can publish the htlc timeout
// sweep of the given loop-in against the mock lnd.
func newHtlcSweepTestFSM(t *testing.T, ctx context.Context,
	mockLnd *test.LndMockServices, loopIn *StaticAddressLoopIn,
	signer lndclient.SignerClient) *FSM {

	t.Helper()

	cfg := &Config{
		ChainNotifier:                        mockLnd.ChainNotifier,
		DepositManager:                       &noopDepositManager{},
		LndClient:                            mockLnd.Client,
		ChainParams:                          mockLnd.ChainParams,
		WalletKit:                            mockLnd.WalletKit,
		Signer:                               signer,
		MaxStaticAddrHtlcFeePercentage:       testMaxHtlcFeePct,
		MaxStaticAddrHtlcBackupFeePercentage: testMaxHtlcBackupFeePct,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	return f
}

// receiveDepositSpendReg waits for the spend registration of the first
// deposit of the loop-in.
func receiveDepositSpendReg(t *testing.T, ctx context.Context,
	mockLnd *test.LndMockServices,
	loopIn *StaticAddressLoopIn) *test.SpendRegistration {

	t.Helper()

	select {
	case spendReg := <-mockLnd.RegisterSpendChannel:
		require.Equal(
			t, loopIn.Deposits[0].OutPoint, *spendReg.Outpoint,
		)

		return spendReg

	case <-ctx.Done():
		t.Fatalf("deposit spend registration not received: %v",
			ctx.Err())

		return nil
	}
}

// deliverDepositSpend reports the given tx as the spend of the registered
// deposit.
func deliverDepositSpend(t *testing.T, ctx context.Context,
	spendReg *test.SpendRegistration, spendingTx *wire.MsgTx) {

	t.Helper()

	select {
	case spendReg.SpendChannel <- &chainntnfs.SpendDetail{
		SpentOutPoint: spendReg.Outpoint,
		SpendingTx:    spendingTx,
	}:

	case <-ctx.Done():
		t.Fatalf("unable to deliver deposit spend: %v", ctx.Err())
	}
}

// TestHtlcTimeoutSweepFeeRateAfterLookup verifies that the sweep fee rate is
// estimated after the htlc tx was found, not before waiting for it.
func TestHtlcTimeoutSweepFeeRateAfterLookup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	const (
		staleRate = chainfee.SatPerKWeight(253)
		freshRate = chainfee.SatPerKWeight(5_000)
	)

	mockLnd := test.NewMockLnd()
	mockLnd.SetFeeEstimate(defaultConfTarget, staleRate)

	loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)
	htlcTx := variants[testHighHtlcFeeRate]
	f := newHtlcSweepTestFSM(t, ctx, mockLnd, loopIn, &noopSigner{})

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.SweepHtlcTimeoutAction(ctx, nil)
	}()

	spendReg := receiveDepositSpendReg(t, ctx, mockLnd, loopIn)

	// Fees rise while the sweep waits for the htlc tx.
	mockLnd.SetFeeEstimate(defaultConfTarget, freshRate)
	deliverDepositSpend(t, ctx, spendReg, htlcTx)

	var sweepTx *wire.MsgTx
	select {
	case sweepTx = <-mockLnd.TxPublishChannel:
	case <-ctx.Done():
		t.Fatalf("htlc timeout sweep not published: %v", ctx.Err())
	}
	require.Equal(t, OnHtlcTimeoutSweepPublished, <-resultChan)

	htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
	require.NoError(t, err)

	var weightEstimator input.TxWeightEstimator
	weightEstimator.AddP2TROutput()
	require.NoError(t, htlc.AddSuccessToEstimator(&weightEstimator))

	fee := htlcTx.TxOut[0].Value - sweepTx.TxOut[0].Value
	require.Equal(
		t, int64(freshRate.FeeForWeight(weightEstimator.Weight())),
		fee,
	)
}

// TestFetchHtlcTxFailures verifies that the htlc tx lookup fails the sweep
// attempt instead of waiting forever or sweeping without an htlc tx.
func TestFetchHtlcTxFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		lookupTimeout time.Duration
		deliver       func(ctx context.Context, shutdown func(),
			spendReg *test.SpendRegistration) bool
		err     string
		errorIs error
	}{
		{
			name: "notifier error",
			deliver: func(ctx context.Context, _ func(),
				spendReg *test.SpendRegistration) bool {

				select {
				case spendReg.ErrChan <- errors.New("closed"):
					return true

				case <-ctx.Done():
					return false
				}
			},
			err: "closed",
		},
		{
			name: "spend without tx",
			deliver: func(ctx context.Context, _ func(),
				spendReg *test.SpendRegistration) bool {

				spend := &chainntnfs.SpendDetail{}
				select {
				case spendReg.SpendChannel <- spend:
					return true

				case <-ctx.Done():
					return false
				}
			},
			err: "has no spending tx",
		},
		{
			name:          "deposit not spent",
			lookupTimeout: 100 * time.Millisecond,
			deliver: func(context.Context, func(),
				*test.SpendRegistration) bool {

				return true
			},
			err: notSpentErr,
		},
		{
			name: "shutdown",
			deliver: func(_ context.Context, shutdown func(),
				_ *test.SpendRegistration) bool {

				shutdown()
				return true
			},
			errorIs: context.Canceled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(
				t.Context(), 10*time.Second,
			)
			defer cancel()

			mockLnd := test.NewMockLnd()
			loopIn, _ := newHtlcVariantTestLoopIn(t, mockLnd)
			f := newHtlcSweepTestFSM(
				t, ctx, mockLnd, loopIn, &noopSigner{},
			)
			f.cfg.HtlcTxLookupTimeout = tc.lookupTimeout

			lookupCtx, shutdown := context.WithCancel(ctx)
			defer shutdown()

			errChan := make(chan error, 1)
			go func() {
				_, err := f.fetchHtlcTx(lookupCtx)
				errChan <- err
			}()

			spendReg := receiveDepositSpendReg(
				t, ctx, mockLnd, loopIn,
			)
			require.True(t, tc.deliver(ctx, shutdown, spendReg))

			select {
			case err := <-errChan:
				if tc.errorIs != nil {
					require.ErrorIs(t, err, tc.errorIs)
					return
				}

				require.ErrorContains(t, err, tc.err)

			case <-ctx.Done():
				t.Fatalf("htlc tx lookup did not fail: %v",
					ctx.Err())
			}
		})
	}
}

// TestHtlcTimeoutSweepOutputAlreadySpent verifies that an "output already
// spent" publish error only counts as a published sweep if the htlc output is
// spent by a tx that pays the sweep address, and that this tx is the one that
// is monitored.
func TestHtlcTimeoutSweepOutputAlreadySpent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string

		// spent is set if a tx spends the htlc output.
		spent bool

		// paysSweepAddress is set if that tx pays the sweep address.
		paysSweepAddress bool

		// inWallet is set if the spend is only found in lnd's wallet,
		// because lnd's spend notification never comes.
		inWallet bool

		// claimed is set if the tx spends the htlc output through its
		// success path. The sweep action then gives up.
		claimed bool

		err string
	}{
		{
			name:             "spent by an earlier sweep",
			spent:            true,
			paysSweepAddress: true,
		},
		{
			name:  "spent by a tx paying elsewhere",
			spent: true,
			err:   "doesn't pay the sweep address",
		},
		{
			name: "earlier sweep only found in the " +
				"wallet",
			spent:            true,
			paysSweepAddress: true,
			inWallet:         true,
		},
		{
			name: "tx paying elsewhere only found in " +
				"the wallet",
			spent:    true,
			inWallet: true,
			err:      "doesn't pay the sweep address",
		},
		{
			name: "not spent",
			err:  "no confirmed spend of the htlc output",
		},
		{
			name:    "claimed with the preimage",
			spent:   true,
			claimed: true,
			err:     errHtlcClaimedWithPreimage.Error(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(
				t.Context(), 10*time.Second,
			)
			defer cancel()

			mockLnd := test.NewMockLnd()
			mockLnd.PublishHandler = func(context.Context,
				*wire.MsgTx, string) error {

				return lnwallet.ErrDoubleSpend
			}

			loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)
			htlcTx := variants[testHighHtlcFeeRate]
			f := newHtlcSweepTestFSM(
				t, ctx, mockLnd, loopIn, &noopSigner{},
			)
			f.cfg.HtlcTxLookupTimeout = time.Second
			depositMgr := newRecordingDepositManager(
				loopIn.Deposits...,
			)
			f.cfg.DepositManager = depositMgr

			htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
			require.NoError(t, err)
			htlcOutpoint, _, err := loopIn.htlcOutput(
				htlcTx, htlc.PkScript,
			)
			require.NoError(t, err)

			// An earlier sweep with another fee, or a tx paying
			// elsewhere, spent the output.
			sweepPkScript, err := txscript.PayToAddrScript(
				loopIn.HtlcTimeoutSweepAddress,
			)
			require.NoError(t, err)
			pkScript := sweepPkScript
			if !tc.paysSweepAddress {
				pkScript = []byte{0x00, 0x14, 0x01}
			}

			spendingTx := wire.NewMsgTx(2)
			spendingTx.AddTxIn(&wire.TxIn{
				PreviousOutPoint: htlcOutpoint,
			})
			if tc.claimed {
				successWitness, err := htlc.GenSuccessWitness(
					[]byte{1}, testHtlcSweepPreimage,
				)
				require.NoError(t, err)
				spendingTx.TxIn[0].Witness = successWitness
			}
			spendingTx.AddTxOut(&wire.TxOut{
				Value:    1_000,
				PkScript: pkScript,
			})
			spendingTx.LockTime = 1

			if tc.inWallet {
				walletTxs := map[wire.OutPoint]*wire.MsgTx{
					htlcOutpoint: spendingTx,
				}
				f.cfg.TxOutChecker = &recordingTxOutChecker{
					spendingTxs: walletTxs,
				}
			}

			errChan := make(chan error, 1)
			go func() {
				if !tc.claimed {
					errChan <- f.createAndPublishHtlcTimeoutSweepTx(
						ctx,
					)

					return
				}

				// The action fails the swap instead of
				// retrying the sweep.
				event := f.SweepHtlcTimeoutAction(ctx, nil)
				if event != fsm.OnError {
					errChan <- fmt.Errorf("unexpected "+
						"event %v", event)

					return
				}
				errChan <- f.LastActionError
			}()

			deliverDepositSpend(
				t, ctx, receiveDepositSpendReg(
					t, ctx, mockLnd, loopIn,
				), htlcTx,
			)

			// The sweep checks whether the htlc output is spent.
			var spendReg *test.SpendRegistration
			select {
			case spendReg = <-mockLnd.RegisterSpendChannel:
			case <-ctx.Done():
				t.Fatalf("htlc output spend registration not "+
					"received: %v", ctx.Err())
			}
			require.Equal(t, htlcOutpoint, *spendReg.Outpoint)
			require.Equal(t, htlc.PkScript, spendReg.PkScript)

			if tc.spent && !tc.inWallet {
				select {
				case spendReg.SpendChannel <- &chainntnfs.SpendDetail{
					SpentOutPoint: spendReg.Outpoint,
					SpendingTx:    spendingTx,
				}:

				case <-ctx.Done():
					t.Fatalf("unable to deliver htlc output "+
						"spend: %v", ctx.Err())
				}
			}

			select {
			case err = <-errChan:
			case <-ctx.Done():
				t.Fatalf("sweep attempt did not return: %v",
					ctx.Err())
			}

			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				require.Nil(t, loopIn.HtlcTimeoutSweepTxHash)

				// The deposits of a claimed htlc went to the
				// server.
				if tc.claimed {
					require.Equal(t, []fsm.EventType{
						deposit.OnLoopedIn,
					}, depositMgr.events)
				} else {
					require.Empty(t, depositMgr.events)
				}

				return
			}

			require.NoError(t, err)
			require.Equal(
				t, spendingTx.TxHash(),
				*loopIn.HtlcTimeoutSweepTxHash,
			)
			require.Empty(t, depositMgr.events)
		})
	}
}

// TestMonitorHtlcTimeoutSweepClaim verifies that the monitor of the published
// htlc timeout sweep ends the swap if the server claims the htlc with the
// swap preimage before the sweep confirms, and that the spend by the sweep
// itself doesn't end the monitor before the sweep is confirmed.
func TestMonitorHtlcTimeoutSweepClaim(t *testing.T) {
	t.Parallel()

	t.Run("claimed with the preimage", func(t *testing.T) {
		t.Parallel()
		testMonitorHtlcTimeoutSweepClaim(t, true)
	})
	t.Run("sweep confirms", func(t *testing.T) {
		t.Parallel()
		testMonitorHtlcTimeoutSweepClaim(t, false)
	})
}

func testMonitorHtlcTimeoutSweepClaim(t *testing.T, claimed bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	mockLnd := test.NewMockLnd()
	loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)
	htlcTx := variants[testHighHtlcFeeRate]
	f := newHtlcSweepTestFSM(t, ctx, mockLnd, loopIn, &noopSigner{})
	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	f.cfg.DepositManager = depositMgr

	htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
	require.NoError(t, err)
	htlcOutpoint, _, err := loopIn.htlcOutput(htlcTx, htlc.PkScript)
	require.NoError(t, err)

	// The client published its sweep of the htlc timeout path.
	sweepPkScript, err := txscript.PayToAddrScript(
		loopIn.HtlcTimeoutSweepAddress,
	)
	require.NoError(t, err)
	sweepTx := wire.NewMsgTx(2)
	sweepTx.AddTxIn(&wire.TxIn{PreviousOutPoint: htlcOutpoint})
	sweepTx.AddTxOut(&wire.TxOut{Value: 1_000, PkScript: sweepPkScript})
	sweepHash := sweepTx.TxHash()
	loopIn.HtlcTimeoutSweepTxHash = &sweepHash

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorHtlcTimeoutSweepAction(ctx, nil)
	}()

	select {
	case <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("sweep conf registration not received: %v", ctx.Err())
	}

	// The monitor looks up the htlc tx and watches its htlc output.
	deliverDepositSpend(
		t, ctx, receiveDepositSpendReg(t, ctx, mockLnd, loopIn), htlcTx,
	)

	var spendReg *test.SpendRegistration
	select {
	case spendReg = <-mockLnd.RegisterSpendChannel:
	case <-ctx.Done():
		t.Fatalf("htlc output spend registration not received: %v",
			ctx.Err())
	}
	require.Equal(t, htlcOutpoint, *spendReg.Outpoint)
	require.Equal(t, htlc.PkScript, spendReg.PkScript)

	spendingTx := sweepTx
	if claimed {
		successWitness, err := htlc.GenSuccessWitness(
			[]byte{1}, testHtlcSweepPreimage,
		)
		require.NoError(t, err)

		spendingTx = wire.NewMsgTx(2)
		spendingTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: htlcOutpoint,
			Witness:          successWitness,
		})
		spendingTx.AddTxOut(&wire.TxOut{
			Value:    1_000,
			PkScript: []byte{0x00, 0x14, 0x01},
		})
	}

	select {
	case spendReg.SpendChannel <- &chainntnfs.SpendDetail{
		SpentOutPoint: spendReg.Outpoint,
		SpendingTx:    spendingTx,
	}:

	case <-ctx.Done():
		t.Fatalf("unable to deliver htlc output spend: %v", ctx.Err())
	}

	if claimed {
		select {
		case event := <-resultChan:
			require.Equal(t, fsm.OnError, event)

		case <-ctx.Done():
			t.Fatalf("monitor did not return: %v", ctx.Err())
		}

		require.ErrorIs(t, f.LastActionError, errHtlcClaimedWithPreimage)
		require.Equal(t, []fsm.EventType{deposit.OnLoopedIn},
			depositMgr.events)

		return
	}

	// The spend by the sweep itself waits for the sweep confirmation.
	select {
	case event := <-resultChan:
		t.Fatalf("monitor returned %v before the sweep confirmed",
			event)

	case <-time.After(100 * time.Millisecond):
	}

	select {
	case mockLnd.ConfChannel <- &chainntnfs.TxConfirmation{
		Tx:          sweepTx,
		BlockHeight: uint32(mockLnd.Height),
	}:

	case <-ctx.Done():
		t.Fatalf("unable to deliver sweep conf: %v", ctx.Err())
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnHtlcTimeoutSwept, event)

	case <-ctx.Done():
		t.Fatalf("monitor did not return: %v", ctx.Err())
	}

	require.Equal(t, []fsm.EventType{deposit.OnHtlcTimeoutSwept},
		depositMgr.events)
}

// TestMonitorHtlcTimeoutSweepClaimWatchRetry checks that the watch for a
// claim of the htlc output with the swap preimage is registered again after it
// failed, so that a later claim still ends the monitor instead of leaving it
// waiting for a sweep that can no longer confirm.
func TestMonitorHtlcTimeoutSweepClaimWatchRetry(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	mockLnd := test.NewMockLnd()
	loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)
	htlcTx := variants[testHighHtlcFeeRate]
	f := newHtlcSweepTestFSM(t, ctx, mockLnd, loopIn, &noopSigner{})
	f.cfg.HtlcClaimWatchRetryDelay = 10 * time.Millisecond
	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	f.cfg.DepositManager = depositMgr

	htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
	require.NoError(t, err)
	htlcOutpoint, _, err := loopIn.htlcOutput(htlcTx, htlc.PkScript)
	require.NoError(t, err)

	sweepPkScript, err := txscript.PayToAddrScript(
		loopIn.HtlcTimeoutSweepAddress,
	)
	require.NoError(t, err)
	sweepTx := wire.NewMsgTx(2)
	sweepTx.AddTxIn(&wire.TxIn{PreviousOutPoint: htlcOutpoint})
	sweepTx.AddTxOut(&wire.TxOut{Value: 1_000, PkScript: sweepPkScript})
	sweepHash := sweepTx.TxHash()
	loopIn.HtlcTimeoutSweepTxHash = &sweepHash

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorHtlcTimeoutSweepAction(ctx, nil)
	}()

	select {
	case <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("sweep conf registration not received: %v", ctx.Err())
	}

	// htlcSpendReg looks up the htlc tx and returns the registration of
	// the htlc output's spend.
	htlcSpendReg := func() *test.SpendRegistration {
		t.Helper()

		deliverDepositSpend(
			t, ctx, receiveDepositSpendReg(t, ctx, mockLnd, loopIn),
			htlcTx,
		)

		select {
		case spendReg := <-mockLnd.RegisterSpendChannel:
			require.Equal(t, htlcOutpoint, *spendReg.Outpoint)

			return spendReg

		case <-ctx.Done():
			t.Fatalf("htlc output spend registration not "+
				"received: %v", ctx.Err())

			return nil
		}
	}

	// The first watch fails, for example because lnd restarted.
	htlcSpendReg().ErrChan <- errors.New("spend notification stream " +
		"failed")

	// The monitor keeps waiting for the sweep and watches again.
	spendReg := htlcSpendReg()

	successWitness, err := htlc.GenSuccessWitness(
		[]byte{1}, testHtlcSweepPreimage,
	)
	require.NoError(t, err)
	claimTx := wire.NewMsgTx(2)
	claimTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: htlcOutpoint,
		Witness:          successWitness,
	})
	claimTx.AddTxOut(&wire.TxOut{
		Value:    1_000,
		PkScript: []byte{0x00, 0x14, 0x01},
	})

	select {
	case spendReg.SpendChannel <- &chainntnfs.SpendDetail{
		SpentOutPoint: spendReg.Outpoint,
		SpendingTx:    claimTx,
	}:

	case <-ctx.Done():
		t.Fatalf("unable to deliver htlc output spend: %v", ctx.Err())
	}

	select {
	case event := <-resultChan:
		require.Equal(t, fsm.OnError, event)

	case <-ctx.Done():
		t.Fatalf("monitor did not return: %v", ctx.Err())
	}

	require.ErrorIs(t, f.LastActionError, errHtlcClaimedWithPreimage)
	require.Equal(t, []fsm.EventType{deposit.OnLoopedIn}, depositMgr.events)
}

// TestSweepHtlcTimeoutActionReportsLookupError checks that a failed htlc tx
// lookup is reported in LastActionError before the action waits to retry.
func TestSweepHtlcTimeoutActionReportsLookupError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mockLnd := test.NewMockLnd()
	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			LndClient: mockLnd.Client,
			WalletKit: mockLnd.WalletKit,
		},
		loopIn: &StaticAddressLoopIn{},
	}

	// The lookup fails right away because the swap has no deposits. Stop
	// the action while it waits to retry.
	stop := time.AfterFunc(100*time.Millisecond, cancel)
	defer stop.Stop()

	event := f.SweepHtlcTimeoutAction(ctx, nil)
	require.Equal(t, fsm.NoOp, event)
	require.ErrorContains(t, f.LastActionError, "loop-in has no deposits")
}

// TestHtlcTimeoutSweepWalletFallback verifies that the sweep takes the htlc tx
// from lnd's wallet when lnd never reports the deposit spend, which happens
// when lnd's historical spend scan fails.
func TestHtlcTimeoutSweepWalletFallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string

		// inWallet is set if lnd's wallet lists the htlc tx.
		inWallet bool

		// walletErr is the error of the wallet lookup.
		walletErr error

		err string
	}{
		{
			name:     "htlc tx found in the wallet",
			inWallet: true,
		},
		{
			name: "htlc tx not in the wallet",
			err:  notSpentErr,
		},
		{
			name:      "wallet lookup fails",
			walletErr: errors.New("list transactions failed"),
			err:       notSpentErr,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(
				t.Context(), 10*time.Second,
			)
			defer cancel()

			mockLnd := test.NewMockLnd()
			loopIn, variants := newHtlcVariantTestLoopIn(t, mockLnd)
			htlcTx := variants[testHighHtlcFeeRate]
			depositOutpoint := loopIn.Deposits[0].OutPoint

			checker := &recordingTxOutChecker{err: tc.walletErr}
			if tc.inWallet {
				walletTxs := map[wire.OutPoint]*wire.MsgTx{
					depositOutpoint: htlcTx,
				}
				checker.spendingTxs = walletTxs
			}

			f := newHtlcSweepTestFSM(
				t, ctx, mockLnd, loopIn, &noopSigner{},
			)
			f.cfg.HtlcTxLookupTimeout = 100 * time.Millisecond
			f.cfg.TxOutChecker = checker

			errChan := make(chan error, 1)
			go func() {
				err := f.createAndPublishHtlcTimeoutSweepTx(ctx)
				errChan <- err
			}()

			// lnd accepts the registration but never reports the
			// spend.
			receiveDepositSpendReg(t, ctx, mockLnd, loopIn)

			// The mock publish blocks until the tx is read.
			var sweepTx *wire.MsgTx
			if tc.err == "" {
				select {
				case sweepTx = <-mockLnd.TxPublishChannel:
				case <-ctx.Done():
					t.Fatalf("htlc timeout sweep not "+
						"published: %v", ctx.Err())
				}
			}

			var err error
			select {
			case err = <-errChan:
			case <-ctx.Done():
				t.Fatalf("sweep attempt did not return: %v",
					ctx.Err())
			}

			require.Equal(
				t, []wire.OutPoint{depositOutpoint},
				checker.spendingTxOutpoints,
			)
			require.Equal(
				t, []int32{htlcTxSearchStartHeight(
					loopIn.InitiationHeight,
				)},
				checker.spendingTxStartHeights,
			)

			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				require.Nil(t, loopIn.HtlcTimeoutSweepTxHash)

				return
			}

			require.NoError(t, err)

			htlc, err := loopIn.getHtlc(mockLnd.ChainParams)
			require.NoError(t, err)
			htlcOutpoint, _, err := loopIn.htlcOutput(
				htlcTx, htlc.PkScript,
			)
			require.NoError(t, err)
			require.Len(t, sweepTx.TxIn, 1)
			require.Equal(
				t, htlcOutpoint,
				sweepTx.TxIn[0].PreviousOutPoint,
			)
		})
	}
}
