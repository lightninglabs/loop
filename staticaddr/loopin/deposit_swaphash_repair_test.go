package loopin

import (
	"context"
	"errors"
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
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/staticaddr/version"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

var (
	// repairTestKnownCost is the on-chain cost of every deposit in the
	// repair tests, and so of a swap that spent one of them.
	repairTestKnownCost = OnchainCost{
		Amount: 1_550, Status: OnchainCostComplete,
	}

	// repairTestUnknownCost is the on-chain cost of a swap that has no
	// deposits.
	repairTestUnknownCost = OnchainCost{Status: OnchainCostUnknown}
)

// repairTestContext holds the stores of a deposit swap hash repair test.
type repairTestContext struct {
	t            *testing.T
	baseDB       *loopdb.BaseDB
	ctx          context.Context
	db           loopdb.SwapStore
	depositStore *deposit.SqlStore
	swapStore    *SqlStore
	testClock    *clock.TestClock
	clientPubKey *btcec.PublicKey
	serverPubKey *btcec.PublicKey
	addr         btcaddr.Address
	wallet       *repairTestWallet

	// addressParams is the static address every deposit belongs to.
	addressParams *script.Parameters
}

// repairTestWallet is a wallet that knows the given transactions and records
// the start heights it was asked for. If err is set, it fails to list them.
type repairTestWallet struct {
	txs          []lndclient.Transaction
	startHeights []int32
	err          error
}

// ListTransactions returns the transactions of the wallet.
func (w *repairTestWallet) ListTransactions(_ context.Context, startHeight,
	_ int32, _ ...lndclient.ListTransactionsOption) ([]lndclient.Transaction,
	error) {

	w.startHeights = append(w.startHeights, startHeight)

	return w.txs, w.err
}

// newRepairTestContext returns a repair test context with empty stores.
func newRepairTestContext(t *testing.T) *repairTestContext {
	testDb := loopdb.NewTestDB(t)
	t.Cleanup(func() { testDb.Close() })

	testClock := clock.NewTestClock(time.Now())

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
		t, addressStore.CreateStaticAddress(t.Context(), addressParams),
	)
	addressParams.ID, err = addressStore.GetStaticAddressID(
		t.Context(), pkScript,
	)
	require.NoError(t, err)

	return &repairTestContext{
		t:             t,
		addressParams: addressParams,
		baseDB:        testDb.BaseDB,
		ctx:           t.Context(),
		db:            loopdb.NewStoreMock(t),
		depositStore:  deposit.NewSqlStore(testDb.BaseDB),
		swapStore: NewSqlStore(
			loopdb.NewTypedStore[Querier](testDb), testClock,
			&chaincfg.RegressionNetParams,
		),
		testClock:    testClock,
		clientPubKey: clientPubKey,
		serverPubKey: serverPubKey,
		addr:         addr,
		wallet:       &repairTestWallet{},
	}
}

// newDeposit stores a deposit in the given state with a known on-chain cost.
func (c *repairTestContext) newDeposit(hash byte,
	state fsm.StateType) *deposit.Deposit {

	id, err := deposit.GetRandomDepositID()
	require.NoError(c.t, err)

	d := &deposit.Deposit{
		ID:                   id,
		Hash:                 chainhash.Hash{hash},
		Index:                0,
		Value:                btcutil.Amount(100_000),
		ConfirmationHeight:   int64(hash) * 10,
		TimeOutSweepPkScript: []byte{0x00, 0x14, hash},
		AddressParams:        c.addressParams,
		OnchainCost: deposit.OnchainCost{
			Amount: repairTestKnownCost.Amount,
			Status: deposit.OnchainCostKnown,
		},
	}
	d.SetState(state)
	require.NoError(c.t, c.depositStore.CreateDeposit(c.ctx, d))

	return d
}

