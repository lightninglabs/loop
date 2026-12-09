package loopin

import (
	"context"
	"testing"
	"time"

	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestMonitorInvoicePendingSettleKeepsDeposits verifies that an expired
// payment deadline neither cancels the swap invoice nor releases the deposits
// once lnd released the preimage, and that the monitor neither stops nor
// restarts until the payment settles. The pending payment is either already
// known when the monitor starts, as after a restart, or lnd reports it by
// refusing to cancel the invoice.
func TestMonitorInvoicePendingSettleKeepsDeposits(t *testing.T) {
	t.Run("known at start", func(t *testing.T) {
		testMonitorInvoicePendingSettleKeepsDeposits(t, true)
	})
	t.Run("cancellation refused", func(t *testing.T) {
		testMonitorInvoicePendingSettleKeepsDeposits(t, false)
	})
}

func testMonitorInvoicePendingSettleKeepsDeposits(t *testing.T,
	knownAtStart bool) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{1, 2, 9}

	state := invoices.ContractOpen
	if knownAtStart {
		state = invoices.ContractPendingSettle
	}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:             swapHash,
		State:            state,
		PreimageReleased: knownAtStart,
	})

	// lnd refuses to cancel an invoice whose preimage it released.
	cancelCalls := make(chan lntypes.Hash, 4)
	invoicesClient := &failingCancelInvoices{
		InvoicesClient: mockLnd.LndServices.Invoices,
		cancelCalls:    cancelCalls,
		err: status.Error(
			codes.Unknown,
			invoices.ErrInvoiceAlreadySettled.Error(),
		),
	}

	// The server accepted the confirmation risk long ago, so the payment
	// deadline expires as soon as the monitor starts.
	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionAccepted,
		invoicesClient,
	)
	f.loopIn.ConfirmationRiskDecisionTime = time.Now().Add(-2 * time.Hour)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	var invoiceSub *test.SingleInvoiceSubscription
	select {
	case invoiceSub = <-mockLnd.SingleInvoiceSubcribeChannel:
	case <-ctx.Done():
		t.Fatalf("invoice subscription not registered: %v", ctx.Err())
	}

	select {
	case <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc conf registration not received: %v", ctx.Err())
	}

	invoiceSub.Update <- lndclient.InvoiceUpdate{
		Hash:             swapHash,
		State:            state,
		PreimageReleased: knownAtStart,
	}

	if !knownAtStart {
		select {
		case hash := <-cancelCalls:
			require.Equal(t, swapHash, hash)

		case <-ctx.Done():
			t.Fatalf("cancellation attempt not received: %v",
				ctx.Err())
		}

		invoiceSub.Update <- lndclient.InvoiceUpdate{
			Hash:             swapHash,
			State:            invoices.ContractPendingSettle,
			PreimageReleased: true,
		}
	}

	// The monitor must neither give up the deposits nor restart, which
	// would repeat the cancellation after the retry delay.
	select {
	case event := <-resultChan:
		t.Fatalf("pending payment ended monitor with %v", event)

	case transition := <-depositMgr.transitionChan:
		t.Fatalf("pending payment moved deposits: %v", transition)

	case hash := <-cancelCalls:
		t.Fatalf("invoice cancellation repeated: %v", hash)

	case <-time.After(monitorRetryDelay + 200*time.Millisecond):
	}

	invoiceSub.Update <- lndclient.InvoiceUpdate{
		Hash:             swapHash,
		State:            invoices.ContractSettled,
		PreimageReleased: true,
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnPaymentReceived, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Empty(t, depositMgr.transitions)
	require.Empty(t, depositMgr.releasedFor)
}

// TestIsInvoiceAlreadySettledError verifies the local and gRPC forms of lnd's
// error for an invoice that can no longer be canceled.
func TestIsInvoiceAlreadySettledError(t *testing.T) {
	require.False(t, isInvoiceAlreadySettledError(nil))
	require.True(t, isInvoiceAlreadySettledError(
		invoices.ErrInvoiceAlreadySettled,
	))
	require.True(t, isInvoiceAlreadySettledError(status.Error(
		codes.Unknown, invoices.ErrInvoiceAlreadySettled.Error(),
	)))
	require.False(t, isInvoiceAlreadySettledError(status.Error(
		codes.Unavailable, invoices.ErrInvoiceAlreadySettled.Error(),
	)))
	require.False(t, isInvoiceAlreadySettledError(
		invoices.ErrInvoiceNotFound,
	))
}
