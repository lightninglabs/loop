package loop

import (
	"context"
	"errors"
	"math"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/sweep"
	"github.com/lightninglabs/loop/sweepbatcher"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
)

// TestLoopOutPaymentParameters tests the first part of the loop out process up
// to the point where the off-chain payments are made.
func TestLoopOutPaymentParameters(t *testing.T) {
	t.Run("stable protocol", func(t *testing.T) {
		testLoopOutPaymentParameters(t)
	})

	t.Run("experimental protocol", func(t *testing.T) {
		loopdb.EnableExperimentalProtocol()
		defer loopdb.ResetCurrentProtocolVersion()

		testLoopOutPaymentParameters(t)
	})
}

// testLoopOutPaymentParameters tests the first part of the loop out process up
// to the point where the off-chain payments are made.
func testLoopOutPaymentParameters(t *testing.T) {
	defer test.Guard(t)()

	// Set up test context objects.
	lnd := test.NewMockLnd()
	ctx := test.NewContext(t, lnd)
	server := newServerMock(lnd)
	store := loopdb.NewStoreMock(t)

	expiryChan := make(chan time.Time)
	timerFactory := func(_ time.Duration) <-chan time.Time {
		return expiryChan
	}

	height := int32(600)
	startTime := time.Unix(123, 0)

	cfg := &swapConfig{
		lnd:    &lnd.LndServices,
		store:  store,
		server: server,
		clock:  clock.NewTestClock(startTime),
	}

	sweeper := &sweep.Sweeper{Lnd: &lnd.LndServices}

	blockEpochChan := make(chan any)
	statusChan := make(chan SwapInfo)

	const maxParts = uint32(5)

	chanSet := loopdb.ChannelSet{2, 3}

	// Initiate the swap.
	req := *testRequest
	req.OutgoingChanSet = chanSet

	initResult, err := newLoopOutSwap(
		context.Background(), cfg, height, &req,
	)
	require.NoError(t, err)
	swap := initResult.swap
	require.Equal(t, startTime, swap.InitiationTime)

	// Execute the swap in its own goroutine.
	errChan := make(chan error)
	swapCtx, cancel := context.WithCancel(context.Background())

	go func() {
		err := swap.execute(swapCtx, &executeConfig{
			statusChan:       statusChan,
			sweeper:          sweeper,
			blockEpochChan:   blockEpochChan,
			timerFactory:     timerFactory,
			loopOutMaxParts:  maxParts,
			cancelSwap:       server.CancelLoopOutSwap,
			verifySchnorrSig: mockVerifySchnorrSigFail,
		}, height)
		if err != nil {
			log.Error(err)
		}
		errChan <- err
	}()

	store.AssertLoopOutStored()

	state := <-statusChan
	require.Equal(t, loopdb.StateInitiated, state.State)

	// Check that the SwapInfo contains the outgoing chan set
	require.Equal(t, chanSet, state.OutgoingChanSet)

	// Check that the SwapInfo does not contain a last hop
	require.Nil(t, state.LastHop)

	// Intercept the swap and prepay payments. Order is undefined.
	payments := []test.RouterPaymentChannelMessage{
		<-ctx.Lnd.RouterSendPaymentChannel,
		<-ctx.Lnd.RouterSendPaymentChannel,
	}

	// Find the swap payment.
	var swapPayment test.RouterPaymentChannelMessage
	for _, p := range payments {
		if p.Invoice == swap.SwapInvoice {
			swapPayment = p
		}
	}

	// Assert that it is sent as a multi-part payment.
	require.Equal(t, maxParts, swapPayment.MaxParts)

	// Verify the outgoing channel set restriction.
	require.Equal(
		t, []uint64(req.OutgoingChanSet), swapPayment.OutgoingChanIds,
	)

	// Swap is expected to register for confirmation of the htlc. Assert
	// this to prevent a blocked channel in the mock.
	ctx.AssertRegisterConf(false, defaultConfirmations)

	// Drive both payments to a terminal state so the async payment
	// goroutines complete and don't hit a nil status path.
	for _, p := range payments {
		select {
		case p.Updates <- lndclient.PaymentStatus{
			State: lnrpc.Payment_SUCCEEDED,
		}:
		case <-time.After(test.Timeout):
			t.Fatalf("could not send payment update")
		}
	}

	// Cancel the swap. There is nothing else we need to assert. The payment
	// parameters don't play a role in the remainder of the swap process.
	cancel()

	// Expect the swap to signal that it was cancelled.
	require.Equal(t, context.Canceled, <-errChan)
}

// TestLateHtlcPublish tests that the client is not revealing the preimage if
// there are not enough blocks left.
func TestLateHtlcPublish(t *testing.T) {
	t.Run("stable protocol", func(t *testing.T) {
		testLateHtlcPublish(t)
	})

	t.Run("experimental protocol", func(t *testing.T) {
		loopdb.EnableExperimentalProtocol()
		defer loopdb.ResetCurrentProtocolVersion()

		testLateHtlcPublish(t)
	})
}

func testLateHtlcPublish(t *testing.T) {
	defer test.Guard(t)()

	lnd := test.NewMockLnd()

	ctx := test.NewContext(t, lnd)

	server := newServerMock(lnd)

	store := loopdb.NewStoreMock(t)

	expiryChan := make(chan time.Time)
	timerFactory := func(expiry time.Duration) <-chan time.Time {
		return expiryChan
	}

	height := int32(600)

	cfg := newSwapConfig(
		&lnd.LndServices, store, server, nil,
		clock.NewTestClock(time.Unix(123, 0)),
	)

	testRequest.Expiry = height + testLoopOutMinOnChainCltvDelta

	initResult, err := newLoopOutSwap(
		context.Background(), cfg, height, testRequest,
	)
	require.NoError(t, err)
	swap := initResult.swap

	sweeper := &sweep.Sweeper{Lnd: &lnd.LndServices}

	blockEpochChan := make(chan any)
	statusChan := make(chan SwapInfo)

	errChan := make(chan error)
	go func() {
		err := swap.execute(context.Background(), &executeConfig{
			statusChan:       statusChan,
			sweeper:          sweeper,
			blockEpochChan:   blockEpochChan,
			timerFactory:     timerFactory,
			cancelSwap:       server.CancelLoopOutSwap,
			verifySchnorrSig: mockVerifySchnorrSigFail,
		}, height)
		if err != nil {
			log.Error(err)
		}
		errChan <- err
	}()

	store.AssertLoopOutStored()
	status := <-statusChan
	require.Equal(t, loopdb.StateInitiated, status.State)

	signalSwapPaymentResult := ctx.AssertPaid(swapInvoiceDesc)
	signalPrepaymentResult := ctx.AssertPaid(prepayInvoiceDesc)

	// Expect client to register for conf
	ctx.AssertRegisterConf(false, defaultConfirmations)

	// // Wait too long before publishing htlc.
	blockEpochChan <- swap.CltvExpiry - 10

	signalSwapPaymentResult(
		errors.New(lndclient.PaymentResultUnknownPaymentHash),
	)
	signalPrepaymentResult(
		errors.New(lndclient.PaymentResultUnknownPaymentHash),
	)

	store.AssertStoreFinished(loopdb.StateFailTimeout)

	status = <-statusChan
	require.Equal(t, loopdb.StateFailTimeout, status.State)
	require.NoError(t, <-errChan)
}

