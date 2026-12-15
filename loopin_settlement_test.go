package loop

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/chainntnfs"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// testInvoiceHtlc is an htlc of a swap invoice update in a test.
type testInvoiceHtlc struct {
	amt   btcutil.Amount
	state lnrpc.InvoiceHTLCState
}

// swapInvoiceUpdate returns an update of the swap invoice in the given state
// that lists the given htlcs. Like lnd, it reports the total of all htlcs as
// the paid amount.
func swapInvoiceUpdate(state invpkg.ContractState, preimageReleased bool,
	htlcs ...testInvoiceHtlc) lndclient.InvoiceUpdate {

	update := lndclient.InvoiceUpdate{
		State:            state,
		PreimageReleased: preimageReleased,
	}

	for _, htlc := range htlcs {
		amt := lnwire.NewMSatFromSatoshis(htlc.amt)
		update.AmountPaid += amt
		update.Htlcs = append(update.Htlcs, lndclient.InvoiceHtlc{
			Amount: amt,
			State:  htlc.state,
		})
	}
	update.AmtPaid = update.AmountPaid.ToSatoshis()

	return update
}

// sendInvoiceUpdate sends an update of the swap invoice. Like lndclient, it
// ends the subscription after a final invoice state.
func (c *loopInTestContext) sendInvoiceUpdate(update lndclient.InvoiceUpdate) {
	c.swapInvoiceSubscription.Update <- update

	if update.State.IsFinal() {
		close(c.swapInvoiceSubscription.Update)
		close(c.swapInvoiceSubscription.Err)
	}
}

// requireNoUpdate asserts that the swap reports no state update.
func (c *loopInTestContext) requireNoUpdate(t *testing.T) {
	t.Helper()

	select {
	case info := <-c.statusChan:
		t.Fatalf("unexpected swap update to %v", info.State)

	case <-time.After(100 * time.Millisecond):
	}
}

// invoiceAmount returns the amount of the swap invoice.
func (e *expiringLoopIn) invoiceAmount(t *testing.T) btcutil.Amount {
	t.Helper()

	invoice, err := e.ctx.lnd.Client.LookupInvoice(
		context.Background(), e.swap.hash,
	)
	require.NoError(t, err)

	return invoice.Amount.ToSatoshis()
}

// spendHtlcWithPreimage confirms a spend of the htlc through its success
// path, as the server's sweep does.
func (e *expiringLoopIn) spendHtlcWithPreimage(t *testing.T) {
	t.Helper()

	witness, err := e.swap.htlc.GenSuccessWitness(
		[]byte{}, e.swap.contract.Preimage,
	)
	require.NoError(t, err)

	successTx := &wire.MsgTx{}
	successTx.AddTxIn(&wire.TxIn{Witness: witness})
	successTxHash := successTx.TxHash()

	e.ctx.lnd.SpendChannel <- &chainntnfs.SpendDetail{
		SpendingTx:        successTx,
		SpenderTxHash:     &successTxHash,
		SpenderInputIndex: 0,
	}
}

// requireSuccess asserts that the swap completes successfully with the given
// server cost.
func (e *expiringLoopIn) requireSuccess(t *testing.T,
	serverCost btcutil.Amount) {

	t.Helper()

	state := e.ctx.store.AssertLoopInState(loopdb.StateSuccess)
	e.ctx.assertState(loopdb.StateSuccess)
	require.Equal(t, serverCost, state.Cost.Server)
	require.NoError(t, <-e.errChan)
}

// TestLoopInPendingSettle asserts that a swap invoice whose preimage lnd
// released, but whose payment is still pending, does not count as paid, and
// that the swap completes once the payment settled, whether the server sweeps
// the htlc before or after that.
func TestLoopInPendingSettle(t *testing.T) {
	t.Run("settle before spend", func(t *testing.T) {
		testLoopInPendingSettle(t, false)
	})
	t.Run("spend before settle", func(t *testing.T) {
		testLoopInPendingSettle(t, true)
	})
}