// newSwap stores a swap in the given state that selected the deposits and
// maps them to it, so that the swap stored last owns a deposit. If sweepTx is
// set, the swap published an htlc timeout sweep.
func (c *repairTestContext) newSwap(hash byte, state fsm.StateType,
	sweepTx bool, deposits ...*deposit.Deposit) lntypes.Hash {

	outpoints := make([]string, 0, len(deposits))
	for _, d := range deposits {
		outpoints = append(outpoints, d.OutPoint.String())
	}

	loopIn := &StaticAddressLoopIn{
		SwapHash:                lntypes.Hash{hash},
		SwapPreimage:            lntypes.Preimage{hash},
		ClientPubkey:            c.clientPubKey,
		ServerPubkey:            c.serverPubKey,
		HtlcTimeoutSweepAddress: c.addr,
		DepositOutpoints:        outpoints,
		Deposits:                deposits,
	}
	loopIn.SetState(state)
	require.NoError(c.t, c.swapStore.CreateLoopIn(c.ctx, loopIn))

	if sweepTx {
		loopIn.HtlcTimeoutSweepTxHash = &chainhash.Hash{hash}

		// The latest update is the one with the latest time.
		c.testClock.SetTime(c.testClock.Now().Add(time.Second))
		require.NoError(c.t, c.swapStore.UpdateLoopIn(c.ctx, loopIn))
	}

	return loopIn.SwapHash
}

// unmap clears the swap hash of the deposit.
func (c *repairTestContext) unmap(d *deposit.Deposit) {
	_, err := c.baseDB.ExecContext(
		c.ctx, "UPDATE deposits SET swap_hash = NULL "+
			"WHERE deposit_id = $1", d.ID[:],
	)
	require.NoError(c.t, err)
}

// spend adds a confirmed wallet tx that spends exactly the given deposits and
// pays to the htlc of the given swap, like that swap's htlc tx.
func (c *repairTestContext) spend(swapHash lntypes.Hash,
	deposits ...*deposit.Deposit) {

	swap, err := c.swapStore.GetLoopInByHash(c.ctx, swapHash)
	require.NoError(c.t, err)
	htlc, err := swap.getHtlc(&chaincfg.RegressionNetParams)
	require.NoError(c.t, err)

	tx := wire.NewMsgTx(2)
	for _, d := range deposits {
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: d.OutPoint})
	}
	tx.AddTxOut(&wire.TxOut{Value: 100_000, PkScript: htlc.PkScript})

	c.wallet.txs = append(c.wallet.txs, lndclient.Transaction{
		Tx:            tx,
		Confirmations: 1,
	})
}

// conflict adds an unconfirmed wallet tx that spends the given deposits.
func (c *repairTestContext) conflict(deposits ...*deposit.Deposit) {
	tx := wire.NewMsgTx(2)
	for _, d := range deposits {
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: d.OutPoint})
	}

	c.wallet.txs = append(c.wallet.txs, lndclient.Transaction{Tx: tx})
}

// owner returns the swap the deposit is mapped to.
func (c *repairTestContext) owner(d *deposit.Deposit) lntypes.Hash {
	swapHashes, err := c.swapStore.SwapHashesForDepositIDs(
		c.ctx, []deposit.ID{d.ID},
	)
	require.NoError(c.t, err)
	require.Len(c.t, swapHashes, 1)

	for swapHash := range swapHashes {
		return swapHash
	}

	return lntypes.Hash{}
}

// remap maps the deposit to the given swap.
func (c *repairTestContext) remap(d *deposit.Deposit, swapHash lntypes.Hash) {
	require.NoError(c.t, c.swapStore.BatchMapDepositsToSwapHashes(
		c.ctx, map[deposit.ID]lntypes.Hash{d.ID: swapHash},
	))
}

// loadedDeposits returns the deposits a swap loads after a restart.
func (c *repairTestContext) loadedDeposits(
	swapHash lntypes.Hash) []wire.OutPoint {

	swap, err := c.swapStore.GetLoopInByHash(c.ctx, swapHash)
	require.NoError(c.t, err)

	outpoints := make([]wire.OutPoint, 0, len(swap.Deposits))
	for _, d := range swap.Deposits {
		outpoints = append(outpoints, d.OutPoint)
	}

	return outpoints
}

