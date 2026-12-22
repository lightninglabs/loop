package loopin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/staticaddr/version"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightninglabs/loop/test"
	"github.com/lightninglabs/loop/utils"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const testTimeout = 5 * time.Second

// testSwapInvoice stands in for the swap invoice of a loop-in that added one.
const testSwapInvoice = "lnbcrt1swapinvoice"

// TestHandleInvoiceUpdate verifies that invoice state updates map to the
// monitor events expected by the static address loop-in FSM.
func TestHandleInvoiceUpdate(t *testing.T) {
	t.Parallel()

	swapHash := lntypes.Hash{1, 2, 3}
	tests := []struct {
		name      string
		state     invoices.ContractState
		released  bool
		event     fsm.EventType
		done      bool
		errString string
	}{
		{
			name:  "open",
			state: invoices.ContractOpen,
			event: fsm.NoOp,
		},
		{
			name:  "accepted",
			state: invoices.ContractAccepted,
			event: fsm.NoOp,
		},
		{
			name:  "pending settle",
			state: invoices.ContractPendingSettle,
			event: fsm.NoOp,
		},
		{
			name:  "settled",
			state: invoices.ContractSettled,
			event: OnPaymentReceived,
			done:  true,
		},
		{
			name:  "canceled",
			state: invoices.ContractCanceled,
			event: fsm.NoOp,
		},
		{
			name:     "canceled after preimage release",
			state:    invoices.ContractCanceled,
			released: true,
			event:    fsm.NoOp,
		},
		{
			name:  "unexpected",
			state: invoices.ContractState(99),
			event: fsm.NoOp,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f := &FSM{
				StateMachine: &fsm.StateMachine{},
				loopIn: &StaticAddressLoopIn{
					SwapHash: swapHash,
				},
			}

			event, done := f.handleInvoiceUpdate(
				lndclient.InvoiceUpdate{
					Invoice: lndclient.Invoice{
						State:            test.state,
						PreimageReleased: test.released,
					},
				},
			)
			require.Equal(t, test.event, event)
			require.Equal(t, test.done, done)

			if test.errString == "" {
				require.Nil(t, f.LastActionError)
			} else {
				require.ErrorContains(
					t, f.LastActionError, test.errString,
				)
				require.ErrorContains(
					t, f.LastActionError, fmt.Sprint(swapHash),
				)
			}
		})
	}
}

// TestMonitorInvoiceSettledWinsOverRecoveredRiskRejection verifies that an
// authoritative settled state takes precedence over a persisted server risk
// rejection during recovery.
func TestMonitorInvoiceSettledWinsOverRecoveredRiskRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{1, 2, 5}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractSettled,
	})

	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionRejected,
		mockLnd.LndServices.Invoices,
	)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case event := <-resultChan:
		require.Equal(t, OnPaymentReceived, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Empty(t, depositMgr.transitions)
	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("settled invoice was canceled: %v", hash)

	default:
	}
}

// TestMonitorInvoiceCancelErrorKeepsMonitoring verifies that cancellation
// failures neither unlock deposits nor stop invoice monitoring. Recovery
// rechecks the authoritative invoice state, and a later settlement wins.
func TestMonitorInvoiceCancelErrorKeepsMonitoring(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{1, 2, 6}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	cancelCalls := make(chan lntypes.Hash, 2)
	releaseCancel := make(chan struct{})
	invoicesClient := &failingCancelInvoices{
		InvoicesClient: mockLnd.LndServices.Invoices,
		cancelCalls:    cancelCalls,
		release:        releaseCancel,
		err:            errors.New("invoice backend unavailable"),
	}
	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionRejected,
		invoicesClient,
	)
	f.ActionEntryFunc = nil

	resultChan := make(chan error, 1)
	go func() {
		resultChan <- f.SendEvent(ctx, OnRecover, nil)
	}()
	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case hash := <-cancelCalls:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("cancellation attempt not received: %v", ctx.Err())
	}

	select {
	case transition := <-depositMgr.transitionChan:
		t.Fatalf("deposits unlocked after cancellation error: %v",
			transition)

	default:
	}

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractSettled,
	})
	close(releaseCancel)

	select {
	case err := <-resultChan:
		require.NoError(t, err)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Equal(t, []fsm.StateType{deposit.LoopedIn}, depositMgr.states)
}

// TestMonitorInvoiceUnknownStateKeepsMonitoring verifies that a failed lookup
// and an unknown subscription state do not release deposits. A subsequent
// authoritative settlement still completes the swap.
func TestMonitorInvoiceUnknownStateKeepsMonitoring(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{1, 2, 7}
	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionNone,
		mockLnd.LndServices.Invoices,
	)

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
		Invoice: lndclient.Invoice{
			Hash:  swapHash,
			State: invoices.ContractState(99),
		},
	}

	select {
	case event := <-resultChan:
		t.Fatalf("unknown invoice state ended monitor with %v", event)

	case transition := <-depositMgr.transitionChan:
		t.Fatalf("unknown invoice state unlocked deposits: %v", transition)

	case <-time.After(100 * time.Millisecond):
	}

	invoiceSub.Update <- lndclient.InvoiceUpdate{
		Invoice: lndclient.Invoice{
			Hash:  swapHash,
			State: invoices.ContractSettled,
		},
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnPaymentReceived, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Empty(t, depositMgr.transitions)
}

// TestMonitorInvoiceSetupFailureRecoversSettledInvoice verifies that a
// transient subscription failure cannot route an already-settled swap through
// deposit cleanup before the authoritative invoice lookup runs.
func TestMonitorInvoiceSetupFailureRecoversSettledInvoice(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{1, 2, 8}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractSettled,
	})
	invoicesClient := &flakySubscribeInvoices{
		InvoicesClient: mockLnd.LndServices.Invoices,
		err:            errors.New("invoice backend unavailable"),
	}
	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionRejected,
		invoicesClient,
	)
	f.ActionEntryFunc = nil

	resultChan := make(chan error, 1)
	go func() {
		resultChan <- f.SendEvent(ctx, OnRecover, nil)
	}()

	select {
	case err := <-resultChan:
		require.NoError(t, err)

	case <-ctx.Done():
		t.Fatalf("monitor did not recover: %v", ctx.Err())
	}

	require.Equal(t, 1, invoicesClient.subscribeCalls)
	require.Equal(t, []fsm.StateType{deposit.LoopedIn}, depositMgr.states)
	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("settled invoice was canceled: %v", hash)

	default:
	}
}

// TestMonitorInvoiceStreamErrorRecoversSettlement verifies that a dead invoice
// stream checks the latest invoice state before entering recovery.
func TestMonitorInvoiceStreamErrorRecoversSettlement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{1, 2, 9}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})
	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionNone,
		mockLnd.LndServices.Invoices,
	)
	lookupStarted := make(chan struct{})
	releaseLookup := make(chan struct{})
	f.cfg.LndClient = &firstLookupBarrier{
		LightningClient: mockLnd.Client,
		lookupStarted:   lookupStarted,
		release:         releaseLookup,
	}
	f.ActionEntryFunc = nil

	resultChan := make(chan error, 1)
	go func() {
		resultChan <- f.SendEvent(ctx, OnRecover, nil)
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
	select {
	case <-lookupStarted:
	case <-ctx.Done():
		t.Fatalf("initial invoice lookup not received: %v", ctx.Err())
	}

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractSettled,
	})
	close(releaseLookup)
	select {
	case invoiceSub.Err <- errors.New("invoice stream failed"):
	case <-ctx.Done():
		t.Fatalf("invoice stream error was not consumed: %v", ctx.Err())
	}

	select {
	case err := <-resultChan:
		require.NoError(t, err)

	case <-ctx.Done():
		t.Fatalf("monitor did not recover: %v", ctx.Err())
	}

	require.Equal(t, []fsm.StateType{deposit.LoopedIn}, depositMgr.states)
}

// TestMonitorInvoiceAndHtlcTxReRegistersOnConfErr ensures that an error from
// the HTLC confirmation subscription triggers a re-registration. Without the
// regression fix, only the initial registration would be performed and the
// test would time out waiting for the second one.
func TestMonitorInvoiceAndHtlcTxReRegistersOnConfErr(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{1, 2, 3}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now().Add(-time.Hour),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	// Seed the mock invoice store so LookupInvoice succeeds.
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: &noopDepositManager{},
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	// Capture the invoice subscription the action registers so we can feed
	// an update later and let the action exit.
	var invSub *test.SingleInvoiceSubscription
	select {
	case invSub = <-mockLnd.SingleInvoiceSubcribeChannel:
	case <-ctx.Done():
		t.Fatalf("invoice subscription not registered: %v", ctx.Err())
	}

	// The first confirmation registration should happen immediately.
	var firstReg *test.ConfRegistration
	select {
	case firstReg = <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc conf registration not received: %v", ctx.Err())
	}

	// Force the confirmation stream to error so the FSM re-registers.
	firstReg.ErrChan <- errors.New("test htlc conf error")

	// FSM registers again, otherwise it would time out.
	var secondReg *test.ConfRegistration
	select {
	case secondReg = <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc conf was not re-registered: %v", ctx.Err())
	}

	require.NotEqual(t, firstReg, secondReg)

	// Settle the invoice to let the action exit.
	invSub.Update <- lndclient.InvoiceUpdate{
		Invoice: lndclient.Invoice{
			Hash:  swapHash,
			State: invoices.ContractSettled,
		},
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnPaymentReceived, event)
	case <-ctx.Done():
		t.Fatalf("fsm did not return: %v", ctx.Err())
	}
}

// TestMonitorInvoiceAndHtlcTxNoOpOnShutdown ensures that a shutdown while the
// client is monitoring an HTLC-signed loop-in keeps the swap resumable instead
// of entering the generic unlock path.
func TestMonitorInvoiceAndHtlcTxNoOpOnShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	runCtx, stop := context.WithCancel(ctx)

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{4, 5, 6}
	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.Invoices[swapHash] = &lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	}

	depositMgr := &recordingDepositManager{}
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: depositMgr,
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(runCtx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(runCtx, nil)
	}()

	select {
	case <-mockLnd.SingleInvoiceSubcribeChannel:
	case <-ctx.Done():
		t.Fatalf("invoice subscription not registered: %v", ctx.Err())
	}

	select {
	case <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc conf registration not received: %v", ctx.Err())
	}

	stop()

	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Nil(t, f.LastActionError)
	require.Empty(t, depositMgr.transitions)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled on shutdown: %v", hash)

	default:
	}
}

// TestSweepHtlcTimeoutActionNoOpOnShutdown ensures that a shutdown during
// timeout sweep publication keeps the FSM in the same state so it can resume
// after restart.
func TestSweepHtlcTimeoutActionNoOpOnShutdown(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	mockLnd := test.NewMockLnd()
	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			LndClient: mockLnd.Client,
			WalletKit: mockLnd.WalletKit,
		},
		loopIn: &StaticAddressLoopIn{},
	}

	event := f.SweepHtlcTimeoutAction(ctx, nil)
	require.Equal(t, fsm.NoOp, event)
	require.Nil(t, f.LastActionError)
}

// TestMonitorHtlcTimeoutSweepActionNoOpOnShutdown ensures that a shutdown
// while waiting for the timeout sweep confirmation keeps the FSM resumable.
func TestMonitorHtlcTimeoutSweepActionNoOpOnShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	sweepAddr, err := mockLnd.WalletKit.NextAddr(ctx, "", 0, false)
	require.NoError(t, err)

	sweepTxHash := chainhash.Hash{1}

	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			ChainNotifier: mockLnd.ChainNotifier,
		},
		loopIn: &StaticAddressLoopIn{
			HtlcTimeoutSweepAddress: sweepAddr,
			HtlcTimeoutSweepTxHash:  &sweepTxHash,
			InitiationHeight:        uint32(mockLnd.Height),
		},
	}

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorHtlcTimeoutSweepAction(ctx, nil)
	}()

	select {
	case <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("timeout sweep conf registration not received: %v",
			ctx.Err())
	}

	cancel()

	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)
		require.Nil(t, f.LastActionError)

	case <-time.After(testTimeout):
		t.Fatal("timeout sweep monitor did not return")
	}
}

// TestMonitorInvoiceAndHtlcTxShutdownDoesNotUnlock verifies that daemon
// shutdown exits the monitor action without treating the swap as failed.
func TestMonitorInvoiceAndHtlcTxShutdownDoesNotUnlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	runCtx, stop := context.WithCancel(ctx)

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{1, 2, 4}
	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now().Add(-time.Hour),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		Deposits: []*deposit.Deposit{{
			Value: 200_000,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	depositMgr.transitionChan = make(chan depositTransition, 1)
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: depositMgr,
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(runCtx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(runCtx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	stop()

	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.NoError(t, f.LastActionError)

	select {
	case transition := <-depositMgr.transitionChan:
		t.Fatalf("deposit transition on shutdown: %v", transition)

	default:
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled on shutdown: %v", hash)

	default:
	}
}

// TestInitHtlcActionPreservesRouteHints asserts that static-address loop-in
// propagates explicit route hints into the encoded swap invoice sent to the
// server.
func TestInitHtlcActionPreservesRouteHints(t *testing.T) {
	t.Parallel()

	mockLnd := test.NewMockLnd()
	_, clientPubkey := test.CreateKey(20)
	_, serverKey := test.CreateKey(21)

	server := &mockStaticAddressServer{
		response: testStaticAddressLoopInResponse(
			serverKey.SerializeCompressed(), 2,
		),
	}

	dep := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{1},
			Index: 0,
		},
		Value: 500_000,
		AddressParams: &script.Parameters{
			ClientPubkey: clientPubkey,
			PkScript:     []byte{0x51, 0x20, 0x01},
			Expiry:       2_000,
		},
	}

	secondDeposit := &deposit.Deposit{
		Hash:          chainhash.Hash{2},
		Value:         500_000,
		AddressParams: dep.AddressParams,
	}

	addTestFundingTransactions(mockLnd, dep, secondDeposit)
	loopIn := &StaticAddressLoopIn{
		Deposits: []*deposit.Deposit{dep, secondDeposit},
		DepositOutpoints: []string{
			dep.OutPoint.String(), secondDeposit.OutPoint.String(),
		},
		SelectedAmount:        dep.Value + secondDeposit.Value,
		QuotedSwapFee:         1_000,
		RouteHints:            testStaticAddressRouteHints(),
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		PaymentTimeoutSeconds: 3_600,
	}

	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			Server:                               server,
			DepositManager:                       &noopDepositManager{},
			LndClient:                            mockLnd.Client,
			WalletKit:                            mockLnd.WalletKit,
			ChainParams:                          mockLnd.ChainParams,
			Store:                                &mockStore{},
			ValidateLoopInContract:               testValidateLoopInContract,
			MaxStaticAddrHtlcFeePercentage:       1,
			MaxStaticAddrHtlcBackupFeePercentage: 1,
		},
		loopIn: loopIn,
	}

	event := f.InitHtlcAction(t.Context(), nil)
	require.Equal(t, OnHtlcInitiated, event)
	require.Nil(t, f.LastActionError)
	require.Len(t, f.htlcServerNonces, 2)
	require.Len(t, f.htlcServerNoncesHighFee, 2)
	require.Len(t, f.htlcServerNoncesExtremelyHighFee, 2)
	require.Len(t, loopIn.FundingTxs, 2)
	require.NotNil(t, server.request)
	require.EqualValues(
		t, swap.StaticSingleAddressKeyFamily, loopIn.HtlcKeyLocator.Family,
	)
	_, routeHints, _, _, err := swap.DecodeInvoice(
		mockLnd.ChainParams, server.request.SwapInvoice,
	)
	require.NoError(t, err)

	test.RequireRouteHintsEqual(t, loopIn.RouteHints, routeHints)
}

// TestInitHtlcActionSendsDepositAddressDescriptors verifies each selected
// outpoint is associated with the static address descriptor that created it.
func TestInitHtlcActionSendsDepositAddressDescriptors(t *testing.T) {
	t.Parallel()

	mockLnd := test.NewMockLnd()
	_, clientKeyA := test.CreateKey(24)
	_, clientKeyB := test.CreateKey(25)
	_, serverKey := test.CreateKey(26)

	server := &mockStaticAddressServer{
		response: testStaticAddressLoopInResponse(
			serverKey.SerializeCompressed(), 2,
		),
	}

	depositA := &deposit.Deposit{
		Hash:  chainhash.Hash{1},
		Index: 0,
		Value: 300_000,
		AddressParams: &script.Parameters{
			ClientPubkey: clientKeyA,
			PkScript:     []byte{0x51, 0x20, 0x01},
			Expiry:       2_000,
		},
	}
	depositB := &deposit.Deposit{
		Hash:  chainhash.Hash{2},
		Index: 1,
		Value: 400_000,
		AddressParams: &script.Parameters{
			ClientPubkey: clientKeyB,
			PkScript:     []byte{0x51, 0x20, 0x02},
			Expiry:       2_000,
		},
	}

	// Keep the request deliberately non-sorted to prove descriptor lookup
	// depends on outpoint keys rather than slice order.
	deposits := []*deposit.Deposit{depositB, depositA}
	addTestFundingTransactions(mockLnd, deposits...)
	loopIn := &StaticAddressLoopIn{
		Deposits: deposits,
		DepositOutpoints: []string{
			depositB.String(), depositA.String(),
		},
		SelectedAmount:        depositA.Value + depositB.Value,
		QuotedSwapFee:         1_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		PaymentTimeoutSeconds: 3_600,
	}

	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			Server:                               server,
			DepositManager:                       &noopDepositManager{},
			LndClient:                            mockLnd.Client,
			WalletKit:                            mockLnd.WalletKit,
			ChainParams:                          mockLnd.ChainParams,
			Store:                                &mockStore{},
			ValidateLoopInContract:               testValidateLoopInContract,
			MaxStaticAddrHtlcFeePercentage:       1,
			MaxStaticAddrHtlcBackupFeePercentage: 1,
		},
		loopIn: loopIn,
	}

	event := f.InitHtlcAction(t.Context(), nil)
	require.Equal(t, OnHtlcInitiated, event)
	require.NoError(t, f.LastActionError)
	require.Equal(t, loopIn.DepositOutpoints, server.request.DepositOutpoints)
	require.Len(t, server.request.DepositToClientPubkeys, len(deposits))

	for _, d := range deposits {
		descriptor := server.request.DepositToClientPubkeys[d.String()]
		require.NotNil(t, descriptor)
		require.Equal(
			t, d.AddressParams.ClientPubkey.SerializeCompressed(),
			descriptor.GetPubkey(),
		)
		require.Equal(
			t, d.AddressParams.PkScript, descriptor.GetPkScript(),
		)
	}
}