func testLoopInPendingSettle(t *testing.T, spendFirst bool) {
	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	amt := e.invoiceAmount(t)

	e.ctx.sendInvoiceUpdate(
		swapInvoiceUpdate(invpkg.ContractOpen, false),
	)
	e.ctx.sendInvoiceUpdate(swapInvoiceUpdate(
		invpkg.ContractPendingSettle, true,
		testInvoiceHtlc{amt, lnrpc.InvoiceHTLCState_PENDING_SETTLE},
	))

	// The swap neither moves to the settled state nor reveals the htlc
	// key while the payment can still fail.
	e.ctx.requireNoUpdate(t)
	require.Zero(t, e.ctx.server.pushKeyCalls.Load())

	// The server learned the preimage, so it can sweep the htlc before
	// the payment settled.
	if spendFirst {
		e.spendHtlcWithPreimage(t)
		e.ctx.requireNoUpdate(t)
	}

	e.ctx.sendInvoiceUpdate(swapInvoiceUpdate(
		invpkg.ContractSettled, true,
		testInvoiceHtlc{amt, lnrpc.InvoiceHTLCState_SETTLED},
	))

	if !spendFirst {
		e.ctx.store.AssertLoopInState(loopdb.StateInvoiceSettled)
		e.ctx.assertState(loopdb.StateInvoiceSettled)
		e.spendHtlcWithPreimage(t)
	}

	e.requireSuccess(t, e.swap.AmountRequested-amt)
	require.Positive(t, e.ctx.server.pushKeyCalls.Load())
}

// TestLoopInRefundGatePendingSettle asserts that the expired htlc is not
// refunded while lnd refuses to cancel the swap invoice because it released
// its preimage, and that the refund follows the final payment outcome.
func TestLoopInRefundGatePendingSettle(t *testing.T) {
	// By default lnd reports a released preimage with a pending payment
	// as ACCEPTED with preimage_released. With
	// invoices.usestatuspendingsettle it reports PENDING_SETTLE.
	states := []struct {
		name  string
		state invpkg.ContractState
	}{
		{name: "accepted", state: invpkg.ContractAccepted},
		{name: "pending settle", state: invpkg.ContractPendingSettle},
	}

	for _, s := range states {
		t.Run(s.name+", payment settles", func(t *testing.T) {
			testLoopInRefundGatePendingSettle(t, s.state, true)
		})
		t.Run(s.name+", payment fails", func(t *testing.T) {
			testLoopInRefundGatePendingSettle(t, s.state, false)
		})
	}
}

func testLoopInRefundGatePendingSettle(t *testing.T,
	state invpkg.ContractState, settles bool) {

	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	alreadySettled := status.Error(
		codes.Unknown, invpkg.ErrInvoiceAlreadySettled.Error(),
	)

	// lnd released the preimage, but the server's payment is pending.
	invoice, err := e.ctx.lnd.Client.LookupInvoice(
		context.Background(), e.swap.hash,
	)
	require.NoError(t, err)
	invoice.State = state
	invoice.PreimageReleased = true
	invoice.AmountPaid = invoice.Amount
	e.ctx.lnd.SetInvoice(invoice)

	e.invoices.cancelErrs <- alreadySettled
	expiry := e.swap.LoopInContract.CltvExpiry
	e.ctx.blockEpochChan <- expiry
	e.requireNoRefund(t)
	e.ctx.requireNoUpdate(t)
	require.Zero(t, e.ctx.server.pushKeyCalls.Load())

	if settles {
		invoice.State = invpkg.ContractSettled
		e.ctx.lnd.SetInvoice(invoice)
		e.invoices.cancelErrs <- alreadySettled

		e.ctx.blockEpochChan <- expiry + 1
		e.ctx.store.AssertLoopInState(loopdb.StateInvoiceSettled)
		e.ctx.assertState(loopdb.StateInvoiceSettled)
		e.requireNoRefund(t)

		e.requireSuccess(
			t, e.swap.AmountRequested-invoice.Amount.ToSatoshis(),
		)

		return
	}

	// The payment failed, so lnd cancels the invoice and the htlc is
	// refunded at the next block.
	invoice.State = invpkg.ContractCanceled
	invoice.AmountPaid = 0
	e.ctx.lnd.SetInvoice(invoice)

	e.ctx.blockEpochChan <- expiry + 1
	require.Equal(t, e.ctx.server.swapHash, <-e.ctx.lnd.FailInvoiceChannel)

	<-e.ctx.lnd.SignOutputRawChannel
	timeoutTx := <-e.ctx.lnd.TxPublishChannel
	e.ctx.lnd.SpendChannel <- &chainntnfs.SpendDetail{
		SpendingTx:        timeoutTx,
		SpenderInputIndex: 0,
	}
	<-e.ctx.lnd.FailInvoiceChannel
	e.ctx.assertState(loopdb.StateFailTimeout)
	e.ctx.store.AssertLoopInState(loopdb.StateFailTimeout)
	require.NoError(t, <-e.errChan)
	require.Zero(t, e.ctx.server.pushKeyCalls.Load())
}