// TestCustomSweepConfTarget ensures we are able to sweep a Loop Out HTLC with a
// custom confirmation target.
func TestCustomSweepConfTarget(t *testing.T) {
	t.Run("stable protocol", func(t *testing.T) {
		testCustomSweepConfTarget(t)
	})

	t.Run("experimental protocol", func(t *testing.T) {
		loopdb.EnableExperimentalProtocol()
		defer loopdb.ResetCurrentProtocolVersion()

		testCustomSweepConfTarget(t)
	})
}

func testCustomSweepConfTarget(t *testing.T) {
	defer test.Guard(t)()

	// Setup logger for sweepbatcher.
	logger := btclog.NewSLogger(btclog.NewDefaultHandler(os.Stdout))
	logger.SetLevel(btclog.LevelTrace)
	sweepbatcher.UseLogger(logger.SubSystem("SWEEP"))

	lnd := test.NewMockLnd()
	ctx := test.NewContext(t, lnd)
	server := newServerMock(lnd)

	// Use the highest sweep confirmation target before we attempt to use
	// the default.
	testReq := *testRequest

	testReq.SweepConfTarget = testLoopOutMinOnChainCltvDelta -
		DefaultSweepConfTargetDelta - 1

	// Set on-chain HTLC CLTV.
	testReq.Expiry = ctx.Lnd.Height + testLoopOutMinOnChainCltvDelta

	// Set up custom fee estimates such that the lower confirmation target
	// yields a much higher fee rate.
	ctx.Lnd.SetFeeEstimate(testReq.SweepConfTarget, 250)
	ctx.Lnd.SetFeeEstimate(DefaultSweepConfTarget, 10000)
	ctx.Lnd.SetMinRelayFee(250)

	cfg := newSwapConfig(
		&lnd.LndServices, loopdb.NewStoreMock(t), server, nil,
		clock.NewTestClock(time.Unix(123, 0)),
	)

	initResult, err := newLoopOutSwap(
		context.Background(), cfg, ctx.Lnd.Height, &testReq,
	)
	require.NoError(t, err)
	swap := initResult.swap

	// Set up the required dependencies to execute the swap.
	//
	// TODO: create test context similar to loopInTestContext.
	sweeper := &sweep.Sweeper{Lnd: &lnd.LndServices}
	blockEpochChan := make(chan any)
	statusChan := make(chan SwapInfo)
	expiryChan := make(chan time.Time)
	timerFactory := func(expiry time.Duration) <-chan time.Time {
		return expiryChan
	}

	errChan := make(chan error, 2)

	batcherStore := sweepbatcher.NewStoreMock()

	sweepStore, err := sweepbatcher.NewSweepFetcherFromSwapStore(
		cfg.store, lnd.ChainParams,
	)
	require.NoError(t, err)

	batcher := sweepbatcher.NewBatcher(
		lnd.WalletKit, lnd.ChainNotifier, lnd.Signer,
		mockMuSig2SignSweep, mockVerifySchnorrSigSuccess,
		lnd.ChainParams, batcherStore, sweepStore,
	)

	tctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		err := batcher.Run(tctx)
		if err != nil {
			errChan <- err
		}
	}()

	go func() {
		err := swap.execute(tctx, &executeConfig{
			statusChan:       statusChan,
			blockEpochChan:   blockEpochChan,
			timerFactory:     timerFactory,
			sweeper:          sweeper,
			batcher:          batcher,
			cancelSwap:       server.CancelLoopOutSwap,
			verifySchnorrSig: mockVerifySchnorrSigFail,
		}, ctx.Lnd.Height)
		if err != nil {
			log.Error(err)
		}
		errChan <- err
	}()

	// The swap should be found in its initial state.
	cfg.store.(*loopdb.StoreMock).AssertLoopOutStored()
	state := <-statusChan
	require.Equal(t, loopdb.StateInitiated, state.State)

	// We'll then pay both the swap and prepay invoice, which should trigger
	// the server to publish the on-chain HTLC.
	signalSwapPaymentResult := ctx.AssertPaid(swapInvoiceDesc)
	signalPrepaymentResult := ctx.AssertPaid(prepayInvoiceDesc)

	signalSwapPaymentResult(nil)
	signalPrepaymentResult(nil)

	// Notify the confirmation notification for the HTLC.
	ctx.AssertRegisterConf(false, defaultConfirmations)

	blockEpochChan <- ctx.Lnd.Height + 1

	htlcTx := wire.NewMsgTx(2)
	htlcTx.AddTxOut(&wire.TxOut{
		Value:    int64(swap.AmountRequested),
		PkScript: swap.htlc.PkScript,
	})

	ctx.NotifyConf(htlcTx)

	// Assert that we made a query to track our payment, as required for
	// preimage push tracking.
	trackPayment := ctx.AssertTrackPayment()

	expiryChan <- time.Now()

	// The client should then register for a spend of the HTLC and attempt
	// to sweep it using the custom confirmation target.
	ctx.AssertRegisterSpendNtfn(swap.htlc.PkScript)

	ctx.AssertEpochListeners(1)

	err = ctx.Lnd.NotifyHeight(ctx.Lnd.Height + 1)
	require.NoError(t, err)

	// Expect a signing request for the HTLC success transaction.
	if !IsTaprootSwap(&swap.SwapContract) {
		<-ctx.Lnd.SignOutputRawChannel
	}

	cfg.store.(*loopdb.StoreMock).AssertLoopOutState(loopdb.StatePreimageRevealed)
	status := <-statusChan
	require.Equal(t, loopdb.StatePreimageRevealed, status.State)

	// When using taproot htlcs the flow is different as we do reveal the
	// preimage before sweeping in order for the server to trust us with
	// our MuSig2 signing attempts.
	if IsTaprootSwap(&swap.SwapContract) {
		preimage := <-server.preimagePush
		require.Equal(t, swap.Preimage, preimage)

		// Try MuSig2 signing first and fail it so that we go for a
		// normal sweep.
		for range maxMusigSweepRetries {
			expiryChan <- time.Now()
			preimage := <-server.preimagePush
			require.Equal(t, swap.Preimage, preimage)
		}

		<-ctx.Lnd.SignOutputRawChannel
	}

	// assertSweepTx performs some sanity checks on a sweep transaction to
	// ensure it was constructed correctly.
	assertSweepTx := func(expConfTarget int32) *wire.MsgTx {
		t.Helper()

		sweepTx := ctx.ReceiveTx()
		require.Equal(
			t, htlcTx.TxHash(),
			sweepTx.TxIn[0].PreviousOutPoint.Hash,
		)

		// The fee used for the sweep transaction is an estimate based
		// on the maximum witness size, so we should expect to see a
		// lower fee when using the actual witness size of the
		// transaction.
		fee := btcutil.Amount(
			htlcTx.TxOut[0].Value - sweepTx.TxOut[0].Value,
		)

		weight := blockchain.GetTransactionWeight(btcutil.NewTx(sweepTx))
		feeRate, err := ctx.Lnd.WalletKit.EstimateFeeRate(
			context.Background(), expConfTarget,
		)
		require.NoError(t, err, "unable to retrieve fee estimate")

		minFee := feeRate.FeeForWeight(lntypes.WeightUnit(weight))
		// Just an estimate that works to sanity check fee upper bound.
		maxFee := btcutil.Amount(float64(minFee) * 1.5)

		require.GreaterOrEqual(t, fee, minFee)
		require.LessOrEqual(t, fee, maxFee)

		return sweepTx
	}

	// The sweep should have a fee that corresponds to the custom
	// confirmation target.
	sweepTx := assertSweepTx(testReq.SweepConfTarget)

	// Once we have published an on chain sweep, we expect a preimage to
	// have been pushed to our server.
	if !IsTaprootSwap(&swap.SwapContract) {
		preimage := <-server.preimagePush
		require.Equal(t, swap.Preimage, preimage)
	}

	// Now that we have pushed our preimage to the server, we send an update
	// indicating that our off chain htlc is settled. We do this so that
	// we don't have to keep consuming preimage pushes from our server mock
	// for every sweep attempt.
	trackPayment.Updates <- lndclient.PaymentStatus{
		State: lnrpc.Payment_SUCCEEDED,
	}

	// Notify the batch for the spend.
	ctx.NotifySpend(sweepTx, 0)

	// After receiving the notification the batch will start monitoring the
	// confirmations.
	ctx.AssertRegisterConf(true, 3)

	// Send the batch confirmation so the batch exits cleanly.
	ctx.NotifyConf(sweepTx)

	cfg.store.(*loopdb.StoreMock).AssertLoopOutState(loopdb.StateSuccess)
	status = <-statusChan
	require.Equal(t, loopdb.StateSuccess, status.State)
	require.NoError(t, <-errChan)
}