func TestSignHtlcTxActionChecksDepositAvailability(t *testing.T) {
	dep := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{0x77},
			Index: 2,
		},
		Value: 200_000,
	}
	checker := &recordingTxOutChecker{}
	addressMgr := &mockAddressManager{
		getParamsErr: errors.New("legacy address parameters unavailable"),
	}

	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			AddressManager: addressMgr,
			TxOutChecker:   checker,
		},
		loopIn: &StaticAddressLoopIn{
			Deposits: []*deposit.Deposit{dep},
		},
	}

	event := f.SignHtlcTxAction(t.Context(), nil)
	require.Equal(t, fsm.OnError, event)
	require.ErrorContains(
		t, f.LastActionError, "deposit "+
			dep.OutPoint.String()+" is no longer available",
	)
	require.Equal(t, [][]wire.OutPoint{{dep.OutPoint}}, checker.outpoints)
	require.Zero(t, addressMgr.getParamsCalls.Load())
}

func TestCheckDepositsAvailableRejectsDivergentDepositOutpoints(
	t *testing.T) {

	currentOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{0x89},
		Index: 1,
	}
	snapshotOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{0x88},
		Index: 0,
	}
	checker := &recordingTxOutChecker{}

	f := &FSM{
		cfg: &Config{
			TxOutChecker: checker,
		},
		loopIn: &StaticAddressLoopIn{
			Deposits: []*deposit.Deposit{{
				OutPoint: currentOutpoint,
				Value:    200_000,
			}},
			DepositOutpoints: []string{snapshotOutpoint.String()},
		},
	}

	err := f.checkDepositsAvailable(t.Context())
	require.ErrorContains(t, err, "deposit outpoint snapshot mismatch")
	require.Empty(t, checker.outpoints)
}

// TestInitHtlcActionIgnoresSendUpdateErrorAfterPersistence protects the
// persistence-first invariant: once the loop-in is stored, a later status
// update failure must not roll back the action or state transition.
func TestInitHtlcActionIgnoresSendUpdateErrorAfterPersistence(t *testing.T) {
	mockLnd := test.NewMockLnd()
	_, clientKey := test.CreateKey(23)
	_, serverKey := test.CreateKey(22)

	server := &mockStaticAddressServer{
		response: testStaticAddressLoopInResponse(
			serverKey.SerializeCompressed(), 1,
		),
	}

	dep := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{2},
			Index: 0,
		},
		Value: 500_000,
		AddressParams: &script.Parameters{
			ClientPubkey: clientKey,
			PkScript:     []byte{0x51, 0x20, 0x02},
			Expiry:       2_000,
		},
	}

	addTestFundingTransactions(mockLnd, dep)
	loopIn := &StaticAddressLoopIn{
		Deposits:              []*deposit.Deposit{dep},
		DepositOutpoints:      []string{dep.OutPoint.String()},
		SelectedAmount:        dep.Value,
		QuotedSwapFee:         1_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		PaymentTimeoutSeconds: 3_600,
	}

	sendUpdateErr := errors.New("status channel blocked")
	sendUpdateCalled := false
	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			Server:                               server,
			DepositManager:                       &noopDepositManager{},
			LndClient:                            mockLnd.Client,
			InvoicesClient:                       mockLnd.LndServices.Invoices,
			WalletKit:                            mockLnd.WalletKit,
			ChainParams:                          mockLnd.ChainParams,
			Store:                                &mockStore{},
			ValidateLoopInContract:               testValidateLoopInContract,
			MaxStaticAddrHtlcFeePercentage:       1,
			MaxStaticAddrHtlcBackupFeePercentage: 1,
			SendUpdate: func(context.Context,
				*StaticAddressLoopIn) error {

				sendUpdateCalled = true

				return sendUpdateErr
			},
		},
		loopIn: loopIn,
	}

	event := f.InitHtlcAction(t.Context(), nil)
	require.Equal(t, OnHtlcInitiated, event)
	require.Nil(t, f.LastActionError)
	require.True(t, sendUpdateCalled)
}

// TestInitHtlcActionSendsMultiAddressChangeOutput asserts that fractional
// loop-ins preserve each input's owning address and send an operation-specific
// static change output to the server.
func TestInitHtlcActionSendsMultiAddressChangeOutput(t *testing.T) {
	t.Parallel()

	mockLnd := test.NewMockLnd()
	_, depositClientPubkey := test.CreateKey(31)
	_, secondDepositClientPubkey := test.CreateKey(34)
	_, changeClientPubkey := test.CreateKey(32)
	_, serverKey := test.CreateKey(33)

	server := &mockStaticAddressServer{
		response: testStaticAddressLoopInResponse(
			serverKey.SerializeCompressed(), 2,
		),
	}

	dep := &deposit.Deposit{
		Hash:  chainhash.Hash{3},
		Index: 0,
		Value: 500_000,
		AddressParams: &address.AddressParameters{
			ClientPubkey: depositClientPubkey,
			PkScript:     []byte{0x51, 0x20, 0x02},
			Expiry:       2_000,
		},
	}
	secondDep := &deposit.Deposit{
		Hash:  chainhash.Hash{4},
		Index: 1,
		Value: 200_000,
		AddressParams: &address.AddressParameters{
			ClientPubkey: secondDepositClientPubkey,
			PkScript:     []byte{0x51, 0x20, 0x03},
			Expiry:       2_000,
		},
	}
	changeParams := &address.AddressParameters{
		ID:           1,
		ClientPubkey: changeClientPubkey,
		PkScript:     []byte{0x51, 0x20, 0x01},
		Expiry:       2_000,
	}

	addTestFundingTransactions(mockLnd, dep, secondDep)
	loopIn := &StaticAddressLoopIn{
		Deposits:              []*deposit.Deposit{dep, secondDep},
		DepositOutpoints:      []string{dep.String(), secondDep.String()},
		SelectedAmount:        500_000,
		QuotedSwapFee:         1_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		PaymentTimeoutSeconds: 3_600,
	}

	addressManager := &mockAddressManager{params: changeParams}
	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			Server:                               server,
			AddressManager:                       addressManager,
			DepositManager:                       &noopDepositManager{},
			LndClient:                            mockLnd.Client,
			WalletKit:                            mockLnd.WalletKit,
			ChainParams:                          mockLnd.ChainParams,
			Store:                                &mockStore{},
			ValidateLoopInContract:               testValidateLoopInContract,
			MaxStaticAddrHtlcFeePercentage:       1,
			MaxStaticAddrHtlcBackupFeePercentage: 1,
		},
		loopIn: loopIn,
	}

	event := f.InitHtlcAction(t.Context(), nil)
	require.Equal(t, OnHtlcInitiated, event)
	require.Nil(t, f.LastActionError)
	require.NotNil(t, server.request.ChangeOutput)
	require.EqualValues(t, 200_000, server.request.ChangeOutput.Amount)
	require.Equal(
		t, depositClientPubkey.SerializeCompressed(),
		server.request.DepositToClientPubkeys[dep.String()].GetPubkey(),
	)
	require.Equal(
		t, dep.AddressParams.PkScript,
		server.request.DepositToClientPubkeys[dep.String()].GetPkScript(),
	)
	require.Equal(
		t, secondDepositClientPubkey.SerializeCompressed(),
		server.request.DepositToClientPubkeys[secondDep.String()].GetPubkey(),
	)
	require.Equal(
		t, secondDep.AddressParams.PkScript,
		server.request.DepositToClientPubkeys[secondDep.String()].GetPkScript(),
	)
	require.Equal(
		t, changeClientPubkey.SerializeCompressed(),
		server.request.ChangeOutput.StaticAddress.GetPubkey(),
	)
	require.Equal(
		t, changeParams.PkScript,
		server.request.ChangeOutput.StaticAddress.GetPkScript(),
	)
	require.Same(t, changeParams, loopIn.ChangeAddressParams)

	// The change label is derived from the spent deposits' addresses.
	require.Equal(
		t, [][]byte{dep.AddressParams.PkScript,
			secondDep.AddressParams.PkScript},
		addressManager.spentPkScripts,
	)
}

// mockStaticAddressServer captures static-address loop-in requests in tests.
type mockStaticAddressServer struct {
	swapserverrpc.StaticAddressServerClient

	request  *swapserverrpc.ServerStaticAddressLoopInRequest
	response *swapserverrpc.ServerStaticAddressLoopInResponse
}

// ServerStaticAddressLoopIn records the request and returns the prepared
// response.
func (m *mockStaticAddressServer) ServerStaticAddressLoopIn(
	_ context.Context, in *swapserverrpc.ServerStaticAddressLoopInRequest,
	_ ...grpc.CallOption) (*swapserverrpc.ServerStaticAddressLoopInResponse,
	error) {

	m.request = in

	return m.response, nil
}

// testStaticAddressLoopInResponse returns a minimal successful server response
// for InitHtlcAction tests.
func testStaticAddressLoopInResponse(serverPubKey []byte,
	numDeposits int) *swapserverrpc.ServerStaticAddressLoopInResponse {

	signingInfo := func() *swapserverrpc.ServerHtlcSigningInfo {
		nonces := make([][]byte, numDeposits)
		for i := range nonces {
			nonces[i] = make([]byte, musig2.PubNonceSize)
		}

		return &swapserverrpc.ServerHtlcSigningInfo{
			FeeRate: 1,
			Nonces:  nonces,
		}
	}

	return &swapserverrpc.ServerStaticAddressLoopInResponse{
		HtlcServerPubKey:   serverPubKey,
		HtlcExpiry:         1_000,
		StandardHtlcInfo:   signingInfo(),
		HighFeeHtlcInfo:    signingInfo(),
		ExtremeFeeHtlcInfo: signingInfo(),
	}
}

// testStaticAddressRouteHints returns deterministic route hints for static
// loop-in invoice regression tests.
func testStaticAddressRouteHints() [][]zpay32.HopHint {
	_, pubKey1 := test.CreateKey(31)
	_, pubKey2 := test.CreateKey(32)
	_, pubKey3 := test.CreateKey(33)

	return [][]zpay32.HopHint{
		{
			{
				NodeID:                    pubKey1,
				ChannelID:                 11,
				FeeBaseMSat:               101,
				FeeProportionalMillionths: 201,
				CLTVExpiryDelta:           31,
			},
			{
				NodeID:                    pubKey2,
				ChannelID:                 12,
				FeeBaseMSat:               102,
				FeeProportionalMillionths: 202,
				CLTVExpiryDelta:           32,
			},
		},
		{
			{
				NodeID:                    pubKey3,
				ChannelID:                 13,
				FeeBaseMSat:               103,
				FeeProportionalMillionths: 203,
				CLTVExpiryDelta:           33,
			},
		},
	}
}

// testValidateLoopInContract accepts all server contract parameters in tests.
func testValidateLoopInContract(_ int32, _ int32) error {
	return nil
}