// TestCollectedAmount asserts that only settled htlcs count as collected, and
// that the paid amount is used for an invoice that lists no htlcs.
func TestCollectedAmount(t *testing.T) {
	htlc := func(amt lnwire.MilliSatoshi,
		state lnrpc.InvoiceHTLCState) lndclient.InvoiceHtlc {

		return lndclient.InvoiceHtlc{Amount: amt, State: state}
	}

	testCases := []struct {
		name     string
		htlcs    []lndclient.InvoiceHtlc
		amtPaid  btcutil.Amount
		expected btcutil.Amount
	}{
		{
			name:     "no htlcs",
			amtPaid:  49_000,
			expected: 49_000,
		},
		{
			name: "settled parts",
			htlcs: []lndclient.InvoiceHtlc{
				htlc(30_000_000, lnrpc.InvoiceHTLCState_SETTLED),
				htlc(19_000_000, lnrpc.InvoiceHTLCState_SETTLED),
			},
			amtPaid:  49_000,
			expected: 49_000,
		},
		{
			name: "pending duplicate",
			htlcs: []lndclient.InvoiceHtlc{
				htlc(49_000_000, lnrpc.InvoiceHTLCState_SETTLED),
				htlc(
					49_000_000,
					lnrpc.InvoiceHTLCState_PENDING_SETTLE,
				),
			},
			amtPaid:  98_000,
			expected: 49_000,
		},
		{
			name: "failed and canceled parts",
			htlcs: []lndclient.InvoiceHtlc{
				htlc(30_000_000, lnrpc.InvoiceHTLCState_SETTLED),
				htlc(19_000_000, lnrpc.InvoiceHTLCState_FAILED),
				htlc(5_000_000, lnrpc.InvoiceHTLCState_CANCELED),
				htlc(5_000_000, lnrpc.InvoiceHTLCState_ACCEPTED),
			},
			amtPaid:  30_000,
			expected: 30_000,
		},
		{
			name: "nothing settled",
			htlcs: []lndclient.InvoiceHtlc{
				htlc(49_000_000, lnrpc.InvoiceHTLCState_FAILED),
			},
			expected: 0,
		},
		{
			name: "msat sum",
			htlcs: []lndclient.InvoiceHtlc{
				htlc(500, lnrpc.InvoiceHTLCState_SETTLED),
				htlc(48_999_500, lnrpc.InvoiceHTLCState_SETTLED),
			},
			amtPaid:  49_000,
			expected: 49_000,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.expected, collectedAmount(
				testCase.htlcs, testCase.amtPaid,
			))
		})
	}
}

// TestLoopInSettledWithPendingDuplicate asserts that the server cost of a swap
// only counts the settled htlcs of its invoice, not a duplicate htlc that is
// still pending after the invoice settled.
func TestLoopInSettledWithPendingDuplicate(t *testing.T) {
	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	amt := e.invoiceAmount(t)

	// lnd's paid amount includes the pending duplicate.
	update := swapInvoiceUpdate(
		invpkg.ContractSettled, true,
		testInvoiceHtlc{amt, lnrpc.InvoiceHTLCState_SETTLED},
		testInvoiceHtlc{amt, lnrpc.InvoiceHTLCState_PENDING_SETTLE},
	)
	require.Equal(t, 2*amt, update.AmtPaid)

	e.ctx.sendInvoiceUpdate(update)
	e.ctx.store.AssertLoopInState(loopdb.StateInvoiceSettled)
	e.ctx.assertState(loopdb.StateInvoiceSettled)

	e.spendHtlcWithPreimage(t)
	e.requireSuccess(t, e.swap.AmountRequested-amt)
}