// TestPreimagePush tests or logic that decides whether to push our preimage to
// the server. First, we test the case where we have not yet disclosed our
// preimage with a sweep, so we do not want to push our preimage yet. Next, we
// broadcast a sweep attempt and push our preimage to the server. In this stage
// we mock a server failure by not sending a settle update for our payment.
// Finally, we make a last sweep attempt, push the preimage (because we have
// not detected our settle) and settle the off chain htlc, indicating that the
// server successfully settled using the preimage push. In this test, we need
// to start with a fee rate that will be too high, then progress to an
// acceptable one.
func TestPreimagePush(t *testing.T) {
	t.Run("stable protocol", func(t *testing.T) {
		testPreimagePush(t)
	})

	t.Run("experimental protocol", func(t *testing.T) {
		loopdb.EnableExperimentalProtocol()
		defer loopdb.ResetCurrentProtocolVersion()

		testPreimagePush(t)
	})
}

func testPreimagePush(t *testing.T) {
	defer test.Guard(t)()

	lnd := test.NewMockLnd()
	ctx := test.NewContext(t, lnd)
	server := newServerMock(lnd)

	testReq := *testRequest
	testReq.SweepConfTarget = 10
	testReq.Expiry = ctx.Lnd.Height + testLoopOutMinOnChainCltvDelta

	// We set our mock fee estimate for our target sweep confs to be our
	// max miner fee *2, so that our fee will definitely be above what we
	// are willing to pay, and we will not sweep.
	ctx.Lnd.SetFeeEstimate(
		testReq.SweepConfTarget, chainfee.SatPerKWeight(
			testReq.MaxMinerFee*2,
		),
	)

	cfg := newSwapConfig(
		&lnd.LndServices, loopdb.NewStoreMock(t), server, nil,
		clock.NewTestClock(time.Unix(123, 0)),
	)

	initResult, err := newLoopOutSwap(
		context.Background(), cfg, ctx.Lnd.Height, &testReq,
	)
	require.NoError(t, err)
	swap := initResult.swap

	// Set up the required dependencies to execute the swap.
	sweeper := &sweep.Sweeper{Lnd: &lnd.LndServices}
	blockEpochChan := make(chan any)
	statusChan := make(chan SwapInfo)
	expiryChan := make(chan time.Time)
	timerFactory := func(_ time.Duration) <-chan time.Time {
		return expiryChan
	}

	errChan := make(chan error, 2)

	batcherStore := sweepbatcher.NewStoreMock()

	sweepStore, err := sweepbatcher.NewSweepFetcherFromSwapStore(
		cfg.store, lnd.ChainParams,
	)
	require.NoError(t, err)

	batcher := sweepbatcher.NewBatcher(
		lnd.WalletKit, lnd.ChainNotifier, lnd.Signer,
		mockMuSig2SignSweep, mockVerifySchnorrSigSuccess,
		lnd.ChainParams, batcherStore, sweepStore,
	)

	tctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		err := batcher.Run(tctx)
		if err != nil {
			errChan <- err
		}
	}()

	go func() {
		err := swap.execute(tctx, &executeConfig{
			statusChan:       statusChan,
			blockEpochChan:   blockEpochChan,
			timerFactory:     timerFactory,
			sweeper:          sweeper,
			batcher:          batcher,
			cancelSwap:       server.CancelLoopOutSwap,
			verifySchnorrSig: mockVerifySchnorrSigFail,
		}, ctx.Lnd.Height)
		if err != nil {
			log.Error(err)
		}
		errChan <- err
	}()

	// The swap should be found in its initial state.
	cfg.store.(*loopdb.StoreMock).AssertLoopOutStored()
	state := <-statusChan
	require.Equal(t, loopdb.StateInitiated, state.State)

	// We'll then pay both the swap and prepay invoice, which should trigger
	// the server to publish the on-chain HTLC.
	signalSwapPaymentResult := ctx.AssertPaid(swapInvoiceDesc)
	signalPrepaymentResult := ctx.AssertPaid(prepayInvoiceDesc)

	signalSwapPaymentResult(nil)
	signalPrepaymentResult(nil)

	// Notify the confirmation notification for the HTLC.
	ctx.AssertRegisterConf(false, defaultConfirmations)

	blockEpochChan <- ctx.Lnd.Height + 1

	htlcTx := wire.NewMsgTx(2)
	htlcTx.AddTxOut(&wire.TxOut{
		Value:    int64(swap.AmountRequested),
		PkScript: swap.htlc.PkScript,
	})

	ctx.NotifyConf(htlcTx)

	// Assert that we made a query to track our payment, as required for
	// preimage push tracking.
	trackPayment := ctx.AssertTrackPayment()

	// Tick the expiry channel, we are still using our client confirmation
	// target at this stage which has fees higher than our max acceptable
	// fee. We do not expect a sweep attempt at this point. Since our
	// preimage is not revealed, we also do not expect a preimage push.
	expiryChan <- testTime

	// The client should then register for a spend of the HTLC and attempt
	// to sweep it using the custom confirmation target.
	ctx.AssertRegisterSpendNtfn(swap.htlc.PkScript)

	ctx.AssertEpochListeners(1)

	err = ctx.Lnd.NotifyHeight(ctx.Lnd.Height + 1)
	require.NoError(t, err)

	// When using taproot htlcs the flow is different as we do reveal the
	// preimage before sweeping in order for the server to trust us with
	// our MuSig2 signing attempts.
	if IsTaprootSwap(&swap.SwapContract) {
		cfg.store.(*loopdb.StoreMock).AssertLoopOutState(
			loopdb.StatePreimageRevealed,
		)
		status := <-statusChan
		require.Equal(t, loopdb.StatePreimageRevealed, status.State)

		preimage := <-server.preimagePush
		require.Equal(t, swap.Preimage, preimage)

		<-ctx.Lnd.SignOutputRawChannel

		// We expect the sweep tx to have been published.
		ctx.ReceiveTx()
	}

	// Since we don't have a reliable mechanism to non-intrusively avoid
	// races by setting the fee estimate too soon, let's sleep here a bit
	// to ensure the first sweep fails.
	time.Sleep(500 * time.Millisecond)

	// Now we decrease our fees for the swap's confirmation target to less
	// than the maximum miner fee.
	ctx.Lnd.SetFeeEstimate(testReq.SweepConfTarget, chainfee.SatPerKWeight(
		testReq.MaxMinerFee/2,
	))

	// Now when we report a new block and tick our expiry fee timer, and
	// fees are acceptably low so we expect our sweep to be published.
	blockEpochChan <- ctx.Lnd.Height + 2

	err = ctx.Lnd.NotifyHeight(ctx.Lnd.Height + 2)
	require.NoError(t, err)

	expiryChan <- testTime

	if IsTaprootSwap(&swap.SwapContract) {
		preimage := <-server.preimagePush
		require.Equal(t, swap.Preimage, preimage)
	}

	// Expect a signing request for the HTLC success transaction.
	<-ctx.Lnd.SignOutputRawChannel

	if !IsTaprootSwap(&swap.SwapContract) {
		// This is the first time we have swept, so we expect our
		// preimage revealed state to be set.
		cfg.store.(*loopdb.StoreMock).AssertLoopOutState(
			loopdb.StatePreimageRevealed,
		)
		status := <-statusChan
		require.Equal(t, loopdb.StatePreimageRevealed, status.State)
	}

	// We expect the sweep tx to have been published.
	ctx.ReceiveTx()

	if !IsTaprootSwap(&swap.SwapContract) {
		// Once we have published an on chain sweep, we expect a
		// preimage to have been pushed to the server after the sweep.
		preimage := <-server.preimagePush
		require.Equal(t, swap.Preimage, preimage)
	}

	// To mock a server failure, we do not send a payment settled update
	// for our off chain payment yet. We also do not confirm our sweep on
	// chain yet so we can test our preimage push retry logic. Instead, we
	// tick the expiry chan again to prompt another sweep.
	expiryChan <- testTime

	err = ctx.Lnd.NotifyHeight(ctx.Lnd.Height + 2)
	require.NoError(t, err)

	if IsTaprootSwap(&swap.SwapContract) {
		preimage := <-server.preimagePush
		require.Equal(t, swap.Preimage, preimage)
	}

	// We expect another signing request for out sweep, and publish of our
	// sweep transaction.
	<-ctx.Lnd.SignOutputRawChannel
	ctx.ReceiveTx()

	// Since we have not yet been notified of an off chain settle, and we
	// have attempted to sweep again, we expect another preimage push
	// attempt.

	if !IsTaprootSwap(&swap.SwapContract) {
		preimage := <-server.preimagePush
		require.Equal(t, swap.Preimage, preimage)
	}

	// This time, we send a payment succeeded update into our payment stream
	// to reflect that the server received our preimage push and settled off
	// chain.
	trackPayment.Updates <- lndclient.PaymentStatus{
		State: lnrpc.Payment_SUCCEEDED,
	}

	// We tick one last time, this time expecting a sweep but no preimage
	// push. The test's mocked preimage channel is un-buffered, so our test
	// would hang if we pushed the preimage here.
	expiryChan <- testTime

	err = ctx.Lnd.NotifyHeight(ctx.Lnd.Height + 2)
	require.NoError(t, err)

	<-ctx.Lnd.SignOutputRawChannel
	sweepTx := ctx.ReceiveTx()

	// Finally, we put this swap out of its misery and notify a successful
	// spend our sweepTx and assert that the swap succeeds.
	ctx.NotifySpend(sweepTx, 0)

	// After receiving the spend ntfn the batch will start monitoring for
	// confs.
	ctx.AssertRegisterConf(true, 3)

	cfg.store.(*loopdb.StoreMock).AssertLoopOutState(loopdb.StateSuccess)
	status := <-statusChan
	require.Equal(t, loopdb.StateSuccess, status.State)

	require.NoError(t, <-errChan)
}