// TestMonitorInvoiceAndHtlcTxLocksConfirmedHtlcAtDeadline verifies that the
// payment timeout starts on risk acceptance and keeps confirmed HTLC deposits
// locked for timeout sweeping.
func TestMonitorInvoiceAndHtlcTxLocksConfirmedHtlcAtDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{4, 5, 6}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{7},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now().Add(-time.Hour),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 1,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	notificationMgr := &mockNotificationManager{
		riskAccepted: make(
			chan *swapserverrpc.
				ServerStaticLoopInRiskAcceptedNotification, 1,
		),
	}
	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	depositMgr.transitionChan = make(chan depositTransition, 1)

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:       mockLnd.ChainNotifier,
		DepositManager:      depositMgr,
		InvoicesClient:      mockLnd.LndServices.Invoices,
		LndClient:           mockLnd.Client,
		ChainParams:         mockLnd.ChainParams,
		NotificationManager: notificationMgr,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)
	htlcConf := htlcConfirmation(t, f)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	select {
	case <-mockLnd.SingleInvoiceSubcribeChannel:
	case <-ctx.Done():
		t.Fatalf("invoice subscription not registered: %v", ctx.Err())
	}

	var confRegistration *test.ConfRegistration
	select {
	case confRegistration = <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc conf registration not received: %v", ctx.Err())
	}
	confRegistration.ConfChan <- htlcConf

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled before risk acceptance: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	notificationMgr.riskAccepted <- &swapserverrpc.ServerStaticLoopInRiskAcceptedNotification{
		SwapHash: swapHash[:],
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled immediately after risk acceptance: %v",
			hash)

	case <-time.After(200 * time.Millisecond):
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	select {
	case transition := <-depositMgr.transitionChan:
		require.Equal(t, []*deposit.Deposit{
			loopIn.Deposits[0],
		}, transition.deposits)
		require.Equal(t, deposit.OnSweepingHtlcTimeout, transition.event)
		require.Equal(t, deposit.SweepHtlcTimeout, transition.state)

	case <-ctx.Done():
		t.Fatalf("deposits were not locked for timeout sweeping: %v",
			ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxIgnoresWrongHashRiskNotifications verifies that
// risk notifications for another swap do not start the payment deadline or
// persist a decision through the monitor action.
func TestMonitorInvoiceAndHtlcTxIgnoresWrongHashRiskNotifications(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{4, 5, 8}
	otherHash := lntypes.Hash{8, 5, 4}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{9},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	notificationMgr := &mockNotificationManager{
		riskAccepted: make(
			chan *swapserverrpc.
				ServerStaticLoopInRiskAcceptedNotification, 2,
		),
		riskRejected: make(
			chan *swapserverrpc.
				ServerStaticLoopInRiskRejectedNotification, 1,
		),
	}
	store := &recordingRiskStore{
		mockStore: &mockStore{
			loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
				swapHash: {},
			},
		},
		decisions: make(chan ConfirmationRiskDecision, 1),
	}

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:       mockLnd.ChainNotifier,
		DepositManager:      &noopDepositManager{},
		InvoicesClient:      mockLnd.LndServices.Invoices,
		LndClient:           mockLnd.Client,
		ChainParams:         mockLnd.ChainParams,
		NotificationManager: notificationMgr,
		Store:               store,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	notificationMgr.riskAccepted <- &swapserverrpc.
		ServerStaticLoopInRiskAcceptedNotification{
		SwapHash: otherHash[:],
	}
	notificationMgr.riskRejected <- &swapserverrpc.
		ServerStaticLoopInRiskRejectedNotification{
		SwapHash: otherHash[:],
	}

	select {
	case decision := <-store.decisions:
		t.Fatalf("persisted wrong-hash risk decision: %v", decision)

	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("canceled invoice for wrong-hash risk decision: %v", hash)

	case event := <-resultChan:
		t.Fatalf("monitor action exited after wrong-hash risk decision: %v",
			event)

	case <-time.After(200 * time.Millisecond):
	}

	notificationMgr.riskAccepted <- &swapserverrpc.
		ServerStaticLoopInRiskAcceptedNotification{
		SwapHash: swapHash[:],
	}

	select {
	case decision := <-store.decisions:
		require.Equal(t, ConfirmationRiskDecisionAccepted, decision)

	case <-ctx.Done():
		t.Fatalf("risk decision was not persisted: %v", ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxUsesPersistedAcceptedRiskTime verifies that live
// risk notifications use the durable receipt time, not the local channel
// receive time, when reconstructing the payment deadline.
func TestMonitorInvoiceAndHtlcTxUsesPersistedAcceptedRiskTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{4, 5, 7}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{8},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 1,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	notificationMgr := &mockNotificationManager{
		riskAccepted: make(
			chan *swapserverrpc.
				ServerStaticLoopInRiskAcceptedNotification, 1,
		),
	}

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:       mockLnd.ChainNotifier,
		DepositManager:      &noopDepositManager{},
		InvoicesClient:      mockLnd.LndServices.Invoices,
		LndClient:           mockLnd.Client,
		ChainParams:         mockLnd.ChainParams,
		NotificationManager: notificationMgr,
		Store: &mockStore{
			loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
				swapHash: {
					ConfirmationRiskDecision: ConfirmationRiskDecisionAccepted,
					ConfirmationRiskDecisionTime: time.Now().Add(
						-time.Minute,
					),
				},
			},
		},
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled before risk acceptance: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	notificationMgr.riskAccepted <- &swapserverrpc.
		ServerStaticLoopInRiskAcceptedNotification{
		SwapHash: swapHash[:],
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxPersistsReplayedRiskAccepted verifies that a risk
// notification replayed after the swap row exists is written back to the store.
func TestMonitorInvoiceAndHtlcTxPersistsReplayedRiskAccepted(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{5, 6, 10}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{14},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	notificationMgr := &mockNotificationManager{
		riskAccepted: make(
			chan *swapserverrpc.
				ServerStaticLoopInRiskAcceptedNotification, 1,
		),
	}
	store := &recordingRiskStore{
		mockStore: &mockStore{
			loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
				swapHash: {},
			},
		},
		decisions: make(chan ConfirmationRiskDecision, 1),
	}

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:       mockLnd.ChainNotifier,
		DepositManager:      &noopDepositManager{},
		InvoicesClient:      mockLnd.LndServices.Invoices,
		LndClient:           mockLnd.Client,
		ChainParams:         mockLnd.ChainParams,
		NotificationManager: notificationMgr,
		Store:               store,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	notificationMgr.riskAccepted <- &swapserverrpc.
		ServerStaticLoopInRiskAcceptedNotification{
		SwapHash: swapHash[:],
	}

	select {
	case decision := <-store.decisions:
		require.Equal(t, ConfirmationRiskDecisionAccepted, decision)

	case <-ctx.Done():
		t.Fatalf("risk decision was not persisted: %v", ctx.Err())
	}

	stored := store.loopIns[swapHash]
	require.Equal(t, ConfirmationRiskDecisionAccepted,
		stored.ConfirmationRiskDecision)
	require.False(t, stored.ConfirmationRiskDecisionTime.IsZero())

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxPersistsRiskRejected verifies that a server-side
// confirmation risk rejection is persisted and exits through the generic error
// path so the FSM unlocks deposits.
func TestMonitorInvoiceAndHtlcTxPersistsRiskRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{5, 6, 7}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{9},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        mockLnd.Height,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
			Value:    200_000,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	notificationMgr := &mockNotificationManager{
		riskRejected: make(
			chan *swapserverrpc.
				ServerStaticLoopInRiskRejectedNotification, 1,
		),
	}

	store := &recordingRiskStore{
		mockStore: &mockStore{
			loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
				swapHash: {},
			},
		},
		decisions: make(chan ConfirmationRiskDecision, 1),
	}

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		TxOutChecker:        unspentDepositChecker(loopIn.Deposits),
		ChainNotifier:       mockLnd.ChainNotifier,
		DepositManager:      &noopDepositManager{},
		InvoicesClient:      mockLnd.LndServices.Invoices,
		LndClient:           mockLnd.Client,
		ChainParams:         mockLnd.ChainParams,
		NotificationManager: notificationMgr,
		Store:               store,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	notificationMgr.riskRejected <- &swapserverrpc.ServerStaticLoopInRiskRejectedNotification{ // nolint: lll
		SwapHash: swapHash[:],
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	select {
	case decision := <-store.decisions:
		require.Equal(t, ConfirmationRiskDecisionRejected, decision)

	case <-ctx.Done():
		t.Fatalf("risk decision was not persisted: %v", ctx.Err())
	}

	stored := store.loopIns[swapHash]
	require.Equal(t, ConfirmationRiskDecisionRejected,
		stored.ConfirmationRiskDecision)
	require.False(t, stored.ConfirmationRiskDecisionTime.IsZero())

	select {
	case event := <-resultChan:
		require.Equal(t, fsm.OnError, event)
		require.ErrorContains(
			t, f.LastActionError,
			"server rejected confirmation risk wait",
		)
	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxRecoversAcceptedRiskDecision verifies that a
// persisted risk acceptance restarts the payment deadline with elapsed time
// preserved after restart.
func TestMonitorInvoiceAndHtlcTxRecoversAcceptedRiskDecision(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{5, 6, 8}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{12},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:                     swapHash,
		SwapInvoice:                  testSwapInvoice,
		HtlcCltvExpiry:               2_000,
		InitiationHeight:             uint32(mockLnd.Height),
		InitiationTime:               time.Now(),
		ProtocolVersion:              version.ProtocolVersion_V0,
		ClientPubkey:                 clientKey.PubKey(),
		ServerPubkey:                 serverKey.PubKey(),
		PaymentTimeoutSeconds:        1,
		ConfirmationRiskDecision:     ConfirmationRiskDecisionAccepted,
		ConfirmationRiskDecisionTime: time.Now().Add(-time.Minute),
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
			Value:    200_000,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	depositMgr.transitionChan = make(chan depositTransition, 1)

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		TxOutChecker:   unspentDepositChecker(loopIn.Deposits),
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: depositMgr,
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	select {
	case transition := <-depositMgr.transitionChan:
		require.Equal(t, fsm.OnError, transition.event)
		require.Equal(t, deposit.Deposited, transition.state)

	case <-ctx.Done():
		t.Fatalf("deposits were not unlocked: %v", ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxRecoversRejectedRiskDecision verifies that a
// persisted risk rejection still cancels after restart and exits through the
// generic error path so the FSM unlocks deposits.
func TestMonitorInvoiceAndHtlcTxRecoversRejectedRiskDecision(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{5, 6, 9}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{13},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:                     swapHash,
		SwapInvoice:                  testSwapInvoice,
		HtlcCltvExpiry:               mockLnd.Height,
		InitiationHeight:             uint32(mockLnd.Height),
		InitiationTime:               time.Now(),
		ProtocolVersion:              version.ProtocolVersion_V0,
		ClientPubkey:                 clientKey.PubKey(),
		ServerPubkey:                 serverKey.PubKey(),
		PaymentTimeoutSeconds:        3_600,
		ConfirmationRiskDecision:     ConfirmationRiskDecisionRejected,
		ConfirmationRiskDecisionTime: time.Now(),
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
			Value:    200_000,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	depositMgr.transitionChan = make(chan depositTransition, 1)

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		TxOutChecker:   unspentDepositChecker(loopIn.Deposits),
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: depositMgr,
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	select {
	case event := <-resultChan:
		require.Equal(t, fsm.OnError, event)
		require.ErrorContains(
			t, f.LastActionError,
			"server rejected confirmation risk wait",
		)
	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxDoesNotCancelWhenOriginalOutpointVanishes
// verifies that once the monitor state is reached, a missing original deposit
// outpoint does not cancel the invoice. After HTLC signatures are handed to the
// server, the outpoint can disappear because the server published the expected
// HTLC transaction.
func TestMonitorInvoiceAndHtlcTxDoesNotCancelWhenOriginalOutpointVanishes(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{5, 7, 9}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{10},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	txOutChecker := &recordingTxOutChecker{}
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: &noopDepositManager{},
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
		TxOutChecker:   txOutChecker,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice should not have been canceled: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}

	require.Empty(t, txOutChecker.outpoints)
}

// TestMonitorInvoiceAndHtlcTxDoesNotCancelAcceptedInvoiceForMissingOutpoint
// verifies that the outpoint-vanished fallback is only active before payment
// has started. Once the invoice is accepted, the original deposit may disappear
// because the server has moved forward with the swap.
func TestMonitorInvoiceAndHtlcTxDoesNotCancelAcceptedInvoiceForMissingOutpoint(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{6, 8, 10}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{11},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractAccepted,
	})

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: &noopDepositManager{},
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
		TxOutChecker:   &recordingTxOutChecker{},
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice should not have been canceled: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	cancel()
	select {
	case <-resultChan:

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxStartsDeadlineAtLegacyMinConfs verifies that the
// monitor action preserves the legacy payment deadline fallback when no risk
// decision has been observed locally.
func TestMonitorInvoiceAndHtlcTxStartsDeadlineAtLegacyMinConfs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{7, 8, 9}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{8},
		Index: 0,
	}
	depositRecord := &deposit.Deposit{
		OutPoint: depositOutpoint,
	}
	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 1,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{depositRecord},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier: mockLnd.ChainNotifier,
		DepositManager: &noopDepositManager{
			deposits: []*deposit.Deposit{depositRecord},
		},
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled before deposit confirmation: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	confirmationHeight := int64(mockLnd.Height) - deposit.MinConfs + 1
	depositRecord.Lock()
	depositRecord.ConfirmationHeight = confirmationHeight
	depositRecord.Unlock()

	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height))

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled immediately after deposit "+
			"confirmation: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxStartsLegacyFallbackWithNotificationManager
// verifies that the legacy payment deadline fallback still applies when the
// notification manager is configured but no risk decision has been observed.
func TestMonitorInvoiceAndHtlcTxStartsLegacyFallbackWithNotificationManager(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{7, 8, 10}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{9},
		Index: 0,
	}
	depositRecord := &deposit.Deposit{
		OutPoint: depositOutpoint,
	}
	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now().Add(-time.Hour),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 1,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{depositRecord},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	notificationMgr := &mockNotificationManager{
		riskAccepted: make(
			chan *swapserverrpc.ServerStaticLoopInRiskAcceptedNotification,
			1,
		),
	}

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier: mockLnd.ChainNotifier,
		DepositManager: &noopDepositManager{
			deposits: []*deposit.Deposit{depositRecord},
		},
		InvoicesClient:      mockLnd.LndServices.Invoices,
		LndClient:           mockLnd.Client,
		ChainParams:         mockLnd.ChainParams,
		NotificationManager: notificationMgr,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	confirmationHeight := int64(mockLnd.Height) - deposit.MinConfs + 1
	depositRecord.Lock()
	depositRecord.ConfirmationHeight = confirmationHeight
	depositRecord.Unlock()

	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height))

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled before payment deadline: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxStartsLegacyFallbackAtCurrentHeight verifies that
// recovery can arm the legacy payment deadline without waiting for a later
// block notification.
func TestMonitorInvoiceAndHtlcTxStartsLegacyFallbackAtCurrentHeight(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{7, 8, 12}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{13},
		Index: 0,
	}
	staleDeposit := &deposit.Deposit{
		OutPoint:           depositOutpoint,
		ConfirmationHeight: 0,
	}
	confirmationHeight := int64(mockLnd.Height) - deposit.MinConfs + 1
	freshDeposit := &deposit.Deposit{
		OutPoint:           depositOutpoint,
		ConfirmationHeight: confirmationHeight,
	}
	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now().Add(-time.Hour),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 1,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{staleDeposit},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})
	store := &recordingRiskStore{
		mockStore: &mockStore{
			loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
				swapHash: {},
			},
		},
		decisions: make(chan ConfirmationRiskDecision, 1),
	}

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier: &silentBlockChainNotifier{
			ChainNotifierClient: mockLnd.ChainNotifier,
		},
		DepositManager: &noopDepositManager{
			deposits: []*deposit.Deposit{freshDeposit},
		},
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
		Store:          store,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	select {
	case decision := <-store.decisions:
		require.Equal(t, ConfirmationRiskDecisionAccepted, decision)

	case <-ctx.Done():
		t.Fatalf("legacy fallback decision was not persisted: %v",
			ctx.Err())
	}
	require.Equal(t, ConfirmationRiskDecisionAccepted,
		store.loopIns[swapHash].ConfirmationRiskDecision)
	require.False(t,
		store.loopIns[swapHash].ConfirmationRiskDecisionTime.IsZero())

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled before payment deadline: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestMonitorInvoiceAndHtlcTxRefreshesDepositsForLegacyFallback verifies that a
// recovered monitor state does not rely on stale selected-deposit snapshots when
// deciding whether the legacy payment deadline fallback has opened.
func TestMonitorInvoiceAndHtlcTxRefreshesDepositsForLegacyFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{7, 8, 11}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{12},
		Index: 0,
	}
	staleDeposit := &deposit.Deposit{
		OutPoint:           depositOutpoint,
		ConfirmationHeight: 0,
	}
	confirmationHeight := int64(mockLnd.Height) - deposit.MinConfs + 1
	freshDeposit := &deposit.Deposit{
		OutPoint:           depositOutpoint,
		ConfirmationHeight: confirmationHeight,
	}
	type depositLookup struct {
		outpoints     []string
		ignoreUnknown bool
	}
	depositLookups := make(chan depositLookup, 1)
	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        2_000,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now().Add(-time.Hour),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 1,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{staleDeposit},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier: mockLnd.ChainNotifier,
		DepositManager: &noopDepositManager{
			deposits: []*deposit.Deposit{freshDeposit},
			depositsForOutpoints: func(outpoints []string,
				ignoreUnknown bool) {

				select {
				case depositLookups <- depositLookup{
					outpoints: append(
						[]string(nil), outpoints...,
					),
					ignoreUnknown: ignoreUnknown,
				}:
				default:
				}
			},
		},
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height))

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice canceled immediately after deposit "+
			"confirmation: %v", hash)

	case <-time.After(200 * time.Millisecond):
	}

	select {
	case lookup := <-depositLookups:
		require.Equal(t, []string{
			depositOutpoint.String(),
		}, lookup.outpoints)
		require.False(t, lookup.ignoreUnknown)

	case <-ctx.Done():
		t.Fatalf("deposit refresh was not called: %v", ctx.Err())
	}

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	cancel()
	select {
	case event := <-resultChan:
		require.Equal(t, fsm.NoOp, event)

	case <-time.After(time.Second):
		t.Fatal("monitor action did not exit")
	}
}

// TestLegacyConfirmationFallbackStopsOnFreshnessFailure verifies that MinConfs
// is not evaluated from cached deposits when the wallet reconciliation fails.
func TestLegacyConfirmationFallbackStopsOnFreshnessFailure(t *testing.T) {
	outpoint := wire.OutPoint{
		Hash:  chainhash.Hash{14},
		Index: 0,
	}
	lookupCalled := false
	depositManager := &noopDepositManager{
		deposits: []*deposit.Deposit{{
			OutPoint:           outpoint,
			ConfirmationHeight: 1,
		}},
		ensureFreshErr: errors.New("wallet unavailable"),
		depositsForOutpoints: func([]string, bool) {
			lookupCalled = true
		},
	}
	f := &FSM{
		cfg: &Config{
			DepositManager: depositManager,
		},
		loopIn: &StaticAddressLoopIn{
			DepositOutpoints: []string{outpoint.String()},
		},
	}

	reached := f.shouldStartLegacyConfirmationFallback(
		t.Context(), deposit.MinConfs,
	)
	require.False(t, reached)
	require.False(t, lookupCalled)
}

// TestMonitorInvoiceAndHtlcTxUnlocksOnHtlcTimeoutWithoutDeadline verifies that
// deposits are unlocked even if the payment deadline never started before the
// HTLC timeout path opened.
func TestMonitorInvoiceAndHtlcTxUnlocksOnHtlcTimeoutWithoutDeadline(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{10, 11, 12}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{10},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        mockLnd.Height,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
			Value:    200_000,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		TxOutChecker:   unspentDepositChecker(loopIn.Deposits),
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: depositMgr,
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height+1))

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnSwapTimedOut, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Equal(t, []fsm.EventType{fsm.OnError}, depositMgr.events)
	require.Equal(t, []fsm.StateType{deposit.Deposited}, depositMgr.states)
	require.Equal(t, []lntypes.Hash{swapHash}, depositMgr.releasedFor)
}

// TestMonitorInvoiceAndHtlcTxTimeoutKeepsTakenDeposit checks that the release
// at the htlc expiry leaves a deposit alone that another swap took after this
// swap released it.
func TestMonitorInvoiceAndHtlcTxTimeoutKeepsTakenDeposit(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	swapHash := lntypes.Hash{10, 11, 12}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{10},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:              swapHash,
		SwapInvoice:           testSwapInvoice,
		HtlcCltvExpiry:        mockLnd.Height,
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		ProtocolVersion:       version.ProtocolVersion_V0,
		ClientPubkey:          clientKey.PubKey(),
		ServerPubkey:          serverKey.PubKey(),
		PaymentTimeoutSeconds: 3_600,
		DepositOutpoints: []string{
			depositOutpoint.String(),
		},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: depositMgr,
		TxOutChecker:   unspentDepositChecker(loopIn.Deposits),
		InvoicesClient: mockLnd.LndServices.Invoices,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)

	// Another swap took the deposit after this swap released it.
	otherSwap := lntypes.Hash{13, 14, 15}
	taken := depositMgr.active[depositOutpoint]
	taken.SetState(deposit.LoopingIn)
	taken.SwapHash = &otherSwap

	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height+1))

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnSwapTimedOut, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Empty(t, depositMgr.events)
	require.Equal(t, []lntypes.Hash{swapHash}, depositMgr.releasedFor)
	require.True(t, taken.IsInState(deposit.LoopingIn))
	require.Equal(t, &otherSwap, taken.SwapHash)
}

// TestMonitorInvoiceAndHtlcTxDoesNotAdvanceWhenTimeoutDepositTransitionFails
// verifies that a failed deposit timeout transition keeps the loop-in in its
// recoverable monitor state.
func TestMonitorInvoiceAndHtlcTxDoesNotAdvanceWhenTimeoutDepositTransitionFails(
	t *testing.T) {

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{20, 21, 22}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractCanceled,
	})

	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionNone,
		mockLnd.LndServices.Invoices,
	)
	// A confirmed HTLC consumes every original input.
	f.cfg.TxOutChecker = &recordingTxOutChecker{}
	f.loopIn.HtlcCltvExpiry = mockLnd.Height
	depositMgr.err = errors.New("transition failed")
	htlcConf := htlcConfirmation(t, f)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	select {
	case <-mockLnd.SingleInvoiceSubcribeChannel:
	case <-ctx.Done():
		t.Fatalf("invoice subscription not registered: %v", ctx.Err())
	}

	var confRegistration *test.ConfRegistration
	select {
	case confRegistration = <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc conf registration not received: %v", ctx.Err())
	}

	confRegistration.ConfChan <- htlcConf

	select {
	case transition := <-depositMgr.transitionChan:
		require.Equal(t, deposit.OnSweepingHtlcTimeout, transition.event)
		require.Equal(t, deposit.SweepHtlcTimeout, transition.state)

	case <-ctx.Done():
		t.Fatalf("deposit timeout transition was not attempted: %v",
			ctx.Err())
	}

	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height+1))

	select {
	case event := <-resultChan:
		require.Equal(t, OnRecover, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}
}

