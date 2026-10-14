package loopin

import (
	"context"
	"errors"
	"slices"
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
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/loopdb/sqlc"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/staticaddr/version"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// monitorTestContext runs the monitor of static loop-ins against a real
// loop-in store.
type monitorTestContext struct {
	t            *testing.T
	ctx          context.Context
	cancel       context.CancelFunc
	mockLnd      *test.LndMockServices
	clientPubKey *btcec.PublicKey
	serverPubKey *btcec.PublicKey
	addr         btcaddr.Address
	depositStore *deposit.SqlStore
	swapStore    *SqlStore

	// addressParams is the static address every deposit belongs to.
	addressParams *script.Parameters
}

// newMonitorTestContext returns a monitor test context with empty stores.
func newMonitorTestContext(t *testing.T) *monitorTestContext {
	// Create the database before the timeout starts, since creating a
	// Postgres database takes a while.
	testDb := loopdb.NewTestDB(t)
	t.Cleanup(func() { testDb.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)

	_, clientPubKey := test.CreateKey(1)
	_, serverPubKey := test.CreateKey(2)
	addr, err := btcaddr.DecodeAddress(P2wkhAddr, nil)
	require.NoError(t, err)

	// Every deposit belongs to a persisted static address.
	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, 1_000, clientPubKey, serverPubKey,
	)
	require.NoError(t, err)
	pkScript, err := staticAddress.StaticAddressScript()
	require.NoError(t, err)
	addressParams := &script.Parameters{
		ClientPubkey:    clientPubKey,
		ServerPubkey:    serverPubKey,
		Expiry:          1_000,
		PkScript:        pkScript,
		ProtocolVersion: version.ProtocolVersion_V0,
	}
	addressStore := address.NewSqlStore(testDb.BaseDB)
	require.NoError(
		t, addressStore.CreateStaticAddress(ctx, addressParams),
	)
	addressParams.ID, err = addressStore.GetStaticAddressID(
		ctx, pkScript,
	)
	require.NoError(t, err)

	return &monitorTestContext{
		t:             t,
		addressParams: addressParams,
		ctx:           ctx,
		cancel:        cancel,
		mockLnd:       test.NewMockLnd(),
		clientPubKey:  clientPubKey,
		serverPubKey:  serverPubKey,
		addr:          addr,
		depositStore:  deposit.NewSqlStore(testDb.BaseDB),
		swapStore: NewSqlStore(
			loopdb.NewTypedStore[Querier](testDb),
			clock.NewTestClock(time.Now()),
			&chaincfg.RegressionNetParams,
		),
	}
}

// newDeposit stores a deposit that is looping in.
func (c *monitorTestContext) newDeposit(hash byte) *deposit.Deposit {
	id, err := deposit.GetRandomDepositID()
	require.NoError(c.t, err)

	d := &deposit.Deposit{
		ID:                   id,
		Hash:                 chainhash.Hash{hash},
		Value:                btcutil.Amount(500_000),
		TimeOutSweepPkScript: []byte{0x00, 0x14, 0x01},
		AddressParams:        c.addressParams,
	}
	d.SetState(deposit.LoopingIn)
	require.NoError(c.t, c.depositStore.CreateDeposit(c.ctx, d))

	return d
}

// newLoopIn returns a swap that selected the deposits and monitors its invoice
// and htlc.
func (c *monitorTestContext) newLoopIn(hash byte,
	deposits ...*deposit.Deposit) *StaticAddressLoopIn {

	var outpoints []string
	for _, d := range deposits {
		if d != nil {
			outpoints = append(outpoints, d.OutPoint.String())
		}
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:                lntypes.Hash{hash},
		SwapPreimage:            lntypes.Preimage{hash},
		SwapInvoice:             testSwapInvoice,
		HtlcCltvExpiry:          2_000,
		InitiationHeight:        uint32(c.mockLnd.Height),
		InitiationTime:          time.Now(),
		ProtocolVersion:         version.ProtocolVersion_V0,
		ClientPubkey:            c.clientPubKey,
		ServerPubkey:            c.serverPubKey,
		HtlcTimeoutSweepAddress: c.addr,
		DepositOutpoints:        outpoints,
		Deposits:                deposits,
	}
	loopIn.SetState(MonitorInvoiceAndHtlcTx)

	return loopIn
}

// startMonitor runs the monitor of the swap, whose invoice is in the given
// state, and returns the channel that its result is sent to.
func (c *monitorTestContext) startMonitor(loopIn *StaticAddressLoopIn,
	invoiceState invoices.ContractState, depositMgr DepositManager,
	store StaticAddressLoopInStore) chan fsm.EventType {

	c.mockLnd.SetInvoice(&lndclient.Invoice{
		Hash:  loopIn.SwapHash,
		State: invoiceState,
	})

	cfg := &Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{
				ClientPubkey:    c.clientPubKey,
				ServerPubkey:    c.serverPubKey,
				ProtocolVersion: version.ProtocolVersion_V0,
			},
		},
		ChainNotifier:       c.mockLnd.ChainNotifier,
		DepositManager:      depositMgr,
		InvoicesClient:      c.mockLnd.LndServices.Invoices,
		LndClient:           c.mockLnd.Client,
		ChainParams:         c.mockLnd.ChainParams,
		NotificationManager: &mockNotificationManager{},
		Store:               store,
	}

	f, err := NewFSM(c.ctx, loopIn, cfg, false)
	require.NoError(c.t, err)

	resultChan := make(chan fsm.EventType, 1)
	go func() {
		resultChan <- f.MonitorInvoiceAndHtlcTxAction(c.ctx, nil)
	}()

	return resultChan
}