// onchainCost returns the on-chain cost that loopd reports for a swap.
func (c *repairTestContext) onchainCost(swapHash lntypes.Hash) OnchainCost {
	swap, err := c.swapStore.GetLoopInByHash(c.ctx, swapHash)
	require.NoError(c.t, err)

	deposits, err := c.swapStore.DepositsForSwap(c.ctx, swapHash)
	require.NoError(c.t, err)

	return SwapOnchainCost(swap, deposits)
}

// migrationDone returns whether the migration with the given id ran.
func (c *repairTestContext) migrationDone(migrationID string) bool {
	done, err := c.db.HasMigration(c.ctx, migrationID)
	require.NoError(c.t, err)

	return done
}

// TestRepairHtlcTimeoutDepositSwapHash tests that the repair maps each deposit
// on the htlc timeout path to the swap whose htlc tx spent it, and leaves all
// other deposits as they are.
func TestRepairHtlcTimeoutDepositSwapHash(t *testing.T) {
	c := newRepairTestContext(t)

	repair := func() {
		require.NoError(t, MigrateRepairHtlcTimeoutDepositSwapHash(
			c.ctx, c.db, c.depositStore, c.swapStore, c.wallet,
		))
	}

	// A swap gave the deposit back after its payment deadline and a later
	// swap selected it, but the first swap's htlc confirmed after all, so
	// it swept the htlc timeout path. The wallet also lists an unconfirmed
	// tx that spends the deposit, after the confirmed one.
	reclaimed := c.newDeposit(2, deposit.HtlcTimeoutSwept)
	swept := c.newSwap(0xc, HtlcTimeoutSwept, false, reclaimed)
	c.newSwap(0xd, Failed, false, reclaimed)
	c.spend(swept, reclaimed)
	c.conflict(reclaimed)

	// The same, but the first swap failed after it published the htlc
	// timeout sweep.
	reclaimedFailed := c.newDeposit(3, deposit.SweepHtlcTimeout)
	failedSweeping := c.newSwap(0xe, Failed, true, reclaimedFailed)
	c.newSwap(0xf, Failed, false, reclaimedFailed)
	c.spend(failedSweeping, reclaimedFailed)

	// The same, but the first swap still waits for its htlc timeout sweep
	// to confirm, so it loads its deposits again after a restart. It also
	// selected a deposit that the later swap didn't take.
	reclaimedPending := c.newDeposit(7, deposit.SweepHtlcTimeout)
	kept := c.newDeposit(8, deposit.SweepHtlcTimeout)
	pending := c.newSwap(
		0x17, MonitorHtlcTimeoutSweep, false, reclaimedPending, kept,
	)
	c.newSwap(0x18, Failed, false, reclaimedPending)
	c.spend(pending, reclaimedPending, kept)

	// A tx paying to the htlc script of a swap moved it to its htlc timeout
	// path, but another swap's htlc tx spent the deposit. That swap still
	// waits for its htlc timeout, so it doesn't qualify either.
	decoyed := c.newDeposit(9, deposit.SweepHtlcTimeout)
	c.newSwap(0x19, HtlcTimeoutSwept, false, decoyed)
	realSpender := c.newSwap(
		0x1a, MonitorInvoiceAndHtlcTx, false, decoyed,
	)
	c.spend(
		realSpender, decoyed, c.newDeposit(10, deposit.SweepHtlcTimeout),
	)

	// No swap that selected the deposit is on its own htlc timeout path.
	noCandidate := c.newDeposit(12, deposit.HtlcTimeoutSwept)
	noCandidateSpender := c.newSwap(0x1d, Failed, false, noCandidate)
	noCandidateOwner := c.newSwap(0x1e, Failed, false, noCandidate)
	c.spend(noCandidateSpender, noCandidate)

	// The deposit isn't mapped to any swap.
	unmapped := c.newDeposit(13, deposit.HtlcTimeoutSwept)
	unmappedSpender := c.newSwap(0x1f, HtlcTimeoutSwept, false, unmapped)
	c.unmap(unmapped)
	c.spend(unmappedSpender, unmapped)

	// Two swaps on their htlc timeout path selected exactly the same
	// deposit, one of them through a tx paying to its htlc script. The
	// tx that spent it pays to the htlc of the other one.
	sameDeposit := c.newDeposit(4, deposit.HtlcTimeoutSwept)
	c.newSwap(0x10, HtlcTimeoutSwept, false, sameDeposit)
	sameDepositSpender := c.newSwap(
		0x11, SweepHtlcTimeout, false, sameDeposit,
	)
	c.newSwap(0x16, Failed, false, sameDeposit)
	c.spend(sameDepositSpender, sameDeposit)

	// The deposit isn't on the htlc timeout path, so this repair leaves it,
	// even if a swap on its htlc timeout path selected it.
	looped := c.newDeposit(5, deposit.LoopedIn)
	loopedSpender := c.newSwap(0x12, HtlcTimeoutSwept, false, looped)
	loopedOwner := c.newSwap(0x13, Failed, false, looped)
	c.spend(loopedSpender, looped)

	// The deposit is already mapped to the swap that spent it.
	correct := c.newDeposit(6, deposit.HtlcTimeoutSwept)
	c.newSwap(0x14, Failed, false, correct)
	correctOwner := c.newSwap(0x15, HtlcTimeoutSwept, false, correct)
	c.spend(correctOwner, correct)

	// Before the repair, the pending swap loads only kept, and the swaps
	// that spent the deposits report no cost.
	require.Equal(
		t, []wire.OutPoint{kept.OutPoint}, c.loadedDeposits(pending),
	)
	require.Equal(t, repairTestUnknownCost, c.onchainCost(swept))
	require.Equal(t, repairTestUnknownCost, c.onchainCost(failedSweeping))

	repair()

	require.Equal(t, swept, c.owner(reclaimed))
	require.Equal(t, failedSweeping, c.owner(reclaimedFailed))
	require.Equal(t, pending, c.owner(reclaimedPending))
	require.Equal(t, realSpender, c.owner(decoyed))
	require.Equal(t, noCandidateOwner, c.owner(noCandidate))
	require.Equal(t, unmappedSpender, c.owner(unmapped))
	require.Equal(t, sameDepositSpender, c.owner(sameDeposit))
	require.Equal(t, loopedOwner, c.owner(looped))
	require.Equal(t, correctOwner, c.owner(correct))

	require.ElementsMatch(
		t, []wire.OutPoint{reclaimedPending.OutPoint, kept.OutPoint},
		c.loadedDeposits(pending),
	)
	require.Equal(t, repairTestKnownCost, c.onchainCost(swept))
	require.Equal(t, repairTestKnownCost, c.onchainCost(failedSweeping))

	// The first deposit on the htlc timeout path confirmed in block 20,
	// so the reorg lookback lists the wallet txs from block 0.
	require.Equal(t, []int32{0}, c.wallet.startHeights)

	// The repair runs only once.
	require.True(t, c.migrationDone(htlcTimeoutRepairMigrationID))

	c.remap(reclaimed, correctOwner)
	repair()
	require.Equal(t, correctOwner, c.owner(reclaimed))
}