// TestMonitorInvoiceAndHtlcTxRetriesOnlyPendingTimeoutDeposits verifies that a
// retry after a partial timeout transition skips deposits that already reached
// the target state.
func TestMonitorInvoiceAndHtlcTxRetriesOnlyPendingTimeoutDeposits(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{26, 27, 28}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractCanceled,
	})

	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionNone,
		mockLnd.LndServices.Invoices,
	)
	// A confirmed HTLC consumes every original input.
	f.cfg.TxOutChecker = &recordingTxOutChecker{}
	f.loopIn.HtlcCltvExpiry = mockLnd.Height

	firstDeposit := f.loopIn.Deposits[0]
	secondDeposit := &deposit.Deposit{
		OutPoint: wire.OutPoint{Index: 1},
		Value:    300_000,
	}
	firstDeposit.SetState(deposit.LoopingIn)
	secondDeposit.SetState(deposit.LoopingIn)
	f.loopIn.Deposits = append(f.loopIn.Deposits, secondDeposit)
	depositMgr.active[secondDeposit.OutPoint] = secondDeposit

	attempts := 0
	depositMgr.transition = func(deposits []*deposit.Deposit,
		_ fsm.EventType, state fsm.StateType) error {

		attempts++
		if attempts == 1 {
			deposits[0].SetState(state)

			return errors.New("partial transition")
		}
		for _, d := range deposits {
			d.SetState(state)
		}

		return nil
	}
	depositMgr.transitionChan = make(chan depositTransition, 2)
	htlcConf := htlcConfirmation(t, f)

	runMonitor := func(runCtx context.Context) chan fsm.EventType {
		resultChan := make(chan fsm.EventType, 1)
		go func() {
			resultChan <- f.MonitorInvoiceAndHtlcTxAction(runCtx, nil)
		}()

		select {
		case <-mockLnd.SingleInvoiceSubcribeChannel:
		case <-runCtx.Done():
			t.Fatalf("invoice subscription not registered: %v",
				runCtx.Err())
		}

		var confRegistration *test.ConfRegistration
		select {
		case confRegistration = <-mockLnd.RegisterConfChannel:
		case <-runCtx.Done():
			t.Fatalf("htlc conf registration not received: %v",
				runCtx.Err())
		}
		confRegistration.ConfChan <- htlcConf

		return resultChan
	}

	firstCtx, cancelFirst := context.WithCancel(ctx)
	firstResult := runMonitor(firstCtx)
	select {
	case event := <-firstResult:
		require.Equal(t, OnRecover, event)
	case <-ctx.Done():
		t.Fatalf("first monitor attempt did not exit: %v", ctx.Err())
	}
	cancelFirst()
	firstTransition := <-depositMgr.transitionChan

	require.True(t, firstDeposit.IsInState(deposit.SweepHtlcTimeout))
	require.True(t, secondDeposit.IsInState(deposit.LoopingIn))

	secondCtx, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	secondResult := runMonitor(secondCtx)
	secondTransition := <-depositMgr.transitionChan
	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height+1))

	select {
	case event := <-secondResult:
		require.Equal(t, OnSweepHtlcTimeout, event)
	case <-ctx.Done():
		t.Fatalf("second monitor attempt did not exit: %v", ctx.Err())
	}

	require.Equal(t, []*deposit.Deposit{
		firstDeposit, secondDeposit,
	}, firstTransition.deposits)
	require.Equal(t, []*deposit.Deposit{
		secondDeposit,
	}, secondTransition.deposits)
	require.True(t, firstDeposit.IsInState(deposit.SweepHtlcTimeout))
	require.True(t, secondDeposit.IsInState(deposit.SweepHtlcTimeout))
}

// TestMonitorInvoiceAndHtlcTxDoesNotFailWhenTimeoutUnlockFails verifies that a
// failed unlock does not make the loop-in terminal while deposits remain
// locked.
func TestMonitorInvoiceAndHtlcTxDoesNotFailWhenTimeoutUnlockFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{23, 24, 25}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionNone,
		mockLnd.LndServices.Invoices,
	)
	f.loopIn.HtlcCltvExpiry = mockLnd.Height
	depositMgr.err = errors.New("transition failed")

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	waitForMonitorSubscriptions(t, ctx, mockLnd)
	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height+1))

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	select {
	case event := <-resultChan:
		require.Equal(t, OnRecover, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Equal(t, []fsm.EventType{fsm.OnError}, depositMgr.events)
	require.Equal(t, []fsm.StateType{deposit.Deposited}, depositMgr.states)
}

// waitForMonitorSubscriptions waits until invoice and HTLC watchers are active.
func waitForMonitorSubscriptions(t *testing.T, ctx context.Context,
	mockLnd *test.LndMockServices) {

	t.Helper()

	select {
	case <-mockLnd.SingleInvoiceSubcribeChannel:
	case <-ctx.Done():
		t.Fatalf("invoice subscription not registered: %v", ctx.Err())
	}

	select {
	case <-mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc conf registration not received: %v", ctx.Err())
	}
}

// newInvoiceMonitorTestFSM creates the minimal monitor-state setup shared by
// invoice precedence and cancellation tests.
func newInvoiceMonitorTestFSM(t *testing.T, ctx context.Context,
	mockLnd *test.LndMockServices, swapHash lntypes.Hash,
	decision ConfirmationRiskDecision,
	invoicesClient lndclient.InvoicesClient) (*FSM, *recordingDepositManager) {

	t.Helper()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	depositOutpoint := wire.OutPoint{Hash: chainhash.Hash(swapHash)}
	loopIn := &StaticAddressLoopIn{
		SwapHash:                     swapHash,
		SwapInvoice:                  testSwapInvoice,
		HtlcCltvExpiry:               mockLnd.Height + 1_000,
		InitiationHeight:             uint32(mockLnd.Height),
		InitiationTime:               time.Now(),
		ProtocolVersion:              version.ProtocolVersion_V0,
		ClientPubkey:                 clientKey.PubKey(),
		ServerPubkey:                 serverKey.PubKey(),
		PaymentTimeoutSeconds:        3_600,
		ConfirmationRiskDecision:     decision,
		ConfirmationRiskDecisionTime: time.Now(),
		DepositOutpoints:             []string{depositOutpoint.String()},
		Deposits: []*deposit.Deposit{{
			OutPoint: depositOutpoint,
			Value:    200_000,
		}},
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	depositMgr := newRecordingDepositManager(loopIn.Deposits...)
	depositMgr.transitionChan = make(chan depositTransition, 1)
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    clientKey.PubKey(),
				ServerPubkey:    serverKey.PubKey(),
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		TxOutChecker:   unspentDepositChecker(loopIn.Deposits),
		ChainNotifier:  mockLnd.ChainNotifier,
		DepositManager: depositMgr,
		InvoicesClient: invoicesClient,
		LndClient:      mockLnd.Client,
		ChainParams:    mockLnd.ChainParams,
	}

	f, err := NewFSM(ctx, loopIn, cfg, true)
	require.NoError(t, err)

	return f, depositMgr
}

// htlcConfirmation returns a confirmation of an htlc tx that spends the
// deposits the loop-in was signed for and pays to its htlc.
func htlcConfirmation(t *testing.T, f *FSM) *chainntnfs.TxConfirmation {
	t.Helper()

	htlc, err := f.loopIn.getHtlc(f.cfg.ChainParams)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	for _, outpoint := range f.htlcTxInputs() {
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: outpoint})
	}
	tx.AddTxOut(&wire.TxOut{Value: 100_000, PkScript: htlc.PkScript})

	return &chainntnfs.TxConfirmation{Tx: tx}
}

// decoyTxOutChecker is a TxOutChecker whose answer a test can change while
// the monitor runs. It reports the requested outpoints as spent until unspent
// is set, so that a canceled invoice doesn't release the deposits early.
type decoyTxOutChecker struct {
	unspent atomic.Bool
}

// GetTxOuts returns an output for every requested outpoint if unspent is set,
// and none otherwise.
func (c *decoyTxOutChecker) GetTxOuts(_ context.Context,
	outpoints []wire.OutPoint) (map[wire.OutPoint]*wire.TxOut, error) {

	txOuts := make(map[wire.OutPoint]*wire.TxOut, len(outpoints))
	if !c.unspent.Load() {
		return txOuts, nil
	}

	for _, outpoint := range outpoints {
		txOuts[outpoint] = wire.NewTxOut(200_000, []byte{0x51})
	}

	return txOuts, nil
}

// SpentByTxPayingTo reports that no wallet tx paying to the script spent the
// outpoints.
func (c *decoyTxOutChecker) SpentByTxPayingTo(context.Context,
	[]wire.OutPoint, []byte, int32) (bool, error) {

	return false, nil
}

// ConfirmedSpendingTx reports that the wallet lists no confirmed spender.
func (c *decoyTxOutChecker) ConfirmedSpendingTx(context.Context,
	wire.OutPoint, int32) (*wire.MsgTx, error) {

	return nil, nil
}

// decoyMonitorTest runs the monitor of a swap with a canceled invoice and one
// deposit. The tests deliver a decoy confirmation and then drive the deposit
// spend watch.
type decoyMonitorTest struct {
	t          *testing.T
	ctx        context.Context
	mockLnd    *test.LndMockServices
	f          *FSM
	depositMgr *recordingDepositManager
	txOuts     *decoyTxOutChecker
	resultChan chan fsm.EventType
}

// newDecoyMonitorTest creates the swap for a decoyMonitorTest.
func newDecoyMonitorTest(t *testing.T, ctx context.Context) *decoyMonitorTest {
	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{32, 33, 35}

	// With the invoice canceled, an htlc confirmation locks the deposits
	// for the timeout sweep right away.
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractCanceled,
	})

	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionNone,
		mockLnd.LndServices.Invoices,
	)
	depositMgr.transitionChan = make(chan depositTransition, 4)

	dep := f.loopIn.Deposits[0]
	dep.SetState(deposit.LoopingIn)
	dep.AddressParams = &script.Parameters{
		PkScript: []byte{0x51, 0x20, 0x01},
	}

	// The htlc expires two blocks from now.
	f.loopIn.HtlcCltvExpiry = mockLnd.Height + 2

	txOuts := &decoyTxOutChecker{}
	f.cfg.TxOutChecker = txOuts

	return &decoyMonitorTest{
		t:          t,
		ctx:        ctx,
		mockLnd:    mockLnd,
		f:          f,
		depositMgr: depositMgr,
		txOuts:     txOuts,
		resultChan: make(chan fsm.EventType, 1),
	}
}

// htlcTx returns a fee variant of the htlc tx. Every variant spends the same
// deposits and pays to the htlc, the output value makes the txid differ.
func (d *decoyMonitorTest) htlcTx(value int64) *wire.MsgTx {
	tx := htlcConfirmation(d.t, d.f).Tx
	tx.TxOut[0].Value = value

	return tx
}

// start runs the monitor and returns the htlc confirmation registration.
func (d *decoyMonitorTest) start() *test.ConfRegistration {
	go func() {
		d.resultChan <- d.f.MonitorInvoiceAndHtlcTxAction(d.ctx, nil)
	}()

	select {
	case <-d.mockLnd.SingleInvoiceSubcribeChannel:
	case <-d.ctx.Done():
		d.t.Fatalf("invoice subscription not registered: %v",
			d.ctx.Err())
	}

	reg := d.confRegistration()
	require.Nil(d.t, reg.TxID)

	return reg
}

// confRegistration waits for the next htlc confirmation registration.
func (d *decoyMonitorTest) confRegistration() *test.ConfRegistration {
	select {
	case reg := <-d.mockLnd.RegisterConfChannel:
		return reg

	case event := <-d.resultChan:
		d.t.Fatalf("monitor exited with %v: %v", event,
			d.f.LastActionError)

	case <-d.ctx.Done():
		d.t.Fatalf("htlc conf registration not received: %v",
			d.ctx.Err())
	}

	return nil
}

// spendRegistration waits for the next deposit spend registration. The
// deposits must not move before it arrives.
func (d *decoyMonitorTest) spendRegistration() *test.SpendRegistration {
	select {
	case reg := <-d.mockLnd.RegisterSpendChannel:
		require.NotNil(d.t, reg.ReorgChan)

		return reg

	case transition := <-d.depositMgr.transitionChan:
		d.t.Fatalf("deposits moved to %v", transition.state)

	case event := <-d.resultChan:
		d.t.Fatalf("monitor exited with %v: %v", event,
			d.f.LastActionError)

	case <-d.ctx.Done():
		d.t.Fatalf("deposit spend registration not received: %v",
			d.ctx.Err())
	}

	return nil
}

// decoyConf returns the confirmation of a tx that pays a dust output to the
// htlc from an input the server controls, without spending the deposits.
func (d *decoyMonitorTest) decoyConf() *chainntnfs.TxConfirmation {
	htlc, err := d.f.loopIn.getHtlc(d.f.cfg.ChainParams)
	require.NoError(d.t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash: chainhash.Hash{0xde, 0xad},
		},
	})
	tx.AddTxOut(&wire.TxOut{Value: 330, PkScript: htlc.PkScript})

	return &chainntnfs.TxConfirmation{Tx: tx}
}

// decoy confirms a dust output to the htlc that doesn't spend the deposits
// and returns the deposit spend registration that follows.
func (d *decoyMonitorTest) decoy(
	reg *test.ConfRegistration) *test.SpendRegistration {

	reg.ConfChan <- d.decoyConf()

	return d.spendRegistration()
}

// spend reports the tx as the spender of the watched deposit and returns the
// confirmation registration for its txid.
func (d *decoyMonitorTest) spend(reg *test.SpendRegistration,
	tx *wire.MsgTx) *test.ConfRegistration {

	reg.SpendChannel <- &chainntnfs.SpendDetail{SpendingTx: tx}

	confReg := d.confRegistration()
	require.NotNil(d.t, confReg.TxID)
	require.Equal(d.t, tx.TxHash(), *confReg.TxID)

	return confReg
}

// confirm delivers the confirmation of the htlc tx and waits for the deposits
// to be locked for the timeout sweep.
func (d *decoyMonitorTest) confirm(reg *test.ConfRegistration,
	tx *wire.MsgTx) {

	reg.ConfChan <- &chainntnfs.TxConfirmation{Tx: tx}

	select {
	case transition := <-d.depositMgr.transitionChan:
		require.Equal(
			d.t, deposit.SweepHtlcTimeout, transition.state,
		)

	case <-d.ctx.Done():
		d.t.Fatalf("deposits were not locked after the htlc "+
			"confirmation: %v", d.ctx.Err())
	}
}

// expire notifies a block at which the htlc has timed out.
func (d *decoyMonitorTest) expire() {
	height := max(d.mockLnd.Height, d.f.loopIn.HtlcCltvExpiry) + 1
	require.NoError(d.t, d.mockLnd.NotifyHeight(height))
}

// requireWaiting checks that the monitor keeps running and didn't touch the
// deposits.
func (d *decoyMonitorTest) requireWaiting() {
	select {
	case event := <-d.resultChan:
		d.t.Fatalf("monitor exited with %v: %v", event,
			d.f.LastActionError)

	case transition := <-d.depositMgr.transitionChan:
		d.t.Fatalf("deposits moved to %v", transition.state)

	case <-time.After(200 * time.Millisecond):
	}
}

// result waits for the monitor to exit.
func (d *decoyMonitorTest) result() fsm.EventType {
	select {
	case event := <-d.resultChan:
		return event

	case <-d.ctx.Done():
		d.t.Fatalf("monitor did not exit: %v", d.ctx.Err())
	}

	return fsm.NoOp
}

// requireTimeoutSweep expires the htlc and checks that the swap sweeps it and
// that the deposits were never released.
func (d *decoyMonitorTest) requireTimeoutSweep() {
	d.expire()
	require.Equal(d.t, OnSweepHtlcTimeout, d.result())
	require.NotContains(d.t, d.depositMgr.states, deposit.Deposited)
}

// requireTimedOut lets lnd's wallet list the deposits as unspent, expires the
// htlc and checks that the swap times out and releases the deposits.
func (d *decoyMonitorTest) requireTimedOut() {
	d.txOuts.unspent.Store(true)
	d.expire()
	require.Equal(d.t, OnSwapTimedOut, d.result())
	require.Equal(
		d.t, []fsm.StateType{deposit.Deposited}, d.depositMgr.states,
	)
}

// TestMonitorInvoiceAndHtlcTxIgnoresDecoyHtlcConf verifies that a confirmation
// of a tx that pays to the htlc script but doesn't spend the deposits doesn't
// lock the deposits for the htlc timeout sweep. The htlc confirmation is
// registered by pkScript only, so lnd reports the first tx paying to the htlc
// script, which the server can create from its own funds. The monitor then
// watches the deposit spend and confirms the htlc tx by its txid. A deposit
// spend by a tx that isn't the htlc tx doesn't confirm the htlc either.
func TestMonitorInvoiceAndHtlcTxIgnoresDecoyHtlcConf(t *testing.T) {
	tests := []struct {
		name string

		// nilConf sends a confirmation without a tx instead of the
		// dust decoy.
		nilConf bool

		// spentByHtlc is whether the htlc tx spends the deposits,
		// instead of a tx that doesn't pay to the htlc.
		spentByHtlc bool
	}{
		{
			name:        "dust output from foreign input",
			spentByHtlc: true,
		},
		{
			name:        "nil confirmation",
			nilConf:     true,
			spentByHtlc: true,
		},
		{
			name: "deposits spent by other tx",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(
				t.Context(), testTimeout,
			)
			defer cancel()

			d := newDecoyMonitorTest(t, ctx)
			dep := d.f.loopIn.Deposits[0]
			htlcTx := d.htlcTx(100_000)

			// The monitor must ignore the decoy and watch the
			// deposit spend instead of locking the deposits.
			confReg := d.start()
			if tc.nilConf {
				confReg.ConfChan <- nil
			} else {
				confReg.ConfChan <- d.decoyConf()
			}
			spendReg := d.spendRegistration()
			require.Equal(t, dep.OutPoint, *spendReg.Outpoint)
			require.Equal(
				t, dep.AddressParams.PkScript,
				spendReg.PkScript,
			)

			if !tc.spentByHtlc {
				otherTx := wire.NewMsgTx(2)
				otherTx.AddTxIn(&wire.TxIn{
					PreviousOutPoint: dep.OutPoint,
				})
				otherTx.AddTxOut(&wire.TxOut{
					Value:    100_000,
					PkScript: []byte{0x51},
				})
				spend := &chainntnfs.SpendDetail{
					SpendingTx: otherTx,
				}
				spendReg.SpendChannel <- spend

				select {
				case reg := <-d.mockLnd.RegisterConfChannel:
					t.Fatalf("conf registered for tx %v "+
						"that isn't the htlc tx",
						reg.TxID)

				case <-time.After(200 * time.Millisecond):
				}
				d.requireWaiting()

				cancel()
				require.Equal(t, fsm.NoOp, <-d.resultChan)

				return
			}

			// The htlc tx spends the deposit, and its
			// confirmation is then registered by txid.
			confReg = d.spend(spendReg, htlcTx)
			require.Empty(t, d.depositMgr.transitionChan)

			d.confirm(confReg, htlcTx)
			d.requireTimeoutSweep()
		})
	}
}