// confRegistration waits for the monitor to register for the htlc
// confirmation.
func (c *monitorTestContext) confRegistration() *test.ConfRegistration {
	select {
	case confRegistration := <-c.mockLnd.RegisterConfChannel:
		return confRegistration

	case <-c.ctx.Done():
		c.t.Fatalf("htlc conf registration not received: %v",
			c.ctx.Err())

		return nil
	}
}

// result waits for the monitor to return.
func (c *monitorTestContext) result(
	resultChan chan fsm.EventType) fsm.EventType {

	select {
	case event := <-resultChan:
		return event

	case <-c.ctx.Done():
		c.t.Fatalf("monitor action did not return: %v", c.ctx.Err())

		return ""
	}
}

// stop stops the monitor and waits for it to exit.
func (c *monitorTestContext) stop(resultChan chan fsm.EventType) {
	c.cancel()

	select {
	case <-resultChan:
	case <-time.After(3 * time.Second):
		c.t.Fatal("monitor action did not exit")
	}
}

// loadedDeposits returns the ids of the deposits the swap loads from the
// store.
func (c *monitorTestContext) loadedDeposits(
	loopIn *StaticAddressLoopIn) []deposit.ID {

	loaded, err := c.swapStore.GetLoopInByHash(
		c.t.Context(), loopIn.SwapHash,
	)
	require.NoError(c.t, err)

	ids := make([]deposit.ID, 0, len(loaded.Deposits))
	for _, d := range loaded.Deposits {
		ids = append(ids, d.ID)
	}

	return ids
}

// settingDepositManager returns a deposit manager that owns the deposits,
// moves them to the requested state, and rejects moving a deposit in one of
// the rejected states.
func settingDepositManager(transitionChan chan depositTransition,
	deposits []*deposit.Deposit,
	rejected ...fsm.StateType) *recordingDepositManager {

	depositMgr := newRecordingDepositManager(deposits...)
	depositMgr.transitionChan = transitionChan
	depositMgr.transition = func(deposits []*deposit.Deposit,
		_ fsm.EventType, state fsm.StateType) error {

		for _, d := range deposits {
			if slices.ContainsFunc(rejected, d.IsInState) {
				return errors.New("final state")
			}
			d.SetState(state)
		}

		return nil
	}

	return depositMgr
}