// errRevealStore is returned by revealFailStore when the swap stores
// StatePreimageRevealed.
var errRevealStore = errors.New("cannot store preimage revealed")

// revealFailStore is a swap store that fails updates whose context is done,
// as the SQL store does. If failReveal is set, it also fails to store
// StatePreimageRevealed.
type revealFailStore struct {
	*loopdb.StoreMock

	failReveal bool
}

// UpdateLoopOut fails if the context is done or if it should fail to store
// StatePreimageRevealed. It passes all other updates to the wrapped store.
func (s *revealFailStore) UpdateLoopOut(ctx context.Context,
	hash lntypes.Hash, updateTime time.Time,
	state loopdb.SwapStateData) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	if s.failReveal && state.State == loopdb.StatePreimageRevealed {
		return errRevealStore
	}

	return s.StoreMock.UpdateLoopOut(ctx, hash, updateTime, state)
}

// errFetchSweep is returned by recordingSweepFetcher if it is set to fail.
var errFetchSweep = errors.New("cannot fetch sweep")

// recordingSweepFetcher is a sweep fetcher that records whether the batcher
// fetched a sweep. The batcher fetches the sweep in AddSweep before it takes
// the sweep over. If fail is set, the fetch fails, so AddSweep returns an
// error before the batcher takes the sweep. If cancel is set, the fetch calls
// it first, as if the client shut down while AddSweep ran.
type recordingSweepFetcher struct {
	sweepbatcher.SweepFetcher

	fail    bool
	cancel  context.CancelFunc
	fetched atomic.Bool
}