// TestMonitorDropsHtlcTxOnReorg verifies that a reorg drops the htlc tx found
// from the deposit spend. The deposits can then be spent by another signed
// fee variant of the htlc tx, or not at all.
func TestMonitorDropsHtlcTxOnReorg(t *testing.T) {
	// The spend is reorged out and another fee variant of the htlc tx
	// spends the deposits.
	t.Run("spend reorg, other fee variant", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)
		variantA, variantB := d.htlcTx(100_000), d.htlcTx(99_000)
		require.NotEqual(t, variantA.TxHash(), variantB.TxHash())

		spendReg := d.decoy(d.start())
		confReg := d.spend(spendReg, variantA)

		// The reorg starts a new spend watch for the same deposit.
		spendReg.ReorgChan <- struct{}{}
		spendReg2 := d.spendRegistration()
		require.Equal(t, *spendReg.Outpoint, *spendReg2.Outpoint)
		require.Equal(t, spendReg.PkScript, spendReg2.PkScript)

		// The txid of variant A is dropped, so a confirmation
		// subscription that fails now registers by script again.
		confReg.ErrChan <- errors.New("lnd restarting")
		confReg = d.confRegistration()
		require.Nil(t, confReg.TxID)

		confReg = d.spend(spendReg2, variantB)
		d.confirm(confReg, variantB)
		d.requireTimeoutSweep()
	})

	// The spend is reorged out and the same htlc tx confirms again after
	// the htlc expiry. lnd's wallet doesn't list the deposits as unspent,
	// so they stay locked.
	t.Run("spend reorg, htlc tx confirms again", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)
		htlcTx := d.htlcTx(100_000)

		spendReg := d.decoy(d.start())
		d.spend(spendReg, htlcTx)

		spendReg.ReorgChan <- struct{}{}
		spendReg = d.spendRegistration()

		d.expire()
		d.requireWaiting()

		confReg := d.spend(spendReg, htlcTx)
		d.confirm(confReg, htlcTx)
		d.requireTimeoutSweep()
	})

	// The spend is reorged out and the htlc tx is gone for good. The swap
	// must not wait for it forever.
	t.Run("spend reorg, htlc tx gone", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)

		spendReg := d.decoy(d.start())
		d.spend(spendReg, d.htlcTx(100_000))

		spendReg.ReorgChan <- struct{}{}
		d.spendRegistration()

		d.requireTimedOut()
	})

	// The spend is reorged out after the htlc tx confirmed. The
	// confirmation no longer counts.
	t.Run("spend reorg after confirmation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)
		htlcTx := d.htlcTx(100_000)

		// With an open invoice the confirmation doesn't lock the
		// deposits yet.
		d.mockLnd.SetInvoice(&lndclient.Invoice{
			Hash:  d.f.loopIn.SwapHash,
			State: invoices.ContractOpen,
		})

		spendReg := d.decoy(d.start())
		confReg := d.spend(spendReg, htlcTx)
		confReg.ConfChan <- &chainntnfs.TxConfirmation{Tx: htlcTx}

		// The monitor must take the confirmation before the reorg.
		require.Eventually(t, func() bool {
			return len(confReg.ConfChan) == 0
		}, testTimeout, 10*time.Millisecond)
		d.requireWaiting()

		spendReg.ReorgChan <- struct{}{}
		d.spendRegistration()

		d.requireTimedOut()
	})

	// A replaced spend registration has its own reorg channel, so a
	// reorg it reports later is not handled a second time.
	t.Run("reorg on a replaced registration", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)

		spendReg := d.decoy(d.start())
		d.spend(spendReg, d.htlcTx(100_000))

		spendReg.ReorgChan <- struct{}{}
		d.spendRegistration()

		spendReg.ReorgChan <- struct{}{}
		select {
		case <-d.mockLnd.RegisterSpendChannel:
			t.Fatal("reorg of a replaced registration was handled")

		case <-time.After(200 * time.Millisecond):
		}

		d.requireTimedOut()
	})

	// A reorg reported by the confirmation subscription drops the txid
	// too, so the confirmation is registered by script again.
	t.Run("confirmation reorg", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)

		spendReg := d.decoy(d.start())
		confReg := d.spend(spendReg, d.htlcTx(100_000))

		require.NotNil(t, confReg.ReorgChan)
		confReg.ReorgChan <- struct{}{}
		confReg = d.confRegistration()
		require.Nil(t, confReg.TxID)

		d.requireTimedOut()
	})
}

// TestMonitorDepositSpendWatchErrors verifies that the monitor is retried if
// the deposit spend can't be watched.
func TestMonitorDepositSpendWatchErrors(t *testing.T) {
	t.Run("subscription error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)

		spendReg := d.decoy(d.start())
		spendReg.ErrChan <- errors.New("lnd restarting")

		require.Equal(t, OnRecover, d.result())
		require.Empty(t, d.depositMgr.states)
	})

	t.Run("registration error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		defer cancel()

		d := newDecoyMonitorTest(t, ctx)
		d.f.loopIn.Deposits[0].AddressParams = nil

		confReg := d.start()
		confReg.ConfChan <- d.decoyConf()

		require.Equal(t, OnRecover, d.result())
		require.Empty(t, d.depositMgr.states)
	})
}

// TestMonitorWatchesSignedDepositOutpoints verifies that the monitor takes the
// htlc tx inputs from the outpoints the htlc tx was signed for. The deposit
// rows of a recovered swap can differ from them, so the spend watch uses the
// first signed outpoint that still has a deposit row.
func TestMonitorWatchesSignedDepositOutpoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	d := newDecoyMonitorTest(t, ctx)

	// The swap was signed for two deposits, but only the second one is
	// still mapped to it.
	first := wire.OutPoint{Hash: chainhash.Hash{6}, Index: 3}
	second := d.f.loopIn.Deposits[0]
	d.f.loopIn.DepositOutpoints = []string{
		first.String(), second.OutPoint.String(),
	}

	htlcTx := d.htlcTx(100_000)
	require.Len(t, htlcTx.TxIn, 2)

	spendReg := d.decoy(d.start())
	require.Equal(t, second.OutPoint, *spendReg.Outpoint)
	require.Equal(t, second.AddressParams.PkScript, spendReg.PkScript)

	confReg := d.spend(spendReg, htlcTx)
	d.confirm(confReg, htlcTx)
	d.requireTimeoutSweep()
}

// TestIsHtlcTx verifies that only a tx that spends exactly the deposits of the
// swap and pays to the htlc is taken as the htlc tx.
func TestIsHtlcTx(t *testing.T) {
	htlcPkScript := []byte{0x00, 0x20, 0x01}
	deposit1 := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0}
	deposit2 := wire.OutPoint{Hash: chainhash.Hash{2}, Index: 1}
	foreign := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 0}

	f := &FSM{
		loopIn: &StaticAddressLoopIn{
			Deposits: []*deposit.Deposit{
				{OutPoint: deposit1},
				{OutPoint: deposit2},
			},
		},
	}

	newTx := func(pkScript []byte, inputs ...wire.OutPoint) *wire.MsgTx {
		tx := wire.NewMsgTx(2)
		for _, input := range inputs {
			tx.AddTxIn(&wire.TxIn{PreviousOutPoint: input})
		}
		tx.AddTxOut(&wire.TxOut{Value: 1_000, PkScript: pkScript})

		return tx
	}

	tests := []struct {
		name string
		tx   *wire.MsgTx
		want bool
	}{
		{
			name: "htlc tx",
			tx:   newTx(htlcPkScript, deposit1, deposit2),
			want: true,
		},
		{
			name: "deposits in other order",
			tx:   newTx(htlcPkScript, deposit2, deposit1),
			want: true,
		},
		{
			name: "nil tx",
		},
		{
			name: "foreign input only",
			tx:   newTx(htlcPkScript, foreign),
		},
		{
			name: "one deposit missing",
			tx:   newTx(htlcPkScript, deposit1),
		},
		{
			name: "foreign input instead of a deposit",
			tx:   newTx(htlcPkScript, deposit1, foreign),
		},
		{
			name: "extra foreign input",
			tx:   newTx(htlcPkScript, deposit1, deposit2, foreign),
		},
		{
			name: "same deposit twice",
			tx:   newTx(htlcPkScript, deposit1, deposit1),
		},
		{
			name: "no htlc output",
			tx:   newTx([]byte{0x51}, deposit1, deposit2),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := f.isHtlcTx(tc.tx, htlcPkScript)
			require.Equal(t, tc.want, got)
		})
	}

	// The htlc tx is signed for the outpoint snapshot. The deposit rows
	// of a recovered swap can differ from it and must not be used then.
	t.Run("snapshot differs from deposit rows", func(t *testing.T) {
		f := &FSM{
			loopIn: &StaticAddressLoopIn{
				DepositOutpoints: []string{
					deposit1.String(), deposit2.String(),
				},
				Deposits: []*deposit.Deposit{
					{OutPoint: deposit1},
				},
			},
		}

		require.True(t, f.isHtlcTx(
			newTx(htlcPkScript, deposit1, deposit2), htlcPkScript,
		))
		require.False(t, f.isHtlcTx(
			newTx(htlcPkScript, deposit1), htlcPkScript,
		))
	})
}

// failingCancelInvoices records cancellation attempts and returns a configured
// error after its release channel is closed.
type failingCancelInvoices struct {
	lndclient.InvoicesClient

	cancelCalls chan lntypes.Hash
	release     chan struct{}
	err         error
}

// flakySubscribeInvoices counts subscription attempts and returns a configured
// subscription error.
type flakySubscribeInvoices struct {
	lndclient.InvoicesClient

	subscribeCalls int
	err            error
}

// firstLookupBarrier blocks the first invoice lookup until its release channel
// is closed.
type firstLookupBarrier struct {
	lndclient.LightningClient

	lookupStarted chan struct{}
	release       chan struct{}
	firstLookup   bool
}

func (f *firstLookupBarrier) LookupInvoice(ctx context.Context,
	hash lntypes.Hash) (*lndclient.Invoice, error) {

	invoice, err := f.LightningClient.LookupInvoice(ctx, hash)
	if f.firstLookup {
		return invoice, err
	}

	f.firstLookup = true
	close(f.lookupStarted)
	select {
	case <-f.release:
		return invoice, err

	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *flakySubscribeInvoices) SubscribeSingleInvoice(ctx context.Context,
	hash lntypes.Hash) (<-chan lndclient.InvoiceUpdate, <-chan error, error) {

	f.subscribeCalls++
	if f.subscribeCalls == 1 {
		return nil, nil, f.err
	}

	return f.InvoicesClient.SubscribeSingleInvoice(ctx, hash)
}

func (f *failingCancelInvoices) CancelInvoice(ctx context.Context,
	hash lntypes.Hash) error {

	select {
	case f.cancelCalls <- hash:
	case <-ctx.Done():
		return ctx.Err()
	}

	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return f.err
}

// TestOriginalDepositOutpointUnavailableRequiresMissingTxOut verifies that a
// present txout does not trigger the RBF cancellation path.
func TestOriginalDepositOutpointUnavailableRequiresMissingTxOut(t *testing.T) {
	originalOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}

	txOutChecker := &recordingTxOutChecker{
		txOuts: map[wire.OutPoint]*wire.TxOut{
			originalOutpoint: {Value: 10_000},
		},
	}
	f := &FSM{
		cfg: &Config{
			TxOutChecker: txOutChecker,
		},
		loopIn: &StaticAddressLoopIn{
			DepositOutpoints: []string{originalOutpoint.String()},
		},
	}

	unavailable, err := f.originalDepositOutpointUnavailable(t.Context())
	require.NoError(t, err)
	require.False(t, unavailable)
	require.Equal(t, [][]wire.OutPoint{{originalOutpoint}},
		txOutChecker.outpoints)
}

// TestSignHtlcTxActionCancelsWhenOriginalOutpointUnavailable verifies that a
// pending loop-in is canceled before HTLC signing if GetTxOuts reports that
// one of the originally selected outpoints is gone.
func TestSignHtlcTxActionCancelsWhenOriginalOutpointUnavailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	swapHash := lntypes.Hash{9, 8, 7}
	originalOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{1},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:         swapHash,
		SwapInvoice:      testSwapInvoice,
		DepositOutpoints: []string{originalOutpoint.String()},
	}

	txOutChecker := &recordingTxOutChecker{}
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		InvoicesClient: mockLnd.LndServices.Invoices,
		TxOutChecker:   txOutChecker,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	event := f.SignHtlcTxAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.ErrorContains(
		t, f.LastActionError, "original deposit outpoint no longer available",
	)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)
	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	require.Equal(t, [][]wire.OutPoint{{originalOutpoint}},
		txOutChecker.outpoints)
}

// TestSignHtlcTxActionDoesNotCancelOnTxOutLookupError verifies that lookup
// failures are treated as errors, but do not cancel the invoice. The invoice is
// only canceled when GetTxOuts omits an original outpoint.
func TestSignHtlcTxActionDoesNotCancelOnTxOutLookupError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	swapHash := lntypes.Hash{9, 8, 6}
	originalOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{3},
		Index: 0,
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:         swapHash,
		DepositOutpoints: []string{originalOutpoint.String()},
	}

	txOutChecker := &recordingTxOutChecker{
		err: errors.New("backend unavailable"),
	}
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		InvoicesClient: mockLnd.LndServices.Invoices,
		TxOutChecker:   txOutChecker,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	event := f.SignHtlcTxAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.ErrorContains(
		t, f.LastActionError, "unable to get txout",
	)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice should not have been canceled: %x", hash)
	default:
	}
}

// failingHtlcSigPushServer receives the client's htlc signatures and then
// answers the push with an error, like a lost response or a server that keeps
// the signatures but reports a failure.
type failingHtlcSigPushServer struct {
	swapserverrpc.StaticAddressServerClient

	// onPush is called while the push is in flight, after the server got
	// the signatures.
	onPush func()

	pushed []*swapserverrpc.PushStaticAddressHtlcSigsRequest
}

// PushStaticAddressHtlcSigs records the request and returns an error.
func (s *failingHtlcSigPushServer) PushStaticAddressHtlcSigs(
	_ context.Context, req *swapserverrpc.PushStaticAddressHtlcSigsRequest,
	_ ...grpc.CallOption) (*swapserverrpc.PushStaticAddressHtlcSigsResponse,
	error) {

	s.pushed = append(s.pushed, req)
	if s.onPush != nil {
		s.onPush()
	}

	return nil, errors.New("htlc sig push failed")
}

// htlcSigPushTest holds a stored swap that is ready to sign its htlc txs and
// a server that fails the signature push.
type htlcSigPushTest struct {
	mockLnd    *test.LndMockServices
	dep        *deposit.Deposit
	loopIn     *StaticAddressLoopIn
	depositMgr *recordingDepositManager
	server     *failingHtlcSigPushServer
	store      *SqlStore
	cfg        *Config
}

// newHtlcSigPushTest creates a swap in InitHtlcTx and stores it in a sql
// store, like InitHtlcAction does, so that state changes are written and can
// be recovered.
func newHtlcSigPushTest(t *testing.T) *htlcSigPushTest {
	t.Helper()

	mockLnd := test.NewMockLnd()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	staticAddr, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, 1000, clientKey.PubKey(),
		serverKey.PubKey(),
	)
	require.NoError(t, err)

	pkScript, err := staticAddr.StaticAddressScript()
	require.NoError(t, err)

	depositID, err := deposit.GetRandomDepositID()
	require.NoError(t, err)

	dep := &deposit.Deposit{
		ID:                   depositID,
		Hash:                 chainhash.Hash{0x42},
		Index:                1,
		Value:                200_000,
		TimeOutSweepPkScript: []byte{0x00, 0x14, 0x1a, 0x2b},
	}
	dep.SetState(deposit.LoopingIn)

	preimage := lntypes.Preimage{0x5a, 0x5b}
	loopIn := &StaticAddressLoopIn{
		SwapHash:                   preimage.Hash(),
		SwapPreimage:               preimage,
		HtlcCltvExpiry:             mockLnd.Height + 1_000,
		InitiationHeight:           uint32(mockLnd.Height),
		InitiationTime:             time.Now(),
		PaymentTimeoutSeconds:      3_600,
		ProtocolVersion:            version.ProtocolVersion_V0,
		ClientPubkey:               clientKey.PubKey(),
		ServerPubkey:               serverKey.PubKey(),
		HtlcTxFeeRate:              100,
		HtlcTxHighFeeRate:          100,
		HtlcTxExtremelyHighFeeRate: 100,
		HtlcTimeoutSweepAddress:    test.GetDestAddr(t, 0x01),
		SwapInvoice:                testSwapInvoice,
		Deposits:                   []*deposit.Deposit{dep},
		DepositOutpoints:           []string{dep.OutPoint.String()},
	}
	loopIn.SetState(InitHtlcTx)

	// The store network is only used to decode the timeout sweep address,
	// which the test helper creates for mainnet.
	testDb := loopdb.NewTestDB(t)
	t.Cleanup(func() {
		require.NoError(t, testDb.Close())
	})

	// Every deposit belongs to a persisted static address, whose
	// parameters the swap signs with.
	addressParams := &script.Parameters{
		ClientPubkey:    clientKey.PubKey(),
		ServerPubkey:    serverKey.PubKey(),
		Expiry:          1000,
		PkScript:        pkScript,
		ProtocolVersion: version.ProtocolVersion_V0,
	}
	addressStore := address.NewSqlStore(testDb.BaseDB)
	require.NoError(
		t, addressStore.CreateStaticAddress(t.Context(), addressParams),
	)
	addressParams.ID, err = addressStore.GetStaticAddressID(
		t.Context(), pkScript,
	)
	require.NoError(t, err)
	dep.AddressParams = addressParams

	depositStore := deposit.NewSqlStore(testDb.BaseDB)
	require.NoError(t, depositStore.CreateDeposit(t.Context(), dep))
	require.NoError(t, depositStore.UpdateDeposit(t.Context(), dep))

	store := NewSqlStore(
		loopdb.NewTypedStore[Querier](testDb),
		clock.NewDefaultClock(), &chaincfg.MainNetParams,
	)
	require.NoError(t, store.CreateLoopIn(t.Context(), loopIn))

	depositMgr := newRecordingDepositManager(dep)
	server := &failingHtlcSigPushServer{}
	cfg := &Config{
		Server: server,
		AddressManager: &mockAddressManager{
			params: addressParams,
		},
		DepositManager: depositMgr,
		Signer:         mockLnd.Signer,
		ChainParams:    mockLnd.ChainParams,
		ChainNotifier:  mockLnd.ChainNotifier,
		LndClient:      mockLnd.Client,
		InvoicesClient: mockLnd.LndServices.Invoices,
		Store:          store,
	}
	cfg.MaxStaticAddrHtlcFeePercentage = 0.02
	cfg.MaxStaticAddrHtlcBackupFeePercentage = 0.05

	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  loopIn.SwapHash,
		State: invoices.ContractOpen,
	})

	return &htlcSigPushTest{
		mockLnd:    mockLnd,
		dep:        dep,
		loopIn:     loopIn,
		depositMgr: depositMgr,
		server:     server,
		store:      store,
		cfg:        cfg,
	}
}