// htlcConfFor returns the confirmation of an htlc tx that spends exactly the
// deposits that the swap signed it for and pays to its htlc.
func htlcConfFor(t *testing.T,
	loopIn *StaticAddressLoopIn) *chainntnfs.TxConfirmation {

	t.Helper()

	htlc, err := loopIn.getHtlc(&chaincfg.RegressionNetParams)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	for _, outpoint := range loopIn.DepositOutpoints {
		op, err := wire.NewOutPointFromString(outpoint)
		require.NoError(t, err)
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: *op})
	}
	tx.AddTxOut(wire.NewTxOut(1_000_000, htlc.PkScript))

	return &chainntnfs.TxConfirmation{Tx: tx}
}

// decisionStore is a loop-in store that records risk decisions like the real
// store, so that a monitor with a store keeps its risk decisions. It also
// accepts deposit mappings.
type decisionStore struct {
	mockStore
}

// newDecisionStore returns a decision store that holds the swap.
func newDecisionStore(swapHash lntypes.Hash) *decisionStore {
	s := &decisionStore{}
	s.loopIns = map[lntypes.Hash]*StaticAddressLoopIn{
		swapHash: {SwapHash: swapHash},
	}

	return s
}

// RecordStaticAddressRiskDecision records the decision and its time.
func (s *decisionStore) RecordStaticAddressRiskDecision(_ context.Context,
	swapHash lntypes.Hash, decision ConfirmationRiskDecision) error {

	loopIn, ok := s.loopIns[swapHash]
	if !ok {
		return errors.New("swap not found")
	}
	loopIn.ConfirmationRiskDecision = decision
	loopIn.ConfirmationRiskDecisionTime = time.Now()

	return nil
}

// TestMonitorInvoiceAndHtlcTxMapsOnlyLockedDeposits tests that a deposit
// another swap completed with stays mapped to that swap, and that an already
// locked deposit is mapped again.
func TestMonitorInvoiceAndHtlcTxMapsOnlyLockedDeposits(t *testing.T) {
	tests := []struct {
		name  string
		state fsm.StateType
		owner lntypes.Hash
	}{
		{
			name:  "completed by the other swap",
			state: deposit.LoopedIn,
			owner: lntypes.Hash{0xb},
		},
		{
			name:  "already locked for the htlc timeout sweep",
			state: deposit.SweepHtlcTimeout,
			owner: lntypes.Hash{0xa},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newMonitorTestContext(t)
			d := c.newDeposit(8)

			// Swap A gave the deposit back, and swap B selected it.
			swapA := c.newLoopIn(0xa, d)
			require.NoError(t, c.swapStore.CreateLoopIn(c.ctx, swapA))
			swapB := c.newLoopIn(0xb, d)
			require.NoError(t, c.swapStore.CreateLoopIn(c.ctx, swapB))
			d.SetState(tc.state)

			htlcConf := htlcConfFor(t, swapA)

			// Swap A's invoice was canceled. The deposit manager
			// rejects moving a completed deposit.
			resultChan := c.startMonitor(
				swapA, invoices.ContractCanceled,
				settingDepositManager(
					make(chan depositTransition, 4),
					[]*deposit.Deposit{d}, deposit.LoopedIn,
				),
				c.swapStore,
			)

			// Swap A's htlc tx confirms.
			c.confRegistration().ConfChan <- htlcConf

			owners := func() []lntypes.Hash {
				var owners []lntypes.Hash
				for _, swap := range []*StaticAddressLoopIn{
					swapA, swapB,
				} {
					if len(c.loadedDeposits(swap)) > 0 {
						owners = append(owners, swap.SwapHash)
					}
				}

				return owners
			}

			// A completed deposit can't be moved, so the monitor
			// retries once the attempt failed. A locked deposit
			// isn't moved again, and the monitor keeps running.
			if tc.state == deposit.LoopedIn {
				require.Equal(t, OnRecover, c.result(resultChan))
				require.Equal(t, []lntypes.Hash{tc.owner}, owners())

				return
			}

			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				assert.Equal(
					ct, []lntypes.Hash{tc.owner}, owners(),
				)
			}, testTimeout, 10*time.Millisecond)

			c.stop(resultChan)
		})
	}
}