// FetchSweep records the call and passes it to the wrapped fetcher.
func (f *recordingSweepFetcher) FetchSweep(ctx context.Context,
	hash lntypes.Hash, outpoint wire.OutPoint) (*sweepbatcher.SweepInfo,
	error) {

	f.fetched.Store(true)

	if f.cancel != nil {
		f.cancel()
	}

	if f.fail {
		return nil, errFetchSweep
	}

	return f.SweepFetcher.FetchSweep(ctx, hash, outpoint)
}

// revealFailure says which step fails when the sweep timer of
// TestLoopOutRevealStoredBeforeSweep fires.
type revealFailure int

const (
	// revealStoreFails makes storing StatePreimageRevealed fail.
	revealStoreFails revealFailure = iota

	// revealAddSweepFails makes AddSweep fail.
	revealAddSweepFails

	// revealAddSweepShutdown makes AddSweep fail because the client shuts
	// down while it runs.
	revealAddSweepShutdown
)

// TestLoopOutRevealStoredBeforeSweep tests that the swap stores
// StatePreimageRevealed before it hands the sweep to the sweepbatcher. If
// storing the state fails, the sweep must not reach the sweepbatcher. If
// AddSweep fails, also during shutdown, the swap must store its previous
// state again, because the preimage was not revealed.
func TestLoopOutRevealStoredBeforeSweep(t *testing.T) {
	t.Run("store fails", func(t *testing.T) {
		testLoopOutRevealStoredBeforeSweep(t, revealStoreFails)
	})

	t.Run("add sweep fails", func(t *testing.T) {
		testLoopOutRevealStoredBeforeSweep(t, revealAddSweepFails)
	})

	t.Run("add sweep fails on shutdown", func(t *testing.T) {
		testLoopOutRevealStoredBeforeSweep(t, revealAddSweepShutdown)
	})
}