// TestLoopInRefundGateSettledWithPendingDuplicate asserts that the server cost
// that the refund check takes from the settled invoice only counts its
// settled htlcs.
func TestLoopInRefundGateSettledWithPendingDuplicate(t *testing.T) {
	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	e.invoices.cancelErrs <- status.Error(
		codes.Unknown, invpkg.ErrInvoiceAlreadySettled.Error(),
	)

	invoice, err := e.ctx.lnd.Client.LookupInvoice(
		context.Background(), e.swap.hash,
	)
	require.NoError(t, err)
	invoice.State = invpkg.ContractSettled
	invoice.PreimageReleased = true
	invoice.AmountPaid = 2 * invoice.Amount
	invoice.Htlcs = []lndclient.InvoiceHtlc{
		{
			Amount: invoice.Amount,
			State:  lnrpc.InvoiceHTLCState_SETTLED,
		},
		{
			Amount: invoice.Amount,
			State:  lnrpc.InvoiceHTLCState_PENDING_SETTLE,
		},
	}
	e.ctx.lnd.SetInvoice(invoice)

	e.ctx.blockEpochChan <- e.swap.LoopInContract.CltvExpiry
	e.ctx.store.AssertLoopInState(loopdb.StateInvoiceSettled)
	e.ctx.assertState(loopdb.StateInvoiceSettled)
	e.requireNoRefund(t)

	e.requireSuccess(t, e.swap.AmountRequested-invoice.Amount.ToSatoshis())
}

// TestLoopInReleasedInvoiceCanceled asserts that a swap invoice that lnd
// canceled after it released the preimage doesn't reveal the htlc key, and
// that a server sweep of the htlc only credits what the invoice collected,
// whether the sweep confirms before or after the cancellation.
func TestLoopInReleasedInvoiceCanceled(t *testing.T) {
	testCases := []struct {
		name       string
		spendFirst bool
		partial    bool
	}{
		{
			name: "cancel before spend",
		},
		{
			name:       "spend before cancel",
			spendFirst: true,
		},
		{
			name:    "partially collected",
			partial: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			testLoopInReleasedInvoiceCanceled(
				t, testCase.spendFirst, testCase.partial,
			)
		})
	}
}

func testLoopInReleasedInvoiceCanceled(t *testing.T, spendFirst,
	partial bool) {

	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	amt := e.invoiceAmount(t)

	// The invoice is paid with two parts, and the second one fails after
	// the preimage release. Without a partial collection, both fail.
	part := amt / 2
	firstState := lnrpc.InvoiceHTLCState_FAILED
	collected := btcutil.Amount(0)
	if partial {
		firstState = lnrpc.InvoiceHTLCState_SETTLED
		collected = part
	}

	e.ctx.sendInvoiceUpdate(swapInvoiceUpdate(
		invpkg.ContractPendingSettle, true,
		testInvoiceHtlc{part, lnrpc.InvoiceHTLCState_PENDING_SETTLE},
		testInvoiceHtlc{
			amt - part, lnrpc.InvoiceHTLCState_PENDING_SETTLE,
		},
	))
	e.ctx.requireNoUpdate(t)

	if spendFirst {
		e.spendHtlcWithPreimage(t)
		e.ctx.requireNoUpdate(t)
	}

	e.ctx.sendInvoiceUpdate(swapInvoiceUpdate(
		invpkg.ContractCanceled, true,
		testInvoiceHtlc{part, firstState},
		testInvoiceHtlc{amt - part, lnrpc.InvoiceHTLCState_FAILED},
	))

	if !spendFirst {
		e.ctx.requireNoUpdate(t)
		e.spendHtlcWithPreimage(t)
	}

	e.requireSuccess(t, e.swap.AmountRequested-collected)
	require.Zero(t, e.ctx.server.pushKeyCalls.Load())
}

// TestLoopInReleasedInvoiceCanceledRefund asserts that the htlc is refunded at
// its expiry if the swap invoice was canceled after the release of its
// preimage and the server doesn't sweep the htlc, and that what the invoice
// collected before the cancellation lowers the server cost.
func TestLoopInReleasedInvoiceCanceledRefund(t *testing.T) {
	t.Run("nothing collected", func(t *testing.T) {
		testLoopInReleasedInvoiceCanceledRefund(t, false)
	})
	t.Run("partially collected", func(t *testing.T) {
		testLoopInReleasedInvoiceCanceledRefund(t, true)
	})
}