// TestMonitorInvoiceAndHtlcTxNilDeposit tests that a nil deposit makes the
// monitor retry before it moves any deposit.
func TestMonitorInvoiceAndHtlcTxNilDeposit(t *testing.T) {
	c := newMonitorTestContext(t)

	depositMgr := &recordingDepositManager{}
	loopIn := c.newLoopIn(0xc, c.newDeposit(9), nil)
	resultChan := c.startMonitor(
		loopIn, invoices.ContractCanceled, depositMgr, &mockStore{},
	)

	c.confRegistration().ConfChan <- htlcConfFor(t, loopIn)
	require.Equal(t, OnRecover, c.result(resultChan))

	// No deposit was moved, not even the one that isn't nil.
	require.Empty(t, depositMgr.transitions)
}

// failingMapStore is a store that fails to map deposits to swaps.
type failingMapStore struct {
	mockStore
}

// BatchMapDepositsToSwapHashes returns an error.
func (s *failingMapStore) BatchMapDepositsToSwapHashes(context.Context,
	map[deposit.ID]lntypes.Hash) error {

	return errors.New("map failed")
}

// TestMonitorInvoiceAndHtlcTxRetriesFailedMapping tests that the monitor
// retries if it can't map the deposits to the swap.
func TestMonitorInvoiceAndHtlcTxRetriesFailedMapping(t *testing.T) {
	for _, state := range []fsm.StateType{
		deposit.LoopingIn, deposit.SweepHtlcTimeout,
	} {
		t.Run(string(state), func(t *testing.T) {
			c := newMonitorTestContext(t)

			d := c.newDeposit(10)
			d.SetState(state)
			loopIn := c.newLoopIn(0xd, d)
			htlcConf := htlcConfFor(t, loopIn)

			resultChan := c.startMonitor(
				loopIn, invoices.ContractCanceled,
				settingDepositManager(
					nil, []*deposit.Deposit{d},
				),
				&failingMapStore{},
			)

			c.confRegistration().ConfChan <- htlcConf
			require.Equal(t, OnRecover, c.result(resultChan))

			// The deposit stays locked for the htlc timeout sweep.
			require.True(t, d.IsInState(deposit.SweepHtlcTimeout))
		})
	}
}

// TestMonitorInvoiceAndHtlcTxInferredConfirmationDoesNotMap tests that a swap
// that infers its htlc confirmation from its timeout lock sweeps without
// mapping its deposits, since it hasn't seen its own htlc tx.
func TestMonitorInvoiceAndHtlcTxInferredConfirmationDoesNotMap(t *testing.T) {
	c := newMonitorTestContext(t)

	d := c.newDeposit(11)
	d.SetState(deposit.SweepHtlcTimeout)
	loopIn := c.newLoopIn(0xe, d)
	loopIn.HtlcCltvExpiry = c.mockLnd.Height

	// The swap is known to own the timeout lock, so its htlc confirmation
	// is inferred. The store fails if the monitor maps the deposit.
	depositMgr := settingDepositManager(nil, []*deposit.Deposit{d})
	depositMgr.claims = map[wire.OutPoint]lntypes.Hash{
		d.OutPoint: loopIn.SwapHash,
	}
	resultChan := c.startMonitor(
		loopIn, invoices.ContractCanceled, depositMgr,
		&failingMapStore{},
	)

	// The htlc expires before any htlc confirmation arrives.
	c.confRegistration()
	require.NoError(t, c.mockLnd.NotifyHeight(c.mockLnd.Height+1))
	require.Equal(t, OnSweepHtlcTimeout, c.result(resultChan))
}