// testLoopOutRevealStoredBeforeSweep runs the swap until the sweep timer
// fires and makes the given step fail.
func testLoopOutRevealStoredBeforeSweep(t *testing.T,
	failure revealFailure) {

	defer test.Guard(t)()

	lnd := test.NewMockLnd()
	ctx := test.NewContext(t, lnd)
	server := newServerMock(lnd)

	testReq := *testRequest
	testReq.Expiry = ctx.Lnd.Height + testLoopOutMinOnChainCltvDelta

	storeMock := loopdb.NewStoreMock(t)
	swapStore := &revealFailStore{
		StoreMock:  storeMock,
		failReveal: failure == revealStoreFails,
	}
	cfg := newSwapConfig(
		&lnd.LndServices, swapStore, server, nil,
		clock.NewTestClock(time.Unix(123, 0)),
	)

	initResult, err := newLoopOutSwap(
		context.Background(), cfg, ctx.Lnd.Height, &testReq,
	)
	require.NoError(t, err)
	swap := initResult.swap

	sweeper := &sweep.Sweeper{Lnd: &lnd.LndServices}
	blockEpochChan := make(chan any)
	statusChan := make(chan SwapInfo)
	expiryChan := make(chan time.Time)
	timerFactory := func(_ time.Duration) <-chan time.Time {
		return expiryChan
	}

	tctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	batcherStore := sweepbatcher.NewStoreMock()

	sweepStore, err := sweepbatcher.NewSweepFetcherFromSwapStore(
		cfg.store, lnd.ChainParams,
	)
	require.NoError(t, err)
	sweepFetcher := &recordingSweepFetcher{
		SweepFetcher: sweepStore,
		fail:         failure != revealStoreFails,
	}
	if failure == revealAddSweepShutdown {
		sweepFetcher.cancel = cancel
	}

	batcher := sweepbatcher.NewBatcher(
		lnd.WalletKit, lnd.ChainNotifier, lnd.Signer,
		mockMuSig2SignSweep, mockVerifySchnorrSigSuccess,
		lnd.ChainParams, batcherStore, sweepFetcher,
	)

	go func() {
		_ = batcher.Run(tctx)
	}()

	errChan := make(chan error, 1)
	go func() {
		errChan <- swap.execute(tctx, &executeConfig{
			statusChan:       statusChan,
			blockEpochChan:   blockEpochChan,
			timerFactory:     timerFactory,
			sweeper:          sweeper,
			batcher:          batcher,
			cancelSwap:       server.CancelLoopOutSwap,
			verifySchnorrSig: mockVerifySchnorrSigFail,
		}, ctx.Lnd.Height)
	}()

	storeMock.AssertLoopOutStored()
	state := <-statusChan
	require.Equal(t, loopdb.StateInitiated, state.State)

	// Pay both invoices so that the server publishes the htlc.
	signalSwapPaymentResult := ctx.AssertPaid(swapInvoiceDesc)
	signalPrepaymentResult := ctx.AssertPaid(prepayInvoiceDesc)
	signalSwapPaymentResult(nil)
	signalPrepaymentResult(nil)

	ctx.AssertRegisterConf(false, defaultConfirmations)

	blockEpochChan <- ctx.Lnd.Height + 1

	htlcTx := wire.NewMsgTx(2)
	htlcTx.AddTxOut(&wire.TxOut{
		Value:    int64(swap.AmountRequested),
		PkScript: swap.htlc.PkScript,
	})
	htlcOutpoint := wire.OutPoint{Hash: htlcTx.TxHash()}

	ctx.NotifyConf(htlcTx)
	ctx.AssertTrackPayment()

	// Fire the sweep timer.
	expiryChan <- testTime

	switch failure {
	case revealAddSweepFails:
		// The swap stores StatePreimageRevealed, AddSweep fails, and
		// the swap stores StateInitiated again.
		storeMock.AssertLoopOutState(loopdb.StatePreimageRevealed)
		storeMock.AssertLoopOutState(loopdb.StateInitiated)

		status := <-statusChan
		require.Equal(t, loopdb.StateFailTemporary, status.State)
		require.ErrorIs(t, <-errChan, errFetchSweep)
		require.True(t, sweepFetcher.fetched.Load())
		require.False(t, batcherStore.AssertSweepStored(htlcOutpoint))

		return

	case revealAddSweepShutdown:
		// The swap context is canceled while AddSweep runs. The swap
		// must still store StateInitiated again. It sends no update,
		// because its context is done.
		storeMock.AssertLoopOutState(loopdb.StatePreimageRevealed)
		storeMock.AssertLoopOutState(loopdb.StateInitiated)

		// The batcher shares the canceled context, so AddSweep
		// returns ErrBatcherShuttingDown if Run has already exited,
		// and context.Canceled otherwise.
		err := <-errChan
		require.True(t, errors.Is(err, context.Canceled) ||
			errors.Is(err, sweepbatcher.ErrBatcherShuttingDown),
			"unexpected error: %v", err)
		require.False(t, batcherStore.AssertSweepStored(htlcOutpoint))

		return
	}

	// The swap tries to store StatePreimageRevealed, which fails.
	status := <-statusChan
	require.Equal(t, loopdb.StateFailTemporary, status.State)
	require.ErrorIs(t, <-errChan, errRevealStore)

	// The swap must not have handed the sweep to the sweepbatcher, so the
	// sweepbatcher neither watches nor stores it.
	require.False(
		t, sweepFetcher.fetched.Load(),
		"sweep was handed to the sweepbatcher",
	)
	select {
	case <-lnd.RegisterSpendChannel:
		t.Fatal("sweepbatcher registered a spend")

	default:
	}
	require.False(t, batcherStore.AssertSweepStored(htlcOutpoint))
}

// TestFailedOffChainCancellation tests sending of a cancellation message to
// the server when a swap fails due to off-chain routing. The cancellation must
// name the payment that actually failed.
func TestFailedOffChainCancellation(t *testing.T) {
	for _, failedPayment := range []paymentType{
		paymentTypeInvoice, paymentTypePrepay,
	} {
		name := "swap invoice"
		if failedPayment == paymentTypePrepay {
			name = "prepay"
		}

		t.Run(name+" stable protocol", func(t *testing.T) {
			testFailedOffChainCancellation(t, failedPayment, false)
		})

		t.Run(name+" experimental protocol", func(t *testing.T) {
			loopdb.EnableExperimentalProtocol()
			defer loopdb.ResetCurrentProtocolVersion()

			testFailedOffChainCancellation(t, failedPayment, false)
		})
	}
}

// TestBlindedLoopOutCancellation verifies that failure of either blinded
// invoice cancels the swap using the separately supplied payment address.
func TestBlindedLoopOutCancellation(t *testing.T) {
	for _, payment := range []paymentType{
		paymentTypeInvoice, paymentTypePrepay,
	} {
		name := "swap invoice"
		if payment == paymentTypePrepay {
			name = "prepay"
		}
		t.Run(name, func(t *testing.T) {
			testFailedOffChainCancellation(t, payment, true)
		})
	}
}