func testLoopInReleasedInvoiceCanceledRefund(t *testing.T, partial bool) {
	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	amt := e.invoiceAmount(t)

	part := amt / 2
	firstState := lnrpc.InvoiceHTLCState_FAILED
	collected := btcutil.Amount(0)
	if partial {
		firstState = lnrpc.InvoiceHTLCState_SETTLED
		collected = part
	}

	e.ctx.sendInvoiceUpdate(swapInvoiceUpdate(
		invpkg.ContractCanceled, true,
		testInvoiceHtlc{part, firstState},
		testInvoiceHtlc{amt - part, lnrpc.InvoiceHTLCState_FAILED},
	))
	e.ctx.requireNoUpdate(t)

	// The update reported the cancellation, so the refund doesn't cancel
	// the invoice again.
	e.ctx.blockEpochChan <- e.swap.LoopInContract.CltvExpiry
	<-e.ctx.lnd.SignOutputRawChannel
	timeoutTx := <-e.ctx.lnd.TxPublishChannel
	require.Empty(t, e.ctx.lnd.FailInvoiceChannel)

	e.ctx.lnd.SpendChannel <- &chainntnfs.SpendDetail{
		SpendingTx:        timeoutTx,
		SpenderInputIndex: 0,
	}
	<-e.ctx.lnd.FailInvoiceChannel
	state := e.ctx.store.AssertLoopInState(loopdb.StateFailTimeout)
	e.ctx.assertState(loopdb.StateFailTimeout)
	require.Equal(t, -collected, state.Cost.Server)
	require.NoError(t, <-e.errChan)
	require.Zero(t, e.ctx.server.pushKeyCalls.Load())
}

// cancelAfterRelease marks the swap invoice in lnd as canceled after the
// release of its preimage, with part of amt settled and the rest failed.
func (e *expiringLoopIn) cancelAfterRelease(t *testing.T, amt,
	part btcutil.Amount) {

	t.Helper()

	invoice, err := e.ctx.lnd.Client.LookupInvoice(
		context.Background(), e.swap.hash,
	)
	require.NoError(t, err)
	invoice.State = invpkg.ContractCanceled
	invoice.PreimageReleased = true
	invoice.AmountPaid = lnwire.NewMSatFromSatoshis(part)
	invoice.Htlcs = []lndclient.InvoiceHtlc{
		{
			Amount: lnwire.NewMSatFromSatoshis(part),
			State:  lnrpc.InvoiceHTLCState_SETTLED,
		},
		{
			Amount: lnwire.NewMSatFromSatoshis(amt - part),
			State:  lnrpc.InvoiceHTLCState_FAILED,
		},
	}
	e.ctx.lnd.SetInvoice(invoice)
}

// TestLoopInRefundCancelsReleasedInvoice asserts that the refund check finds
// out that lnd had already canceled the swap invoice after the release of its
// preimage, even if the swap ends before the invoice update that reports the
// cancellation arrives, so that the server cost is still recorded.
func TestLoopInRefundCancelsReleasedInvoice(t *testing.T) {
	t.Run("server sweeps", func(t *testing.T) {
		testLoopInRefundCancelsReleasedInvoice(t, true)
	})
	t.Run("htlc refunded", func(t *testing.T) {
		testLoopInRefundCancelsReleasedInvoice(t, false)
	})
}