// TestMonitorInvoiceAndHtlcTxClaimsReclaimedDeposits tests that a swap whose
// deposit was locked by another swap becomes its owner in the deposit manager
// and in the store once its own htlc tx confirms. If that htlc tx is then
// reorged out and the wallet lists the deposit as unspent again, the swap
// must not take the other swap for the owner of the htlc timeout sweep and
// time out. It keeps monitoring and sweeps once the htlc tx confirms again.
func TestMonitorInvoiceAndHtlcTxClaimsReclaimedDeposits(t *testing.T) {
	funding := newMonitorRecoveryFunding()
	h := newExpiryRecoveryHarnessWithFunding(
		t, deposit.LoopingIn, true, funding,
	)
	swapA, swapB := h.f.loopIn.SwapHash, lntypes.Hash{9}
	h.lnd.SetInvoice(&lndclient.Invoice{
		Hash: swapA, State: invoices.ContractCanceled,
	})

	// Swap A gave the deposit back and swap B locked it, which mapped it
	// to swap B.
	require.NoError(t, h.manager.ReleaseDepositsForSwap(
		h.ctx, h.f.loopIn.Deposits, swapA,
	))
	require.NoError(t, h.manager.LockDepositsForSwap(
		h.ctx, h.f.loopIn.Deposits, swapB,
	))
	require.NoError(t, h.db.BaseDB.MapDepositToSwap(
		h.ctx, sqlc.MapDepositToSwapParams{
			DepositID: h.dep.ID[:], SwapHash: swapB[:],
		},
	))
	owner, known := h.manager.GetLoopInClaim(h.dep.OutPoint)
	require.True(t, known)
	require.Equal(t, swapB, owner)

	history := newMonitorRecoveryHistory()
	h.f.cfg.TxOutChecker = NewLndTxOutChecker(history)
	notifier := &monitorRecoveryReorgNotifier{
		expiryRecoveryNotifier: h.notifier,
		reorgs:                 make(chan chan struct{}, 4),
	}
	h.f.cfg.ChainNotifier = notifier

	// Swap A's htlc tx confirms after all.
	htlc, err := h.f.loopIn.createHtlcTx(
		h.lnd.ChainParams, h.f.loopIn.HtlcTxFeeRate, 1,
	)
	require.NoError(t, err)
	history.setTransactions([]lndclient.Transaction{
		{Tx: funding, Confirmations: 1_601},
		{Tx: htlc, Confirmations: defaultConfTarget},
	})
	result, conf, blocks := h.monitor(t)
	reorg := expiryRecoveryReceive(t, h.ctx, notifier.reorgs)
	h.sendConfirmation(t, conf, htlc, expiryRecoveryHeight-2)

	// The htlc tx is reorged out. The monitor handles the reorg after it
	// locked and mapped the deposit, so swap A owns it by now.
	reorg <- struct{}{}
	reconfirmation := expiryRecoveryReceive(t, h.ctx, h.notifier.confs)
	h.requireActive(t, deposit.SweepHtlcTimeout)

	owner, known = h.manager.GetLoopInClaim(h.dep.OutPoint)
	require.True(t, known)
	require.Equal(t, swapA, owner)

	stored, err := h.db.BaseDB.SwapHashForDepositID(h.ctx, h.dep.ID[:])
	require.NoError(t, err)
	require.Equal(t, swapA[:], stored)

	// The wallet forgets the htlc tx, so the deposit is unspent again. The
	// htlc has expired, but swap A still owns the htlc timeout sweep and
	// keeps monitoring.
	history.setTransactions([]lndclient.Transaction{{
		Tx: funding, Confirmations: 1_601,
	}})
	h.sendBlock(t, blocks, expiryRecoveryHeight)
	h.sendBlock(t, blocks, expiryRecoveryHeight+1)
	h.requireActive(t, deposit.SweepHtlcTimeout)

	// The htlc tx confirms again and swap A sweeps it.
	h.sendConfirmation(t, reconfirmation, htlc, expiryRecoveryHeight-2)
	h.sendBlock(t, blocks, expiryRecoveryHeight+2)
	require.Equal(
		t, OnSweepHtlcTimeout, expiryRecoveryReceive(t, h.ctx, result),
	)

	owner, known = h.manager.GetLoopInClaim(h.dep.OutPoint)
	require.True(t, known)
	require.Equal(t, swapA, owner)
}