// TestRepairHtlcTimeoutDepositSwapHashWithoutDeposits tests that the repair
// doesn't list the wallet txs if no deposit is on the htlc timeout path.
func TestRepairHtlcTimeoutDepositSwapHashWithoutDeposits(t *testing.T) {
	c := newRepairTestContext(t)

	looped := c.newDeposit(1, deposit.LoopedIn)
	c.newSwap(0xa, Succeeded, false, looped)

	require.NoError(t, MigrateRepairHtlcTimeoutDepositSwapHash(
		c.ctx, c.db, c.depositStore, c.swapStore, c.wallet,
	))

	require.Empty(t, c.wallet.startHeights)
	require.True(t, c.migrationDone(htlcTimeoutRepairMigrationID))
}

// TestRepairHtlcTimeoutDepositSwapHashWalletError tests that the repair
// doesn't fail if lnd can't list the wallet txs, and runs again at the next
// start.
func TestRepairHtlcTimeoutDepositSwapHashWalletError(t *testing.T) {
	c := newRepairTestContext(t)

	reclaimed := c.newDeposit(2, deposit.HtlcTimeoutSwept)
	swept := c.newSwap(0xc, HtlcTimeoutSwept, false, reclaimed)
	owner := c.newSwap(0xd, Failed, false, reclaimed)
	c.spend(swept, reclaimed)

	repair := func() {
		require.NoError(t, MigrateRepairHtlcTimeoutDepositSwapHash(
			c.ctx, c.db, c.depositStore, c.swapStore, c.wallet,
		))
	}

	c.wallet.err = errors.New("timeout")
	repair()
	require.Equal(t, owner, c.owner(reclaimed))
	require.False(t, c.migrationDone(htlcTimeoutRepairMigrationID))

	c.wallet.err = nil
	repair()
	require.Equal(t, swept, c.owner(reclaimed))
	require.True(t, c.migrationDone(htlcTimeoutRepairMigrationID))
}