func testLoopInRefundCancelsReleasedInvoice(t *testing.T, serverSweeps bool) {
	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	amt := e.invoiceAmount(t)
	part := amt / 2

	// lnd canceled the invoice after one part settled and the other one
	// failed, but the client hasn't seen the update yet. Canceling an
	// already canceled invoice succeeds.
	e.cancelAfterRelease(t, amt, part)

	e.ctx.blockEpochChan <- e.swap.LoopInContract.CltvExpiry
	require.Equal(t, e.ctx.server.swapHash, <-e.ctx.lnd.FailInvoiceChannel)
	<-e.ctx.lnd.SignOutputRawChannel
	timeoutTx := <-e.ctx.lnd.TxPublishChannel

	// The spend ends the swap, since the invoice is canceled.
	if serverSweeps {
		e.spendHtlcWithPreimage(t)
		e.requireSuccess(t, e.swap.AmountRequested-part)
		require.Zero(t, e.ctx.server.pushKeyCalls.Load())

		return
	}

	e.ctx.lnd.SpendChannel <- &chainntnfs.SpendDetail{
		SpendingTx:        timeoutTx,
		SpenderInputIndex: 0,
	}
	<-e.ctx.lnd.FailInvoiceChannel
	state := e.ctx.store.AssertLoopInState(loopdb.StateFailTimeout)
	e.ctx.assertState(loopdb.StateFailTimeout)
	require.Equal(t, -part, state.Cost.Server)
	require.NoError(t, <-e.errChan)
	require.Zero(t, e.ctx.server.pushKeyCalls.Load())
}

// TestIsLookupInvoiceNotFoundError asserts that the errors with which lnd
// reports an unknown invoice are recognized, and no others.
func TestIsLookupInvoiceNotFoundError(t *testing.T) {
	notFound := invpkg.ErrInvoiceNotFound.Error()

	require.True(t, isLookupInvoiceNotFoundError(
		status.Error(codes.NotFound, notFound),
	))
	require.True(t, isLookupInvoiceNotFoundError(
		status.Error(codes.Unknown, notFound),
	))
	require.True(t, isLookupInvoiceNotFoundError(invpkg.ErrInvoiceNotFound))

	require.False(t, isLookupInvoiceNotFoundError(nil))
	require.False(t, isLookupInvoiceNotFoundError(
		status.Error(codes.Unavailable, notFound),
	))
	require.False(t, isLookupInvoiceNotFoundError(
		status.Error(codes.Unknown, "lnd is shutting down"),
	))
}

// cancelOutcome is how the swap learns whether lnd released the preimage of
// the canceled swap invoice after a failed lookup.
type cancelOutcome int

const (
	// outcomeLookup is a lookup that succeeds at a later block.
	outcomeLookup cancelOutcome = iota

	// outcomeUpdate is the invoice update that reports the cancellation.
	outcomeUpdate

	// outcomeDeleted is a lookup that finds that lnd deleted the invoice.
	outcomeDeleted
)

// TestLoopInCanceledInvoiceLookupFails asserts that if the lookup of the swap
// invoice fails after the refund check canceled it, the refund still goes
// ahead, but the swap doesn't complete until a later lookup, the invoice
// update or lnd's report that it no longer knows the invoice tells whether
// lnd had released the preimage. Otherwise a server sweep with the preimage
// would end the swap without server cost.
func TestLoopInCanceledInvoiceLookupFails(t *testing.T) {
	testCases := []struct {
		name         string
		serverSweeps bool
		outcome      cancelOutcome
	}{
		{"server sweeps, lookup retried", true, outcomeLookup},
		{"server sweeps, invoice update", true, outcomeUpdate},
		{"server sweeps, invoice deleted", true, outcomeDeleted},
		{"htlc refunded, lookup retried", false, outcomeLookup},
		{"htlc refunded, invoice update", false, outcomeUpdate},
		{"htlc refunded, invoice deleted", false, outcomeDeleted},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			testLoopInCanceledInvoiceLookupFails(
				t, testCase.serverSweeps, testCase.outcome,
			)
		})
	}
}