// newFSM returns the state machine of the swap with the server nonces set.
// The nonces come with the init response and are only kept in memory.
func (h *htlcSigPushTest) newFSM(t *testing.T, ctx context.Context) *FSM {
	t.Helper()

	f, err := NewFSM(ctx, h.loopIn, h.cfg, true)
	require.NoError(t, err)

	// The mock signer doesn't check the nonces, so a placeholder is
	// enough.
	var serverNonce [musig2.PubNonceSize]byte
	serverNonce[0] = 0x01
	nonces := [][musig2.PubNonceSize]byte{serverNonce}
	f.htlcServerNonces = nonces
	f.htlcServerNoncesHighFee = nonces
	f.htlcServerNoncesExtremelyHighFee = nonces

	return f
}

// storedState returns the swap state that a restart would recover from.
func (h *htlcSigPushTest) storedState(t *testing.T) fsm.StateType {
	t.Helper()

	stored, err := h.store.GetLoopInByHash(t.Context(), h.loopIn.SwapHash)
	require.NoError(t, err)

	return stored.GetState()
}

// waitForMonitor waits until the swap watches the invoice and the htlc. It
// fails if the swap cancels its invoice instead.
func (h *htlcSigPushTest) waitForMonitor(t *testing.T, ctx context.Context) {
	t.Helper()

	select {
	case <-h.mockLnd.SingleInvoiceSubcribeChannel:
	case hash := <-h.mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice %v was canceled", hash)
	case <-ctx.Done():
		t.Fatalf("invoice wasn't watched: %v", ctx.Err())
	}

	select {
	case <-h.mockLnd.RegisterConfChannel:
	case <-ctx.Done():
		t.Fatalf("htlc confirmation wasn't watched: %v", ctx.Err())
	}
}

// TestSignHtlcTxPushErrorKeepsDepositsLocked verifies that a failed htlc
// signature push doesn't release the deposits. The server may have received
// the signatures and can publish the htlc tx, so the swap must keep its
// deposits and watch the htlc like after a successful push.
func TestSignHtlcTxPushErrorKeepsDepositsLocked(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	h := newHtlcSigPushTest(t)
	f := h.newFSM(t, ctx)

	resultChan := make(chan error, 1)
	go func() {
		resultChan <- f.SendEvent(ctx, OnHtlcInitiated, nil)
	}()

	// The swap must go on to watch the invoice and the htlc instead of
	// failing.
	h.waitForMonitor(t, ctx)

	// The new state is written to the store, so a restart resumes the
	// monitoring.
	require.Equal(t, MonitorInvoiceAndHtlcTx, h.storedState(t))

	cancel()
	require.NoError(t, <-resultChan)

	require.Len(t, h.server.pushed, 1)
	require.NotEmpty(t, h.server.pushed[0].StandardHtlcInfo.Sigs)
	require.Equal(t, MonitorInvoiceAndHtlcTx, h.loopIn.GetState())
	require.Empty(t, h.depositMgr.transitions)
	require.Equal(t, deposit.LoopingIn, h.dep.GetState())
}

// TestSignHtlcTxRestartKeepsDepositsLocked verifies that a swap that is
// recovered in SignHtlcTx keeps its deposits. If loopd stops while the
// signature push is in flight, the server may have the signatures, but the
// stored state is still SignHtlcTx. After the restart the swap must watch the
// invoice and the htlc instead of releasing the deposits.
func TestSignHtlcTxRestartKeepsDepositsLocked(t *testing.T) {
	h := newHtlcSigPushTest(t)

	// First run. loopd shuts down while the push is in flight, after the
	// server got the signatures.
	runCtx, shutdown := context.WithCancel(t.Context())
	defer shutdown()

	h.server.onPush = shutdown

	// Fill the buffer of the mock's invoice subscriptions, so that the
	// stopped run can't subscribe with its canceled context.
	h.mockLnd.SingleInvoiceSubcribeChannel <- nil

	f := h.newFSM(t, runCtx)
	require.NoError(t, f.SendEvent(runCtx, OnHtlcInitiated, nil))

	require.Len(t, h.server.pushed, 1)
	require.NotEmpty(t, h.server.pushed[0].StandardHtlcInfo.Sigs)

	// The state write after the push fails with the canceled context, so
	// the store still has the swap in SignHtlcTx.
	require.Equal(t, SignHtlcTx, h.storedState(t))

	<-h.mockLnd.SingleInvoiceSubcribeChannel

	// Second run. The manager loads the swap from the store and recovers
	// it.
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	manager, err := NewManager(h.cfg, uint32(h.mockLnd.Height))
	require.NoError(t, err)
	require.NoError(t, manager.recoverLoopIns(ctx))

	h.waitForMonitor(t, ctx)

	// The swap monitors the htlc, the invoice is still open and the
	// deposits are still locked.
	require.Equal(t, MonitorInvoiceAndHtlcTx, h.storedState(t))

	select {
	case hash := <-h.mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice %v was canceled", hash)
	default:
	}

	require.Empty(t, h.depositMgr.transitions)
	require.Equal(t, deposit.LoopingIn, h.dep.GetState())
}

// shutdownTxOutChecker cancels the run context when the deposit outpoints are
// looked up and fails with the context error, like an lnd or store call does
// when loopd shuts down.
type shutdownTxOutChecker struct {
	TxOutChecker

	shutdown context.CancelFunc
	ctxErr   func() error
}

// GetTxOuts cancels the run and returns the context error.
func (c *shutdownTxOutChecker) GetTxOuts(context.Context,
	[]wire.OutPoint) (map[wire.OutPoint]*wire.TxOut, error) {

	c.shutdown()

	return nil, c.ctxErr()
}

// TestSignHtlcTxShutdownBeforeSigningKeepsInvoice verifies that a swap that
// is stopped by a shutdown before it signed anything stays in SignHtlcTx with
// its invoice open. If it canceled the invoice, the recovered swap would
// never start its payment deadline and would hold the deposits until the htlc
// expiry.
func TestSignHtlcTxShutdownBeforeSigningKeepsInvoice(t *testing.T) {
	h := newHtlcSigPushTest(t)

	// First run. loopd shuts down before any signature exists.
	runCtx, shutdown := context.WithCancel(t.Context())
	defer shutdown()

	h.cfg.TxOutChecker = &shutdownTxOutChecker{
		shutdown: shutdown,
		ctxErr:   runCtx.Err,
	}

	f := h.newFSM(t, runCtx)
	require.NoError(t, f.SendEvent(runCtx, OnHtlcInitiated, nil))

	// Nothing was pushed, and the swap neither failed nor released its
	// deposits or canceled its invoice.
	require.Empty(t, h.server.pushed)
	require.Equal(t, SignHtlcTx, h.loopIn.GetState())
	require.Equal(t, SignHtlcTx, h.storedState(t))
	require.Empty(t, h.depositMgr.transitions)

	select {
	case hash := <-h.mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice %v was canceled", hash)
	default:
	}

	// Second run. The swap recovers into the monitor with its invoice
	// open and its deposits locked.
	h.cfg.TxOutChecker = nil

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	manager, err := NewManager(h.cfg, uint32(h.mockLnd.Height))
	require.NoError(t, err)
	require.NoError(t, manager.recoverLoopIns(ctx))

	h.waitForMonitor(t, ctx)
	require.Equal(t, MonitorInvoiceAndHtlcTx, h.storedState(t))

	select {
	case hash := <-h.mockLnd.FailInvoiceChannel:
		t.Fatalf("invoice %v was canceled", hash)
	default:
	}

	require.Empty(t, h.depositMgr.transitions)
	require.Equal(t, deposit.LoopingIn, h.dep.GetState())
}

// TestInitHtlcActionCancelsInvoiceOnServerError verifies that an invoice
// created before a server-side rejection is canceled immediately.
func TestInitHtlcActionCancelsInvoiceOnServerError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	loopIn := &StaticAddressLoopIn{
		Deposits: []*deposit.Deposit{{
			Value: 200_000,
			AddressParams: &script.Parameters{
				ClientPubkey: clientKey.PubKey(),
				PkScript:     []byte{0x51},
			},
		}},
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		PaymentTimeoutSeconds: DefaultPaymentTimeoutSeconds,
		ProtocolVersion:       version.ProtocolVersion_V0,
	}

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		DepositManager: &noopDepositManager{},
		WalletKit:      mockLnd.WalletKit,
		LndClient:      mockLnd.Client,
		InvoicesClient: mockLnd.LndServices.Invoices,
		Server: &initHtlcTestServer{
			loopInErr: errors.New("server rejected swap"),
		},
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	// The init step should fail and synchronously trigger deferred invoice
	// cleanup.
	event := f.InitHtlcAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.ErrorContains(t, f.LastActionError, "server rejected swap")

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, loopIn.SwapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}
}

// TestInitHtlcActionLocksDepositsForSwap checks that the deposits are locked
// and released with the swap's hash.
func TestInitHtlcActionLocksDepositsForSwap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()

	dep := &deposit.Deposit{
		Value: 200_000,
	}
	dep.Hash = chainhash.Hash{0x21}
	dep.SetState(deposit.Deposited)
	loopIn := &StaticAddressLoopIn{
		Deposits:              []*deposit.Deposit{dep},
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		PaymentTimeoutSeconds: DefaultPaymentTimeoutSeconds,
		ProtocolVersion:       version.ProtocolVersion_V0,
	}

	depositMgr := newRecordingDepositManager(dep)
	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		DepositManager: depositMgr,
		WalletKit:      mockLnd.WalletKit,
		LndClient:      mockLnd.Client,
		InvoicesClient: mockLnd.LndServices.Invoices,
		Server: &initHtlcTestServer{
			loopInErr: errors.New("server rejected swap"),
		},
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	event := f.InitHtlcAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.NotEqual(t, lntypes.Hash{}, loopIn.SwapHash)
	require.Equal(t, []lntypes.Hash{loopIn.SwapHash}, depositMgr.lockedFor)

	event = f.UnlockDepositsAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.Equal(
		t, []lntypes.Hash{loopIn.SwapHash}, depositMgr.releasedFor,
	)
	require.Equal(t, deposit.Deposited, dep.GetState())
}

// TestInitHtlcActionCancelsInvoiceOnFeeGuardFailure verifies that the early
// fee guard also cancels the pre-created invoice before returning an error.
func TestInitHtlcActionCancelsInvoiceOnFeeGuardFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	loopIn := &StaticAddressLoopIn{
		Deposits: []*deposit.Deposit{{
			Value: 200_000,
			AddressParams: &script.Parameters{
				ClientPubkey: clientKey.PubKey(),
				PkScript:     []byte{0x51},
				Expiry:       2_000,
			},
		}},
		InitiationHeight:      uint32(mockLnd.Height),
		InitiationTime:        time.Now(),
		PaymentTimeoutSeconds: DefaultPaymentTimeoutSeconds,
		ProtocolVersion:       version.ProtocolVersion_V0,
	}

	response := testStaticAddressLoopInResponse(
		serverKey.PubKey().SerializeCompressed(), 1,
	)
	response.StandardHtlcInfo.FeeRate = 1_000_000

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		DepositManager: &noopDepositManager{},
		WalletKit:      mockLnd.WalletKit,
		LndClient:      mockLnd.Client,
		InvoicesClient: mockLnd.LndServices.Invoices,
		Server: &initHtlcTestServer{
			loopInResp: response,
		},
		ValidateLoopInContract: func(int32, int32) error {
			return nil
		},
		MaxStaticAddrHtlcFeePercentage:       0,
		MaxStaticAddrHtlcBackupFeePercentage: 1,
	}

	f, err := NewFSM(ctx, loopIn, cfg, false)
	require.NoError(t, err)

	// The fee guard runs before persistence, so the deferred cleanup must
	// cancel the invoice on this error path as well.
	event := f.InitHtlcAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.ErrorIs(t, f.LastActionError, ErrFeeTooHigh)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, loopIn.SwapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}
}

// TestInitHtlcActionRejectsActualHtlcExpiry verifies that a longer server
// contract is rejected even when the deposit passed the assumed expiry check.
func TestInitHtlcActionRejectsActualHtlcExpiry(t *testing.T) {
	mockLnd := test.NewMockLnd()
	_, clientKey := test.CreateKey(40)
	_, serverKey := test.CreateKey(41)
	response := testStaticAddressLoopInResponse(serverKey.SerializeCompressed(), 1)
	response.HtlcExpiry = mockLnd.Height + 1_100
	server := &initHtlcTestServer{loopInResp: response}
	dep := &deposit.Deposit{
		Hash:               chainhash.Hash{42},
		Value:              500_000,
		ConfirmationHeight: int64(mockLnd.Height) - 200,
		AddressParams: &script.Parameters{
			ClientPubkey: clientKey,
			PkScript:     []byte{0x51, 0x20, 0x01},
			Expiry:       1_250,
		},
	}
	loopIn := &StaticAddressLoopIn{
		Deposits:         []*deposit.Deposit{dep},
		DepositOutpoints: []string{dep.String()},
		SelectedAmount:   dep.Value,
		InitiationHeight: uint32(mockLnd.Height),
		InitiationTime:   time.Now(),
	}
	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		loopIn:       loopIn,
		cfg: &Config{
			Server:                 server,
			DepositManager:         &noopDepositManager{},
			LndClient:              mockLnd.Client,
			InvoicesClient:         mockLnd.LndServices.Invoices,
			WalletKit:              mockLnd.WalletKit,
			ChainParams:            mockLnd.ChainParams,
			Store:                  &mockStore{},
			ValidateLoopInContract: testValidateLoopInContract,
		},
	}
	require.True(t, IsSwappable(uint32(dep.GetConfirmationHeight()),
		loopIn.InitiationHeight, dep.AddressParams.Expiry))
	require.Equal(t, fsm.OnError, f.InitHtlcAction(t.Context(), nil))
	require.ErrorContains(t, f.LastActionError, "before htlc expiry")
	require.Zero(t, loopIn.HtlcCltvExpiry)
	require.Len(t, server.pushedSigs, 1)
	require.Equal(t, loopIn.SwapHash[:], server.pushedSigs[0].SwapHash)
	require.Nil(t, server.pushedSigs[0].StandardHtlcInfo)
	require.Nil(t, server.pushedSigs[0].HighFeeHtlcInfo)
	require.Nil(t, server.pushedSigs[0].ExtremeFeeHtlcInfo)
	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, loopIn.SwapHash, hash)
	default:
		t.Fatal("rejected contract left its invoice payable")
	}
}

// TestUnlockDepositsActionCancelsInvoice verifies that stored swaps that enter
// the generic error unlock path also clean up their swap invoice.
func TestUnlockDepositsActionCancelsInvoice(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	dep := &deposit.Deposit{
		Value: 200_000,
	}
	swapHash := lntypes.Hash{0x44, 0x55}
	depositMgr := newRecordingDepositManager(dep)

	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			DepositManager: depositMgr,
			InvoicesClient: mockLnd.LndServices.Invoices,
		},
		loopIn: &StaticAddressLoopIn{
			SwapHash:    swapHash,
			SwapInvoice: "lnbc1test",
			Deposits:    []*deposit.Deposit{dep},
		},
	}

	event := f.UnlockDepositsAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.NoError(t, f.LastActionError)

	select {
	case hash := <-mockLnd.FailInvoiceChannel:
		require.Equal(t, swapHash, hash)

	case <-ctx.Done():
		t.Fatalf("invoice was not canceled: %v", ctx.Err())
	}

	require.Len(t, depositMgr.transitions, 1)
	require.Equal(t, []*deposit.Deposit{dep}, depositMgr.transitions[0].deposits)
	require.Equal(t, fsm.OnError, depositMgr.transitions[0].event)
	require.Equal(t, deposit.Deposited, depositMgr.transitions[0].state)
}

// TestUnlockDepositsActionReportsTransitionError ensures the unlock path
// preserves the real deposit transition failure for callers that need to log it.
func TestUnlockDepositsActionReportsTransitionError(t *testing.T) {
	dep := &deposit.Deposit{
		Value: 200_000,
	}
	depositMgr := newRecordingDepositManager(dep)
	depositMgr.err = errors.New("transition failed")
	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			DepositManager: depositMgr,
		},
		loopIn: &StaticAddressLoopIn{
			Deposits: []*deposit.Deposit{dep},
		},
	}

	event := f.UnlockDepositsAction(t.Context(), nil)
	require.Equal(t, fsm.OnError, event)
	require.ErrorContains(
		t, f.LastActionError, "unable to unlock deposits",
	)
	require.ErrorContains(t, f.LastActionError, "transition failed")
}