// TestRepairHtlcTimeoutDepositSwapHashUnknownSpender tests that the repair
// maps the deposits it can, and runs again at the next start, if the wallet
// doesn't list the tx that spent a deposit.
func TestRepairHtlcTimeoutDepositSwapHashUnknownSpender(t *testing.T) {
	c := newRepairTestContext(t)

	reclaimed := c.newDeposit(2, deposit.HtlcTimeoutSwept)
	swept := c.newSwap(0xc, HtlcTimeoutSwept, false, reclaimed)
	c.newSwap(0xd, Failed, false, reclaimed)
	c.spend(swept, reclaimed)

	// The wallet doesn't list the tx that spent this deposit yet.
	unknownTx := c.newDeposit(3, deposit.HtlcTimeoutSwept)
	unknownTxSpender := c.newSwap(0xe, HtlcTimeoutSwept, false, unknownTx)
	unknownTxOwner := c.newSwap(0xf, Failed, false, unknownTx)

	repair := func() {
		require.NoError(t, MigrateRepairHtlcTimeoutDepositSwapHash(
			c.ctx, c.db, c.depositStore, c.swapStore, c.wallet,
		))
	}

	repair()
	require.Equal(t, swept, c.owner(reclaimed))
	require.Equal(t, unknownTxOwner, c.owner(unknownTx))
	require.False(t, c.migrationDone(htlcTimeoutRepairMigrationID))

	// The wallet now lists the tx, so the next run maps the deposit and
	// marks the repair as done.
	c.spend(unknownTxSpender, unknownTx)
	repair()
	require.Equal(t, swept, c.owner(reclaimed))
	require.Equal(t, unknownTxSpender, c.owner(unknownTx))
	require.True(t, c.migrationDone(htlcTimeoutRepairMigrationID))
}

// TestRepairHtlcTimeoutDepositSwapHashReorgLookback tests that the repair
// lists the wallet txs from the first confirmation height of a deposit on the
// htlc timeout path minus the reorg lookback of the swap's own lookup.
func TestRepairHtlcTimeoutDepositSwapHashReorgLookback(t *testing.T) {
	c := newRepairTestContext(t)

	// The deposits confirmed in blocks 300 and 400.
	first := c.newDeposit(30, deposit.HtlcTimeoutSwept)
	second := c.newDeposit(40, deposit.SweepHtlcTimeout)
	firstSpender := c.newSwap(0xc, HtlcTimeoutSwept, false, first)
	secondSpender := c.newSwap(0xd, SweepHtlcTimeout, false, second)
	c.spend(firstSpender, first)
	c.spend(secondSpender, second)

	require.NoError(t, MigrateRepairHtlcTimeoutDepositSwapHash(
		c.ctx, c.db, c.depositStore, c.swapStore, c.wallet,
	))

	require.Equal(
		t, []int32{300 - htlcTxReorgLookback}, c.wallet.startHeights,
	)
	require.True(t, c.migrationDone(htlcTimeoutRepairMigrationID))
}