func testLoopInCanceledInvoiceLookupFails(t *testing.T, serverSweeps bool,
	outcome cancelOutcome) {

	defer test.Guard(t)()

	e := startExpiringLoopIn(t)
	amt := e.invoiceAmount(t)
	part := amt / 2
	expiry := e.swap.LoopInContract.CltvExpiry

	// lnd canceled the invoice after one part settled and the other one
	// failed, but the client hasn't seen the update yet, and lnd fails
	// to look up the invoice.
	e.cancelAfterRelease(t, amt, part)
	e.ctx.lnd.SetLookupInvoiceErr(status.Error(
		codes.Unavailable, "lnd is shutting down",
	))

	// The refund doesn't wait for the lookup.
	e.ctx.blockEpochChan <- expiry
	require.Equal(t, e.ctx.server.swapHash, <-e.ctx.lnd.FailInvoiceChannel)
	<-e.ctx.lnd.SignOutputRawChannel
	timeoutTx := <-e.ctx.lnd.TxPublishChannel

	if serverSweeps {
		e.spendHtlcWithPreimage(t)
	} else {
		e.ctx.lnd.SpendChannel <- &chainntnfs.SpendDetail{
			SpendingTx:        timeoutTx,
			SpenderInputIndex: 0,
		}
		<-e.ctx.lnd.FailInvoiceChannel
	}

	// The swap doesn't complete while the lookup fails, and the spent
	// htlc isn't refunded again.
	e.ctx.requireNoUpdate(t)
	e.ctx.blockEpochChan <- expiry + 1
	select {
	case <-e.ctx.lnd.SignOutputRawChannel:
		t.Fatal("timeout tx signed after the htlc was spent")

	case <-time.After(100 * time.Millisecond):
	}
	e.ctx.requireNoUpdate(t)

	// serverCost is the expected server cost if the server sweeps the
	// htlc, and refundCost if the htlc is refunded.
	serverCost := e.swap.AmountRequested - part
	refundCost := -part
	switch outcome {
	case outcomeLookup:
		e.ctx.lnd.SetLookupInvoiceErr(nil)
		e.ctx.blockEpochChan <- expiry + 2

	case outcomeUpdate:
		e.ctx.sendInvoiceUpdate(swapInvoiceUpdate(
			invpkg.ContractCanceled, true,
			testInvoiceHtlc{part, lnrpc.InvoiceHTLCState_SETTLED},
			testInvoiceHtlc{
				amt - part, lnrpc.InvoiceHTLCState_FAILED,
			},
		))

	case outcomeDeleted:
		// lnd deleted the canceled invoice, so the release can't be
		// known anymore, and the swap completes like for any deleted
		// invoice. This is how lnd's LookupInvoice reports it.
		e.ctx.lnd.SetLookupInvoiceErr(status.Error(
			codes.NotFound, invpkg.ErrInvoiceNotFound.Error(),
		))
		e.ctx.blockEpochChan <- expiry + 2
		serverCost = 0
		refundCost = 0

	default:
		t.Fatalf("unknown outcome %v", outcome)
	}

	require.Zero(t, e.ctx.server.pushKeyCalls.Load())
	if serverSweeps {
		e.requireSuccess(t, serverCost)

		return
	}

	state := e.ctx.store.AssertLoopInState(loopdb.StateFailTimeout)
	e.ctx.assertState(loopdb.StateFailTimeout)
	require.Equal(t, refundCost, state.Cost.Server)
	require.NoError(t, <-e.errChan)
}

// TestLoopInRefundGateCanceledAfterRefusal asserts that the expired htlc is
// refunded at once if lnd refused to cancel the swap invoice because of a
// pending payment, but the payment failed before the invoice was looked up.
func TestLoopInRefundGateCanceledAfterRefusal(t *testing.T) {
	defer test.Guard(t)()

	e := startExpiringLoopIn(t)

	invoice, err := e.ctx.lnd.Client.LookupInvoice(
		context.Background(), e.swap.hash,
	)
	require.NoError(t, err)
	invoice.State = invpkg.ContractCanceled
	invoice.PreimageReleased = true
	e.ctx.lnd.SetInvoice(invoice)

	e.invoices.cancelErrs <- status.Error(
		codes.Unknown, invpkg.ErrInvoiceAlreadySettled.Error(),
	)
	e.ctx.blockEpochChan <- e.swap.LoopInContract.CltvExpiry

	// The refund doesn't wait for the next block.
	<-e.ctx.lnd.SignOutputRawChannel
	timeoutTx := <-e.ctx.lnd.TxPublishChannel
	e.ctx.lnd.SpendChannel <- &chainntnfs.SpendDetail{
		SpendingTx:        timeoutTx,
		SpenderInputIndex: 0,
	}
	require.Equal(t, e.ctx.server.swapHash, <-e.ctx.lnd.FailInvoiceChannel)
	e.ctx.assertState(loopdb.StateFailTimeout)
	e.ctx.store.AssertLoopInState(loopdb.StateFailTimeout)
	require.NoError(t, <-e.errChan)
	require.Zero(t, e.ctx.server.pushKeyCalls.Load())
}