// mockAddressManager is a minimal AddressManager implementation used by the
// test FSM setup.
type mockAddressManager struct {
	params         *script.Parameters
	getParamsErr   error
	getParamsCalls atomic.Int32
	spentPkScripts [][]byte
}

// GetStaticAddressParameters returns the configured address parameters.
func (m *mockAddressManager) GetStaticAddressParameters(_ context.Context) (
	*script.Parameters, error) {

	m.getParamsCalls.Add(1)
	if m.getParamsErr != nil {
		return nil, m.getParamsErr
	}

	return m.params, nil
}

// PrepareChangeAddress returns configured parameters for tests that need change.
func (m *mockAddressManager) PrepareChangeAddress(_ context.Context,
	spentPkScripts [][]byte) (*address.AddressParameters, error) {

	m.spentPkScripts = spentPkScripts

	return m.params, nil
}

// ActivateChangeAddress supplies the ID needed to persist prepared change.
func (m *mockAddressManager) ActivateChangeAddress(_ context.Context,
	params *address.AddressParameters) error {

	if params.ID == 0 {
		params.ID = 1
	}

	return nil
}

// noopDepositManager is a stub DepositManager used to satisfy FSM config.
type noopDepositManager struct {
	deposits             []*deposit.Deposit
	depositsForOutpoints func([]string, bool)
	depositErr           error
	ensureFreshErr       error
}

// EnsureDepositsFresh implements DepositManager with a no-op.
func (n *noopDepositManager) EnsureDepositsFresh(context.Context) error {
	return n.ensureFreshErr
}

// GetAllDeposits implements DepositManager with a no-op.
func (n *noopDepositManager) GetAllDeposits(_ context.Context) (
	[]*deposit.Deposit, error) {

	return nil, nil
}

// AllStringOutpointsActiveDeposits implements DepositManager with a no-op.
func (n *noopDepositManager) AllStringOutpointsActiveDeposits(
	_ []string, _ fsm.StateType) ([]*deposit.Deposit, bool) {

	return nil, false
}

// TransitionDeposits implements DepositManager with a no-op.
func (n *noopDepositManager) TransitionDeposits(context.Context,
	[]*deposit.Deposit, fsm.EventType, fsm.StateType) error {

	return nil
}

// LockDepositsForSwap implements DepositManager with a no-op.
func (n *noopDepositManager) LockDepositsForSwap(context.Context,
	[]*deposit.Deposit, lntypes.Hash) error {

	return nil
}

// ReleaseDepositsForSwap implements DepositManager with a no-op.
func (n *noopDepositManager) ReleaseDepositsForSwap(context.Context,
	[]*deposit.Deposit, lntypes.Hash) error {

	return nil
}

func (n *noopDepositManager) RestoreLoopInClaim(context.Context,
	[]*deposit.Deposit, lntypes.Hash) error {

	return nil
}

func (n *noopDepositManager) GetLoopInClaim(wire.OutPoint) (lntypes.Hash, bool) {
	return lntypes.Hash{}, false
}

func (n *noopDepositManager) ClearLoopInClaim(wire.OutPoint) {}

// DepositsForOutpoints implements DepositManager with a no-op.
func (n *noopDepositManager) DepositsForOutpoints(_ context.Context,
	outpoints []string, ignoreUnknown bool) ([]*deposit.Deposit, error) {

	if n.depositsForOutpoints != nil {
		n.depositsForOutpoints(outpoints, ignoreUnknown)
	}

	return n.deposits, n.depositErr
}

// GetActiveDepositsInState implements DepositManager with a no-op.
func (n *noopDepositManager) GetActiveDepositsInState(fsm.StateType) (
	[]*deposit.Deposit, error) {

	return nil, nil
}

type depositTransition struct {
	deposits []*deposit.Deposit
	event    fsm.EventType
	state    fsm.StateType
}

// recordingDepositManager records deposit transitions. Like the real deposit
// manager, it owns its deposit objects: a transition looks the deposits up by
// outpoint and updates the manager's own objects, not the ones passed in, and
// DepositsForOutpoints returns copies, like a store read.
type recordingDepositManager struct {
	noopDepositManager

	// active holds the manager's own deposit objects by outpoint.
	active map[wire.OutPoint]*deposit.Deposit
	claims map[wire.OutPoint]lntypes.Hash

	err         error
	errs        []error
	transition  func([]*deposit.Deposit, fsm.EventType, fsm.StateType) error
	transitions []depositTransition

	transitionChan chan depositTransition
	events         []fsm.EventType
	states         []fsm.StateType

	// lockedFor and releasedFor record the swap hashes passed in.
	lockedFor   []lntypes.Hash
	releasedFor []lntypes.Hash
}

// newRecordingDepositManager returns a recordingDepositManager that owns the
// given deposit objects.
func newRecordingDepositManager(
	deposits ...*deposit.Deposit) *recordingDepositManager {

	active := make(map[wire.OutPoint]*deposit.Deposit, len(deposits))
	for _, d := range deposits {
		active[d.OutPoint] = d
	}

	return &recordingDepositManager{active: active}
}

// GetLoopInClaim returns a test's explicitly assigned owner.
func (r *recordingDepositManager) GetLoopInClaim(outpoint wire.OutPoint) (lntypes.Hash, bool) {
	owner, ok := r.claims[outpoint]
	return owner, ok
}

// TransitionDeposits records the transition and returns the configured error.
// Like the real manager, it applies the transition to its own deposit objects
// with the outpoints of the given deposits.
func (r *recordingDepositManager) TransitionDeposits(_ context.Context,
	deposits []*deposit.Deposit, event fsm.EventType,
	state fsm.StateType) error {

	transition := depositTransition{
		deposits: deposits,
		event:    event,
		state:    state,
	}

	r.transitions = append(r.transitions, transition)
	r.events = append(r.events, event)
	r.states = append(r.states, state)

	if r.transitionChan != nil {
		r.transitionChan <- transition
	}

	activeDeposits := make([]*deposit.Deposit, 0, len(deposits))
	for i, d := range deposits {
		if d == nil {
			return fmt.Errorf("nil deposit at index %d", i)
		}

		activeDeposit, ok := r.active[d.OutPoint]
		if !ok {
			return fmt.Errorf("deposit %v not found in active "+
				"deposits", d.OutPoint)
		}

		activeDeposits = append(activeDeposits, activeDeposit)
	}

	switch {
	case r.transition != nil:
		err := r.transition(activeDeposits, event, state)
		if err != nil {
			return err
		}

	case len(r.errs) > 0:
		err := r.errs[0]
		r.errs = r.errs[1:]
		if err != nil {
			return err
		}

	case r.err != nil:
		return r.err
	}

	for _, d := range activeDeposits {
		d.SetState(state)
	}

	return nil
}

// LockDepositsForSwap records the swap hash and the transition to LoopingIn.
func (r *recordingDepositManager) LockDepositsForSwap(ctx context.Context,
	deposits []*deposit.Deposit, swapHash lntypes.Hash) error {

	r.lockedFor = append(r.lockedFor, swapHash)

	err := r.TransitionDeposits(
		ctx, deposits, deposit.OnLoopInInitiated, deposit.LoopingIn,
	)
	if err != nil {
		return err
	}

	for _, d := range deposits {
		if active, ok := r.active[d.OutPoint]; ok {
			hash := swapHash
			active.SwapHash = &hash
		}
	}

	return nil
}

// ReleaseDepositsForSwap records the swap hash and the transition to
// Deposited. Like the real manager, it leaves deposits recorded for another
// swap alone.
func (r *recordingDepositManager) ReleaseDepositsForSwap(ctx context.Context,
	deposits []*deposit.Deposit, swapHash lntypes.Hash) error {

	r.releasedFor = append(r.releasedFor, swapHash)

	owned := make([]*deposit.Deposit, 0, len(deposits))
	for _, d := range deposits {
		active, ok := r.active[d.OutPoint]
		if ok && active.SwapHash != nil &&
			*active.SwapHash != swapHash {

			continue
		}
		owned = append(owned, d)
	}
	if len(owned) == 0 {
		return nil
	}

	return r.TransitionDeposits(
		ctx, owned, fsm.OnError, deposit.Deposited,
	)
}

// DepositsForOutpoints returns copies of the manager's own deposit objects,
// like the real manager, which reads the deposits from the store.
func (r *recordingDepositManager) DepositsForOutpoints(_ context.Context,
	outpoints []string, ignoreUnknown bool) ([]*deposit.Deposit, error) {

	if r.depositsForOutpoints != nil {
		r.depositsForOutpoints(outpoints, ignoreUnknown)
	}

	deposits := make([]*deposit.Deposit, 0, len(outpoints))
	for _, outpoint := range outpoints {
		op, err := wire.NewOutPointFromString(outpoint)
		if err != nil {
			return nil, err
		}

		d, ok := r.active[*op]
		if !ok {
			if ignoreUnknown {
				continue
			}

			return nil, deposit.ErrDepositNotFound
		}

		storeCopy := &deposit.Deposit{
			OutPoint:           d.OutPoint,
			ID:                 d.ID,
			Value:              d.Value,
			ConfirmationHeight: d.GetConfirmationHeight(),
		}
		storeCopy.SetState(d.GetState())

		deposits = append(deposits, storeCopy)
	}

	return deposits, nil
}

type recordingRiskStore struct {
	*mockStore

	decisions chan ConfirmationRiskDecision
}

// RecordStaticAddressRiskDecision records a risk decision in the mock store.
func (s *recordingRiskStore) RecordStaticAddressRiskDecision(
	_ context.Context, swapHash lntypes.Hash,
	decision ConfirmationRiskDecision) error {

	loopIn, ok := s.loopIns[swapHash]
	if !ok {
		return ErrLoopInNotFound
	}

	loopIn.ConfirmationRiskDecision = decision
	loopIn.ConfirmationRiskDecisionTime = time.Now()

	select {
	case s.decisions <- decision:
	default:
	}

	return nil
}

// mockNotificationManager allows tests to push server notifications directly to
// monitor actions.
type mockNotificationManager struct {
	riskAccepted chan *swapserverrpc.ServerStaticLoopInRiskAcceptedNotification
	riskRejected chan *swapserverrpc.ServerStaticLoopInRiskRejectedNotification
}

type silentBlockChainNotifier struct {
	lndclient.ChainNotifierClient
}

// RegisterBlockEpochNtfn implements ChainNotifierClient without delivering an
// initial block. Tests use it to assert current-height recovery behavior without
// relying on a block notification.
func (s *silentBlockChainNotifier) RegisterBlockEpochNtfn(context.Context) (
	chan int32, chan error, error) {

	return make(chan int32), make(chan error), nil
}

// SubscribeStaticLoopInSweepRequests implements NotificationManager.
func (m *mockNotificationManager) SubscribeStaticLoopInSweepRequests(
	context.Context) <-chan *swapserverrpc.ServerStaticLoopInSweepNotification {

	return make(chan *swapserverrpc.ServerStaticLoopInSweepNotification)
}

// SubscribeStaticLoopInRiskAccepted implements NotificationManager.
func (m *mockNotificationManager) SubscribeStaticLoopInRiskAccepted(
	context.Context, lntypes.Hash,
) <-chan *swapserverrpc.ServerStaticLoopInRiskAcceptedNotification {

	return m.riskAccepted
}

// SubscribeStaticLoopInRiskRejected implements NotificationManager.
func (m *mockNotificationManager) SubscribeStaticLoopInRiskRejected(
	context.Context, lntypes.Hash,
) <-chan *swapserverrpc.ServerStaticLoopInRiskRejectedNotification {

	return m.riskRejected
}

type recordingTxOutChecker struct {
	outpoints [][]wire.OutPoint
	txOuts    map[wire.OutPoint]*wire.TxOut
	err       error

	// htlcSpent is what SpentByTxPayingTo returns.
	htlcSpent bool

	// confirmedConflict supplies positive evidence that the HTLC cannot confirm.
	confirmedConflict bool

	// spendOutpoints, spendPkScripts and spendStartHeights record what
	// SpentByTxPayingTo was asked about.
	spendOutpoints    [][]wire.OutPoint
	spendPkScripts    [][]byte
	spendStartHeights []int32

	// spendingTxs is what ConfirmedSpendingTx returns per outpoint.
	spendingTxs map[wire.OutPoint]*wire.MsgTx

	// spendingTxOutpoints and spendingTxStartHeights record what
	// ConfirmedSpendingTx was asked about.
	spendingTxOutpoints    []wire.OutPoint
	spendingTxStartHeights []int32
}

// GetTxOuts records the request and returns the configured available outputs.
func (r *recordingTxOutChecker) GetTxOuts(_ context.Context,
	outpoints []wire.OutPoint) (map[wire.OutPoint]*wire.TxOut, error) {

	r.outpoints = append(
		r.outpoints, append([]wire.OutPoint(nil), outpoints...),
	)
	if r.err != nil {
		return nil, r.err
	}

	return r.txOuts, nil
}

// CheckDepositSpend returns the available outputs and confirmed conflict proof.
func (r *recordingTxOutChecker) CheckDepositSpend(ctx context.Context,
	outpoints []wire.OutPoint, _ []byte, _ []*wire.MsgTx) (
	map[wire.OutPoint]*wire.TxOut, bool, error) {

	outputs, err := r.GetTxOuts(ctx, outpoints)
	return outputs, r.confirmedConflict, err
}

// SpentByTxPayingTo records the outpoints, pkScript and start height and
// returns the configured result.
func (r *recordingTxOutChecker) SpentByTxPayingTo(_ context.Context,
	outpoints []wire.OutPoint, pkScript []byte,
	startHeight int32) (bool, error) {

	r.spendOutpoints = append(
		r.spendOutpoints, append([]wire.OutPoint(nil), outpoints...),
	)
	r.spendPkScripts = append(r.spendPkScripts, pkScript)
	r.spendStartHeights = append(r.spendStartHeights, startHeight)
	if r.err != nil {
		return false, r.err
	}

	return r.htlcSpent, nil
}

// ConfirmedSpendingTx records the outpoint and start height and returns the
// configured spending tx, or an error if the context is done.
func (r *recordingTxOutChecker) ConfirmedSpendingTx(ctx context.Context,
	outpoint wire.OutPoint, startHeight int32) (*wire.MsgTx, error) {

	r.spendingTxOutpoints = append(r.spendingTxOutpoints, outpoint)
	r.spendingTxStartHeights = append(
		r.spendingTxStartHeights, startHeight,
	)
	if r.err != nil {
		return nil, r.err
	}

	// Like the lnd RPC, fail on a done context.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return r.spendingTxs[outpoint], nil
}

// unspentDepositChecker supplies a positive UTXO result for every selected
// deposit in tests whose expected outcome releases unfunded inputs.
func unspentDepositChecker(deposits []*deposit.Deposit) *recordingTxOutChecker {
	outputs := make(map[wire.OutPoint]*wire.TxOut, len(deposits))
	for _, d := range deposits {
		outputs[d.OutPoint] = wire.NewTxOut(int64(d.Value), []byte{0x51})
	}

	return &recordingTxOutChecker{txOuts: outputs}
}

// initHtlcTestServer lets InitHtlcAction tests inject a deterministic server
// response without standing up the full gRPC client.
type initHtlcTestServer struct {
	swapserverrpc.StaticAddressServerClient

	loopInResp *swapserverrpc.ServerStaticAddressLoopInResponse
	loopInErr  error
	pushedSigs []*swapserverrpc.PushStaticAddressHtlcSigsRequest
}

// ServerStaticAddressLoopIn returns the canned response configured by the test.
func (s *initHtlcTestServer) ServerStaticAddressLoopIn(context.Context,
	*swapserverrpc.ServerStaticAddressLoopInRequest, ...grpc.CallOption,
) (*swapserverrpc.ServerStaticAddressLoopInResponse, error) {

	return s.loopInResp, s.loopInErr
}

// PushStaticAddressHtlcSigs records abandonment requests from error paths.
func (s *initHtlcTestServer) PushStaticAddressHtlcSigs(_ context.Context,
	req *swapserverrpc.PushStaticAddressHtlcSigsRequest, _ ...grpc.CallOption,
) (*swapserverrpc.PushStaticAddressHtlcSigsResponse, error) {

	s.pushedSigs = append(s.pushedSigs, req)

	return &swapserverrpc.PushStaticAddressHtlcSigsResponse{}, nil
}

// TestLegacyConfirmationFallbackKeepsLiveDeposits verifies that refreshing the
// confirmation heights for the legacy fallback reads fresh store copies but
// keeps the loop-in's own deposit objects. The deposit state machines update
// those objects; replacing them with copies made later state checks fail
// forever.
func TestLegacyConfirmationFallbackKeepsLiveDeposits(t *testing.T) {
	outpoint := wire.OutPoint{
		Hash:  chainhash.Hash{15},
		Index: 0,
	}
	live := &deposit.Deposit{OutPoint: outpoint}
	live.SetState(deposit.LoopingIn)
	storeCopy := &deposit.Deposit{
		OutPoint:           outpoint,
		ConfirmationHeight: 10,
	}
	storeCopy.SetState(deposit.LoopingIn)

	f := &FSM{
		cfg: &Config{
			DepositManager: &noopDepositManager{
				deposits: []*deposit.Deposit{storeCopy},
			},
		},
		loopIn: &StaticAddressLoopIn{
			DepositOutpoints: []string{outpoint.String()},
			Deposits:         []*deposit.Deposit{live},
		},
	}

	// The fresh copy is confirmed deeply enough.
	reached := f.shouldStartLegacyConfirmationFallback(
		t.Context(), int32(10+deposit.MinConfs),
	)
	require.True(t, reached)

	// The loop-in still refers to the live deposit object.
	require.Len(t, f.loopIn.Deposits, 1)
	require.Same(t, live, f.loopIn.Deposits[0])
}