// TestRepairLoopedInDepositSwapHash tests that the repair maps each looped-in
// deposit to the paid swap that selected it, and leaves all other deposits as
// they are.
func TestRepairLoopedInDepositSwapHash(t *testing.T) {
	c := newRepairTestContext(t)

	repair := func() {
		require.NoError(t, MigrateRepairLoopedInDepositSwapHash(
			c.ctx, c.db, c.depositStore, c.swapStore,
		))
	}

	// A failed swap selected the deposit, and a later swap selected it
	// again and succeeded. The deposit is mapped to the failed swap, as the
	// deposit swap hash migration did.
	reused := c.newDeposit(1, deposit.LoopedIn)
	succeeded := c.newSwap(0xb, Succeeded, false, reused)
	failed := c.newSwap(0xa, Failed, false, reused)

	// Two paid swaps selected the deposit, so it isn't clear which one
	// spent it.
	ambiguous := c.newDeposit(4, deposit.LoopedIn)
	c.newSwap(0x10, Succeeded, false, ambiguous)
	c.newSwap(0x11, PaymentReceived, false, ambiguous)
	ambiguousOwner := c.newSwap(0x16, Failed, false, ambiguous)

	// The deposit wasn't spent, so its swap hash stays.
	unspent := c.newDeposit(5, deposit.Deposited)
	c.newSwap(0x12, Succeeded, false, unspent)
	unspentOwner := c.newSwap(0x13, Failed, false, unspent)

	// The deposit is on the htlc timeout path, so this repair leaves it.
	reclaimed := c.newDeposit(2, deposit.HtlcTimeoutSwept)
	c.newSwap(0xc, Succeeded, false, reclaimed)
	reclaimedOwner := c.newSwap(0xd, Failed, false, reclaimed)

	// The deposit is already mapped to the swap that spent it.
	correct := c.newDeposit(6, deposit.LoopedIn)
	c.newSwap(0x14, Failed, false, correct)
	correctOwner := c.newSwap(0x15, Succeeded, false, correct)

	// Before the repair, the swap that spent the reused deposit has no
	// deposits, so its cost is unknown.
	require.Equal(t, failed, c.owner(reused))
	require.Equal(t, repairTestUnknownCost, c.onchainCost(succeeded))
	require.Equal(t, repairTestUnknownCost, c.onchainCost(failed))

	repair()

	require.Equal(t, succeeded, c.owner(reused))
	require.Equal(t, ambiguousOwner, c.owner(ambiguous))
	require.Equal(t, unspentOwner, c.owner(unspent))
	require.Equal(t, reclaimedOwner, c.owner(reclaimed))
	require.Equal(t, correctOwner, c.owner(correct))

	require.Equal(t, repairTestKnownCost, c.onchainCost(succeeded))
	require.Equal(t, repairTestUnknownCost, c.onchainCost(failed))

	// The repair runs only once, and separately from the htlc timeout
	// repair.
	require.True(t, c.migrationDone(loopedInRepairMigrationID))
	require.False(t, c.migrationDone(htlcTimeoutRepairMigrationID))

	c.remap(reused, failed)
	repair()
	require.Equal(t, failed, c.owner(reused))
}