func testFailedOffChainCancellation(t *testing.T, failedPayment paymentType,
	blinded bool) {

	defer test.Guard(t)()

	lnd := test.NewMockLnd()
	ctx := test.NewContext(t, lnd)
	server := newServerMock(lnd)

	testReq := *testRequest
	testReq.Expiry = lnd.Height + 20

	cfg := newSwapConfig(
		&lnd.LndServices, loopdb.NewStoreMock(t), server, nil,
		clock.NewTestClock(time.Unix(123, 0)),
	)

	secret := [32]byte{9, 8, 7}
	if blinded {
		cfg.server = &blindedServerMock{
			serverMock: server, secret: &secret,
		}
	}

	initResult, err := newLoopOutSwap(
		t.Context(), cfg, lnd.Height, &testReq,
	)
	require.NoError(t, err)
	swap := initResult.swap

	// Set up the required dependencies to execute the swap.
	sweeper := &sweep.Sweeper{Lnd: &lnd.LndServices}
	blockEpochChan := make(chan any)
	statusChan := make(chan SwapInfo)
	expiryChan := make(chan time.Time)
	timerFactory := func(_ time.Duration) <-chan time.Time {
		return expiryChan
	}

	errChan := make(chan error)
	go func() {
		cfg := &executeConfig{
			statusChan:       statusChan,
			sweeper:          sweeper,
			blockEpochChan:   blockEpochChan,
			timerFactory:     timerFactory,
			cancelSwap:       server.CancelLoopOutSwap,
			verifySchnorrSig: mockVerifySchnorrSigFail,
		}

		err := swap.execute(t.Context(), cfg, ctx.Lnd.Height)
		errChan <- err
	}()

	// The swap should be found in its initial state.
	cfg.store.(*loopdb.StoreMock).AssertLoopOutStored()
	state := <-statusChan
	require.Equal(t, loopdb.StateInitiated, state.State)

	// Assert that we register for htlc confirmation notifications.
	ctx.AssertRegisterConf(false, defaultConfirmations)

	// We expect prepayment and invoice to be dispatched, order is unknown.
	pmt1 := <-ctx.Lnd.RouterSendPaymentChannel
	pmt2 := <-ctx.Lnd.RouterSendPaymentChannel

	failUpdate := lndclient.PaymentStatus{
		State:         lnrpc.Payment_FAILED,
		FailureReason: lnrpc.PaymentFailureReason_FAILURE_REASON_ERROR,
		Htlcs: []*lndclient.HtlcAttempt{
			{
				// Include a non-failed htlc to test that we
				// only report failed htlcs.
				Status: lnrpc.HTLCAttempt_IN_FLIGHT,
			},
			// Add one htlc that failed within the server's
			// infrastructure.
			{
				Status: lnrpc.HTLCAttempt_FAILED,
				Route: &lnrpc.Route{
					Hops: []*lnrpc.Hop{
						{}, {}, {},
					},
				},
				Failure: &lndclient.HtlcFailure{
					FailureSourceIndex: 1,
				},
			},
			// Add one htlc that failed in the network at large.
			{
				Status: lnrpc.HTLCAttempt_FAILED,
				Route: &lnrpc.Route{
					Hops: []*lnrpc.Hop{
						{}, {}, {}, {}, {},
					},
				},
				Failure: &lndclient.HtlcFailure{
					FailureSourceIndex: 1,
				},
			},
		},
	}

	successUpdate := lndclient.PaymentStatus{
		State: lnrpc.Payment_SUCCEEDED,
	}

	// Fail the requested payment and let the other one succeed.
	swapPayment, prepayPayment := pmt1, pmt2
	if pmt1.Invoice == swap.LoopOutContract.PrepayInvoice {
		swapPayment, prepayPayment = pmt2, pmt1
	}
	require.Equal(t, swap.LoopOutContract.SwapInvoice, swapPayment.Invoice)
	require.Equal(
		t, swap.LoopOutContract.PrepayInvoice, prepayPayment.Invoice,
	)
	failed, succeeded := swapPayment, prepayPayment
	if failedPayment == paymentTypePrepay {
		failed, succeeded = prepayPayment, swapPayment
	}
	succeeded.TrackPaymentMessage.Updates <- successUpdate
	failed.TrackPaymentMessage.Updates <- failUpdate

	invoice, err := zpay32.Decode(
		swap.LoopOutContract.SwapInvoice, lnd.ChainParams,
	)
	require.NoError(t, err)

	var payAddr [32]byte
	if blinded {
		require.True(t, invoice.PaymentAddr.IsNone())
		payAddr = secret
	} else {
		payAddr = invoice.PaymentAddr.UnwrapOrFail(t)
	}
	swapCancellation := &outCancelDetails{
		hash:        swap.hash,
		paymentAddr: payAddr,
		metadata: routeCancelMetadata{
			paymentType:   failedPayment,
			failureReason: failUpdate.FailureReason,
			attempts: []uint32{
				2,
				math.MaxUint32,
			},
		},
	}
	server.assertSwapCanceled(t, swapCancellation)

	// Finally, the swap should be recorded with failed off chain timeout.
	cfg.store.(*loopdb.StoreMock).AssertLoopOutState(
		loopdb.StateFailOffchainPayments,
	)
	state = <-statusChan
	require.Equal(t, state.State, loopdb.StateFailOffchainPayments)
	require.NoError(t, <-errChan)
}

// TestLoopOutMuSig2Sweep tests the loop out sweep flow when the MuSig2 signing
// process is successful.
func TestLoopOutMuSig2Sweep(t *testing.T) {
	for _, blinded := range []bool{false, true} {
		name := "ordinary invoices"
		if blinded {
			name = "blinded invoices"
		}
		t.Run(name, func(t *testing.T) {
			testLoopOutMuSig2Sweep(t, blinded)
		})
	}
}