// TestMonitorInvoiceAndHtlcTxSweepsTimeoutAfterLegacyRefresh verifies that an
// unpaid HTLC still moves to the timeout sweep after the legacy confirmation
// fallback reloaded the selected deposits. The deposit manager transitions its
// own deposit objects, so the monitor only sees the transition if the loop-in
// kept them instead of the reloaded copies.
func TestMonitorInvoiceAndHtlcTxSweepsTimeoutAfterLegacyRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	mockLnd := test.NewMockLnd()
	swapHash := lntypes.Hash{29, 30, 31}
	mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  swapHash,
		State: invoices.ContractOpen,
	})

	f, depositMgr := newInvoiceMonitorTestFSM(
		t, ctx, mockLnd, swapHash, ConfirmationRiskDecisionNone,
		mockLnd.LndServices.Invoices,
	)
	f.loopIn.HtlcCltvExpiry = mockLnd.Height
	f.loopIn.PaymentTimeoutSeconds = 1

	// The selected deposit is confirmed deeply enough for the legacy
	// fallback, which reloads it and starts the payment deadline.
	liveDeposit := f.loopIn.Deposits[0]
	liveDeposit.SetState(deposit.LoopingIn)
	confirmationHeight := int64(mockLnd.Height) - deposit.MinConfs + 1
	liveDeposit.ConfirmationHeight = confirmationHeight
	f.loopIn.DepositOutpoints = []string{liveDeposit.OutPoint.String()}

	htlcConf := htlcConfirmation(t, f)

	reloaded := make(chan struct{}, 1)
	depositMgr.depositsForOutpoints = func([]string, bool) {
		select {
		case reloaded <- struct{}{}:

		default:
		}
	}

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(ctx, nil)
	}()

	select {
	case <-mockLnd.SingleInvoiceSubcribeChannel:

	case <-ctx.Done():
		t.Fatalf("invoice subscription not registered: %v", ctx.Err())
	}

	var confRegistration *test.ConfRegistration
	select {
	case confRegistration = <-mockLnd.RegisterConfChannel:

	case <-ctx.Done():
		t.Fatalf("htlc conf registration not received: %v", ctx.Err())
	}

	select {
	case <-reloaded:

	case <-ctx.Done():
		t.Fatalf("deposits were not reloaded: %v", ctx.Err())
	}

	// The HTLC confirms and the payment deadline passes without payment,
	// which locks the deposits for the timeout sweep.
	confRegistration.ConfChan <- htlcConf

	select {
	case transition := <-depositMgr.transitionChan:
		require.Equal(t, deposit.SweepHtlcTimeout, transition.state)

	case <-ctx.Done():
		t.Fatalf("deposits were not locked for timeout sweeping: %v",
			ctx.Err())
	}

	// Once the HTLC times out, the swap sweeps it back.
	require.NoError(t, mockLnd.NotifyHeight(mockLnd.Height+1))

	select {
	case event := <-resultChan:
		require.Equal(t, OnSweepHtlcTimeout, event)

	case <-ctx.Done():
		t.Fatalf("monitor action did not exit: %v", ctx.Err())
	}

	require.Same(t, liveDeposit, f.loopIn.Deposits[0])
	require.True(t, liveDeposit.IsInState(deposit.SweepHtlcTimeout))
}

// TestInitHtlcActionValidatesSwapFee verifies that invalid quotes cannot
// create invoices and that valid fees retain the exact invoice amount.
func TestInitHtlcActionValidatesSwapFee(t *testing.T) {
	t.Parallel()

	const depositAmount = btcutil.Amount(10_000)
	tests := []struct {
		name           string
		fee            btcutil.Amount
		selectedAmount btcutil.Amount
		valid          bool
	}{
		{name: "negative", fee: -1},
		{name: "minimum integer", fee: math.MinInt64},
		{name: "wrapped one sat invoice", fee: math.MinInt64 + 9_999},
		{name: "equal to amount", fee: depositAmount},
		{name: "above amount", fee: depositAmount + 1},
		{name: "maximum integer", fee: math.MaxInt64},
		{
			name:           "equal to partial swap amount",
			fee:            5_000,
			selectedAmount: 5_000,
		},
		{name: "zero fee", fee: 0, valid: true},
		{name: "positive fee", fee: 1_000, valid: true},
		{
			name:  "one sat remaining",
			fee:   depositAmount - 1,
			valid: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mockLnd := test.NewMockLnd()
			_, serverKey := test.CreateKey(21)
			server := &mockStaticAddressServer{
				response: testStaticAddressLoopInResponse(
					serverKey.SerializeCompressed(), 1,
				),
			}
			_, clientKey := test.CreateKey(22)
			dep := &deposit.Deposit{
				Value: depositAmount,
				AddressParams: &script.Parameters{
					ClientPubkey: clientKey,
					PkScript:     []byte{0x51},
					Expiry:       2_000,
				},
			}
			addTestFundingTransactions(mockLnd, dep)
			manager := newRecordingDepositManager(dep)
			loopIn := &StaticAddressLoopIn{
				Deposits: []*deposit.Deposit{dep},
				DepositOutpoints: []string{
					dep.OutPoint.String(),
				},
				SelectedAmount:   tc.selectedAmount,
				QuotedSwapFee:    tc.fee,
				InitiationHeight: uint32(mockLnd.Height),
				InitiationTime:   time.Now(),
			}
			f := &FSM{
				StateMachine: &fsm.StateMachine{},
				cfg: &Config{
					InvoicesClient: mockLnd.LndServices.Invoices,
					Server:         server,
					DepositManager: manager,
					LndClient:      mockLnd.Client,
					WalletKit:      mockLnd.WalletKit,
					ChainParams:    mockLnd.ChainParams,
					Store:          &mockStore{},

					MaxStaticAddrHtlcFeePercentage:       1,
					MaxStaticAddrHtlcBackupFeePercentage: 1,
				},
				loopIn: loopIn,
			}

			f.cfg.ValidateLoopInContract = testValidateLoopInContract

			event := f.InitHtlcAction(t.Context(), nil)
			if !tc.valid {
				require.Equal(t, fsm.OnError, event)
				require.ErrorIs(
					t, f.LastActionError, ErrInvalidSwapFee,
				)
				require.Empty(t, mockLnd.Invoices)
				require.Empty(t, loopIn.SwapInvoice)
				require.Nil(t, server.request)

				// The init error path releases the deposits.
				states := f.LoopInStatesV0()
				require.Equal(t, UnlockDeposits,
					states[InitHtlcTx].Transitions[event])
				states[UnlockDeposits].Action(t.Context(), nil)
				require.Equal(
					t, deposit.Deposited, dep.GetState(),
				)
				return
			}

			require.Equal(t, OnHtlcInitiated, event)
			require.NoError(t, f.LastActionError)
			require.NotNil(t, server.request)
			invoice, err := zpay32.Decode(
				server.request.SwapInvoice, mockLnd.ChainParams,
			)
			require.NoError(t, err)
			require.NotNil(t, invoice.MilliSat)
			require.Equal(t, lnwire.NewMSatFromSatoshis(
				depositAmount-tc.fee,
			), *invoice.MilliSat)
		})
	}
}

// TestInitHtlcActionRejectsInvalidSigningInfo verifies that malformed responses
// abort the swap, cancel its invoice and release deposits instead of panicking.
func TestInitHtlcActionRejectsInvalidSigningInfo(t *testing.T) {
	t.Parallel()

	const missingInfo = "server response is missing htlc signing info"
	for _, tc := range []struct {
		name    string
		wantErr string
	}{
		{"standard", missingInfo},
		{"high fee", missingInfo},
		{"extreme fee", missingInfo},
		{"all", missingInfo},
		{"response", missingInfo},
		{
			"standard nonces",
			"invalid standard htlc nonce count: got 0, want 1",
		},
		{
			"high fee nonces",
			"invalid high fee htlc nonce count: got 0, want 1",
		},
		{
			"extreme fee nonces",
			"invalid extreme fee htlc nonce count: got 0, want 1",
		},
		{
			"extra standard nonce",
			"invalid standard htlc nonce count: got 2, want 1",
		},
		{
			"extra high fee nonce",
			"invalid high fee htlc nonce count: got 2, want 1",
		},
		{
			"extra extreme fee nonce",
			"invalid extreme fee htlc nonce count: got 2, want 1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mockLnd := test.NewMockLnd()
			_, serverKey := test.CreateKey(21)
			response := testStaticAddressLoopInResponse(
				serverKey.SerializeCompressed(), 1,
			)
			invalidInfo := &swapserverrpc.ServerHtlcSigningInfo{}
			if strings.HasPrefix(tc.name, "extra ") {
				invalidInfo.Nonces = [][]byte{
					make([]byte, musig2.PubNonceSize),
					make([]byte, musig2.PubNonceSize),
				}
			}
			switch tc.name {
			case "standard nonces", "extra standard nonce":
				response.StandardHtlcInfo = invalidInfo
			case "high fee nonces", "extra high fee nonce":
				response.HighFeeHtlcInfo = invalidInfo
			case "extreme fee nonces", "extra extreme fee nonce":
				response.ExtremeFeeHtlcInfo = invalidInfo
			case "standard":
				response.StandardHtlcInfo = nil
			case "high fee":
				response.HighFeeHtlcInfo = nil
			case "extreme fee":
				response.ExtremeFeeHtlcInfo = nil
			case "all":
				response.StandardHtlcInfo = nil
				response.HighFeeHtlcInfo = nil
				response.ExtremeFeeHtlcInfo = nil
			case "response":
				response = nil
			}
			server := &initHtlcTestServer{loopInResp: response}
			_, clientKey := test.CreateKey(22)
			dep := &deposit.Deposit{
				Value: 500_000,
				AddressParams: &script.Parameters{
					ClientPubkey: clientKey,
					PkScript:     []byte{0x51},
					Expiry:       2_000,
				},
			}
			addTestFundingTransactions(mockLnd, dep)
			manager := newRecordingDepositManager(dep)
			loopIn := &StaticAddressLoopIn{
				Deposits: []*deposit.Deposit{dep},
				DepositOutpoints: []string{
					dep.OutPoint.String(),
				},
				QuotedSwapFee:    1_000,
				InitiationHeight: uint32(mockLnd.Height),
			}
			f := &FSM{
				StateMachine: &fsm.StateMachine{},
				loopIn:       loopIn,
				cfg: &Config{
					Server:         server,
					Store:          &mockStore{},
					DepositManager: manager,
					LndClient:      mockLnd.Client,
					WalletKit:      mockLnd.WalletKit,
					ChainParams:    mockLnd.ChainParams,
				},
			}
			f.cfg.InvoicesClient = mockLnd.LndServices.Invoices
			f.cfg.ValidateLoopInContract = testValidateLoopInContract

			var event fsm.EventType
			require.NotPanics(t, func() {
				event = f.InitHtlcAction(t.Context(), nil)
			})
			require.Equal(t, fsm.OnError, event)
			require.EqualError(t, f.LastActionError, tc.wantErr)

			// Only an empty abandonment request is sent to the server.
			require.Len(t, server.pushedSigs, 1)
			require.Equal(t,
				&swapserverrpc.PushStaticAddressHtlcSigsRequest{
					SwapHash: loopIn.SwapHash[:],
				}, server.pushedSigs[0])

			// Invoice cancellation happens before the action returns.
			require.NotEmpty(t, loopIn.SwapInvoice)
			select {
			case hash := <-mockLnd.FailInvoiceChannel:
				require.Equal(t, loopIn.SwapHash, hash)
			default:
				t.Fatal("swap invoice was not canceled")
			}

			states := f.LoopInStatesV0()
			require.Equal(t, UnlockDeposits,
				states[InitHtlcTx].Transitions[event])
			states[UnlockDeposits].Action(t.Context(), nil)
			require.Equal(t, deposit.Deposited, dep.GetState())
		})
	}
}

// timeoutSweepConfNotifier is a chain notifier that reports an error on its
// first confirmation subscriptions and confirms the transaction afterwards.
type timeoutSweepConfNotifier struct {
	lndclient.ChainNotifierClient

	mu sync.Mutex

	// regErrs is the number of registrations that fail.
	regErrs int

	// subErrs is the number of subscriptions that report an error.
	subErrs int

	// txids are the transactions registered for.
	txids []chainhash.Hash
}

// RegisterConfirmationsNtfn fails, hands out a subscription that reports an
// error, or hands out one that confirms.
func (n *timeoutSweepConfNotifier) RegisterConfirmationsNtfn(
	_ context.Context, txid *chainhash.Hash, _ []byte, numConfs,
	_ int32, _ ...lndclient.NotifierOption) (
	chan *chainntnfs.TxConfirmation, chan error, error) {

	n.mu.Lock()
	defer n.mu.Unlock()

	n.txids = append(n.txids, *txid)

	if n.regErrs > 0 {
		n.regErrs--

		return nil, nil, errors.New("notifier unavailable")
	}

	confChan := make(chan *chainntnfs.TxConfirmation, 1)
	errChan := make(chan error, 1)
	if n.subErrs > 0 {
		n.subErrs--
		errChan <- errors.New("notifier stream closed")

		return confChan, errChan, nil
	}

	confChan <- &chainntnfs.TxConfirmation{
		BlockHeight: 100 + uint32(numConfs),
	}

	return confChan, errChan, nil
}

// TestMonitorHtlcTimeoutSweepActionRetriesNotifierError verifies that a chain
// notifier error while the published timeout sweep waits for its confirmation
// doesn't fail the swap. The action registers again after a delay, and the
// confirmation that follows still finalizes the deposits.
func TestMonitorHtlcTimeoutSweepActionRetriesNotifierError(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		regErrs int
		subErrs int
	}{
		{
			name:    "registration error",
			regErrs: 1,
		},
		{
			name:    "stream error",
			subErrs: 1,
		},
		{
			name:    "both, twice",
			regErrs: 2,
			subErrs: 2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(
				t.Context(), testTimeout,
			)
			defer cancel()

			mockLnd := test.NewMockLnd()
			sweepAddr, err := mockLnd.WalletKit.NextAddr(
				ctx, "", 0, false,
			)
			require.NoError(t, err)

			notifier := &timeoutSweepConfNotifier{
				regErrs: tc.regErrs,
				subErrs: tc.subErrs,
			}
			ticks := make(chan time.Duration, 1)
			testClock := clock.NewTestClockWithTickSignal(
				time.Unix(1, 0), ticks,
			)
			depositManager := &recordingDepositManager{}
			sweepTxHash := chainhash.Hash{1}

			f := &FSM{
				StateMachine: &fsm.StateMachine{},
				cfg: &Config{
					ChainNotifier:  notifier,
					Clock:          testClock,
					DepositManager: depositManager,
				},
				loopIn: &StaticAddressLoopIn{
					HtlcTimeoutSweepAddress: sweepAddr,
					HtlcTimeoutSweepTxHash:  &sweepTxHash,
				},
			}

			resultChan := make(chan fsm.EventType, 1)
			go func() {
				resultChan <- f.MonitorHtlcTimeoutSweepAction(
					ctx, nil,
				)
			}()

			// Every failure starts a retry delay and doesn't end
			// the action.
			failures := tc.regErrs + tc.subErrs
			for range failures {
				select {
				case delay := <-ticks:
					require.Equal(
						t, confWatchRetryDelay, delay,
					)

				case event := <-resultChan:
					t.Fatalf("action returned %v", event)

				case <-ctx.Done():
					t.Fatal("no retry delay started")
				}

				now := testClock.Now()
				testClock.SetTime(now.Add(confWatchRetryDelay))
			}

			select {
			case event := <-resultChan:
				require.Equal(t, OnHtlcTimeoutSwept, event)

			case <-ctx.Done():
				t.Fatal("timeout sweep monitor did not return")
			}

			require.NoError(t, f.LastActionError)
			require.Equal(
				t, []fsm.EventType{deposit.OnHtlcTimeoutSwept},
				depositManager.events,
			)

			// Every attempt watched the timeout sweep tx.
			notifier.mu.Lock()
			defer notifier.mu.Unlock()

			require.Len(t, notifier.txids, failures+1)
			for _, txid := range notifier.txids {
				require.Equal(t, sweepTxHash, txid)
			}
		})
	}
}

// TestLogConfWatchAttempt verifies that a failing confirmation watch is logged
// on its first attempt and then once every confWatchLogInterval attempts.
func TestLogConfWatchAttempt(t *testing.T) {
	t.Parallel()

	var logged []int
	for attempt := 1; attempt <= 2*confWatchLogInterval+1; attempt++ {
		if logConfWatchAttempt(attempt) {
			logged = append(logged, attempt)
		}
	}

	require.Equal(t, []int{
		1, confWatchLogInterval + 1, 2*confWatchLogInterval + 1,
	}, logged)
	require.Equal(t, 31, confWatchLogInterval+1)
}

// TestMonitorHtlcTimeoutSweepActionNoTxid verifies that the action fails
// without registering a watch if the timeout sweep tx hash is missing.
func TestMonitorHtlcTimeoutSweepActionNoTxid(t *testing.T) {
	t.Parallel()

	mockLnd := test.NewMockLnd()
	sweepAddr, err := mockLnd.WalletKit.NextAddr(t.Context(), "", 0, false)
	require.NoError(t, err)

	notifier := &timeoutSweepConfNotifier{}
	f := &FSM{
		StateMachine: &fsm.StateMachine{},
		cfg: &Config{
			ChainNotifier:  notifier,
			DepositManager: &recordingDepositManager{},
		},
		loopIn: &StaticAddressLoopIn{
			HtlcTimeoutSweepAddress: sweepAddr,
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	event := f.MonitorHtlcTimeoutSweepAction(ctx, nil)
	require.Equal(t, fsm.OnError, event)
	require.ErrorIs(t, f.LastActionError, utils.ErrNilConfWatchTxid)

	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	require.Empty(t, notifier.txids)
}