// TestRepairLoopedInDepositSwapHashAfterMigration runs the deposit swap hash
// migration on deposits without a swap hash, like a client upgrading from
// before it, and then the repair.
func TestRepairLoopedInDepositSwapHashAfterMigration(t *testing.T) {
	c := newRepairTestContext(t)

	// A failed swap selected each deposit first, then a paid swap
	// selected it again.
	reused := c.newDeposit(1, deposit.LoopedIn)
	failed := c.newSwap(0xa, Failed, false, reused)
	succeeded := c.newSwap(0xb, Succeeded, false, reused)

	reusedTwo := c.newDeposit(2, deposit.LoopedIn)
	failedTwo := c.newSwap(0xc, Failed, false, reusedTwo)
	transitioning := c.newSwap(
		0xd, SucceededTransitioningFailed, false, reusedTwo,
	)

	c.unmap(reused)
	c.unmap(reusedTwo)

	// The migration maps each deposit to the first swap that selected it.
	require.NoError(t, MigrateDepositSwapHash(
		c.ctx, c.db, c.depositStore, c.swapStore,
	))
	require.Equal(t, failed, c.owner(reused))
	require.Equal(t, failedTwo, c.owner(reusedTwo))
	require.Equal(t, repairTestUnknownCost, c.onchainCost(succeeded))

	require.NoError(t, MigrateRepairLoopedInDepositSwapHash(
		c.ctx, c.db, c.depositStore, c.swapStore,
	))
	require.Equal(t, succeeded, c.owner(reused))
	require.Equal(t, transitioning, c.owner(reusedTwo))
	require.Equal(t, repairTestKnownCost, c.onchainCost(succeeded))
	require.Equal(t, repairTestKnownCost, c.onchainCost(transitioning))
}

// TestRepairLoopedInDepositSwapHashPendingSwap tests that the repair runs
// again at the next start if a pending swap selected a deposit that is still
// looping in and mapped to a failed swap.
func TestRepairLoopedInDepositSwapHashPendingSwap(t *testing.T) {
	c := newRepairTestContext(t)

	repair := func() {
		require.NoError(t, MigrateRepairLoopedInDepositSwapHash(
			c.ctx, c.db, c.depositStore, c.swapStore,
		))
	}

	// Swap B selected the deposit and is still pending, but the deposit
	// is mapped to the failed swap A.
	looping := c.newDeposit(1, deposit.LoopingIn)
	pending := c.newSwap(0xb, MonitorInvoiceAndHtlcTx, false, looping)
	failed := c.newSwap(0xa, Failed, false, looping)

	// A looped-in deposit that the repair maps right away.
	reused := c.newDeposit(2, deposit.LoopedIn)
	succeeded := c.newSwap(0xc, Succeeded, false, reused)
	c.newSwap(0xd, Failed, false, reused)

	// A deposit that is mapped to the pending swap that selected it
	// doesn't keep the repair open.
	inFlight := c.newDeposit(3, deposit.LoopingIn)
	c.newSwap(0xe, Failed, false, inFlight)
	inFlightOwner := c.newSwap(
		0xf, MonitorInvoiceAndHtlcTx, false, inFlight,
	)

	repair()
	require.Equal(t, failed, c.owner(looping))
	require.Equal(t, succeeded, c.owner(reused))
	require.False(t, c.migrationDone(loopedInRepairMigrationID))

	// Swap B loops in the deposit, so the next run maps it to swap B and
	// marks the repair as done.
	looping.SetState(deposit.LoopedIn)
	require.NoError(t, c.depositStore.UpdateDeposit(c.ctx, looping))
	swap, err := c.swapStore.GetLoopInByHash(c.ctx, pending)
	require.NoError(t, err)
	swap.SetState(Succeeded)
	c.testClock.SetTime(c.testClock.Now().Add(time.Second))
	require.NoError(t, c.swapStore.UpdateLoopIn(c.ctx, swap))

	repair()
	require.Equal(t, pending, c.owner(looping))
	require.Equal(t, succeeded, c.owner(reused))
	require.Equal(t, inFlightOwner, c.owner(inFlight))
	require.True(t, c.migrationDone(loopedInRepairMigrationID))
}