func testLoopOutMuSig2Sweep(t *testing.T, blinded bool) {
	defer test.Guard(t)()

	// TODO(bhandras): remove when MuSig2 is default.
	loopdb.EnableExperimentalProtocol()
	defer loopdb.ResetCurrentProtocolVersion()

	lnd := test.NewMockLnd()
	ctx := test.NewContext(t, lnd)
	server := newServerMock(lnd)

	testReq := *testRequest
	testReq.SweepConfTarget = 10
	testReq.Expiry = ctx.Lnd.Height + testLoopOutMinOnChainCltvDelta

	// We set our mock fee estimate for our target sweep confs to be our
	// max miner fee * 2. With MuSig2 we still expect that the client will
	// publish the sweep but with the fee clamped to the maximum allowed
	// miner fee as the preimage is revealed before the sweep txn is
	// published.
	ctx.Lnd.SetFeeEstimate(
		testReq.SweepConfTarget, chainfee.SatPerKWeight(
			testReq.MaxMinerFee*2,
		),
	)

	cfg := newSwapConfig(
		&lnd.LndServices, loopdb.NewStoreMock(t), server, nil,
		clock.NewTestClock(time.Unix(123, 0)),
	)

	secret := [32]byte{9, 8, 7}
	if blinded {
		cfg.server = &blindedServerMock{
			serverMock: server, secret: &secret,
		}
	}

	initResult, err := newLoopOutSwap(
		t.Context(), cfg, ctx.Lnd.Height, &testReq,
	)
	require.NoError(t, err)
	swap := initResult.swap

	// Set up the required dependencies to execute the swap.
	sweeper := &sweep.Sweeper{Lnd: &lnd.LndServices}
	blockEpochChan := make(chan any)
	statusChan := make(chan SwapInfo)
	expiryChan := make(chan time.Time)
	timerFactory := func(_ time.Duration) <-chan time.Time {
		return expiryChan
	}

	// Mock a successful signature verify to make sure we don't fail
	// creating the MuSig2 sweep.
	mockVerifySchnorrSigSuccess := func(pubKey *btcec.PublicKey, hash,
		sig []byte) error {

		return nil
	}

	errChan := make(chan error, 2)

	batcherStore := sweepbatcher.NewStoreMock()

	sweepStore, err := sweepbatcher.NewSweepFetcherFromSwapStore(
		cfg.store, lnd.ChainParams,
	)
	require.NoError(t, err)

	// A cooperative keyspend must authenticate using the explicit secret
	// when the invoice does not expose its payment address.
	signSweep := mockMuSig2SignSweep
	if blinded {
		signSweep = func(ctx context.Context,
			version loopdb.ProtocolVersion, hash lntypes.Hash,
			addr [32]byte, nonce, psbt []byte,
			prevouts map[wire.OutPoint]*wire.TxOut) (
			[]byte, []byte, error) {

			if addr != secret {
				return nil, nil, errors.New("incorrect payment address")
			}
			return mockMuSig2SignSweep(
				ctx, version, hash, addr, nonce, psbt, prevouts,
			)
		}
	}

	batcher := sweepbatcher.NewBatcher(
		lnd.WalletKit, lnd.ChainNotifier, lnd.Signer,
		signSweep, mockVerifySchnorrSigSuccess,
		lnd.ChainParams, batcherStore, sweepStore,
	)

	tctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		err := batcher.Run(tctx)
		if err != nil {
			errChan <- err
		}
	}()

	go func() {
		err := swap.execute(tctx, &executeConfig{
			statusChan:       statusChan,
			blockEpochChan:   blockEpochChan,
			timerFactory:     timerFactory,
			sweeper:          sweeper,
			batcher:          batcher,
			cancelSwap:       server.CancelLoopOutSwap,
			verifySchnorrSig: mockVerifySchnorrSigSuccess,
		}, ctx.Lnd.Height)
		if err != nil {
			log.Error(err)
		}
		errChan <- err
	}()

	// The swap should be found in its initial state.
	cfg.store.(*loopdb.StoreMock).AssertLoopOutStored()
	state := <-statusChan
	require.Equal(t, loopdb.StateInitiated, state.State)

	// We'll then pay both the swap and prepay invoice, which should trigger
	// the server to publish the on-chain HTLC.
	signalSwapPaymentResult := ctx.AssertPaid(swapInvoiceDesc)
	signalPrepaymentResult := ctx.AssertPaid(prepayInvoiceDesc)

	signalSwapPaymentResult(nil)
	signalPrepaymentResult(nil)

	// Notify the confirmation notification for the HTLC.
	ctx.AssertRegisterConf(false, defaultConfirmations)

	blockEpochChan <- ctx.Lnd.Height + 1

	htlcTx := wire.NewMsgTx(2)
	htlcTx.AddTxOut(&wire.TxOut{
		Value:    int64(swap.AmountRequested),
		PkScript: swap.htlc.PkScript,
	})

	ctx.NotifyConf(htlcTx)

	// Assert that we made a query to track our payment, as required for
	// preimage push tracking.
	trackPayment := ctx.AssertTrackPayment()

	// Tick the expiry channel, we are still using our client confirmation
	// target at this stage which has fees higher than our max acceptable
	// fee. We do not expect a sweep attempt at this point. Since our
	// preimage is not revealed, we also do not expect a preimage push.
	expiryChan <- testTime

	// The client should then register for a spend of the HTLC and attempt
	// to sweep it using the custom confirmation target.
	ctx.AssertRegisterSpendNtfn(swap.htlc.PkScript)

	ctx.AssertEpochListeners(1)

	err = ctx.Lnd.NotifyHeight(ctx.Lnd.Height + 1)
	require.NoError(t, err)

	// When using taproot htlcs the flow is different as we do reveal the
	// preimage before sweeping in order for the server to trust us with
	// our MuSig2 signing attempts.
	cfg.store.(*loopdb.StoreMock).AssertLoopOutState(
		loopdb.StatePreimageRevealed,
	)
	status := <-statusChan
	require.Equal(t, loopdb.StatePreimageRevealed, status.State)

	preimage := <-server.preimagePush
	require.Equal(t, swap.Preimage, preimage)

	// We expect the sweep tx to have been published.
	ctx.ReceiveTx()

	// Since we don't have a reliable mechanism to non-intrusively avoid
	// races by setting the fee estimate too soon, let's sleep here a bit
	// to ensure the first sweep fails.
	time.Sleep(500 * time.Millisecond)

	// Now we decrease our fees for the swap's confirmation target to less
	// than the maximum miner fee.
	ctx.Lnd.SetFeeEstimate(testReq.SweepConfTarget, chainfee.SatPerKWeight(
		testReq.MaxMinerFee/2,
	))

	// Now when we report a new block and tick our expiry fee timer, and
	// fees are acceptably low so we expect our sweep to be published.
	blockEpochChan <- ctx.Lnd.Height + 2

	err = ctx.Lnd.NotifyHeight(ctx.Lnd.Height + 2)
	require.NoError(t, err)

	expiryChan <- testTime

	preimage = <-server.preimagePush
	require.Equal(t, swap.Preimage, preimage)

	// We expect the sweep tx to have been published.
	sweepTx := ctx.ReceiveTx()

	// This time, we send a payment succeeded update into our payment stream
	// to reflect that the server received our preimage push and settled off
	// chain.
	trackPayment.Updates <- lndclient.PaymentStatus{
		State: lnrpc.Payment_SUCCEEDED,
	}

	// Make sure our sweep tx has a single witness indicating keyspend.
	require.Len(t, sweepTx.TxIn[0].Witness, 1)

	// Finally, we put this swap out of its misery and notify a successful
	// spend our sweepTx and assert that the swap succeeds.
	ctx.NotifySpend(sweepTx, 0)

	// After receiving the spend ntfn the batch will start monitoring for
	// confs.
	ctx.AssertRegisterConf(true, 3)

	cfg.store.(*loopdb.StoreMock).AssertLoopOutState(loopdb.StateSuccess)
	status = <-statusChan
	require.Equal(t, status.State, loopdb.StateSuccess)
	require.NoError(t, <-errChan)
}
