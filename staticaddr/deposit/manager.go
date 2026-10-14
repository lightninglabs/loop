package deposit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
)

const (
	// MinConfs is the legacy minimum confirmation target deposits had to
	// reach before they were considered ready to be used for swaps.
	MinConfs = 6

	// MaxConfs is unset since we don't require a max number of
	// confirmations for deposits.
	MaxConfs = 0

	// DefaultTransitionTimeout is the default timeout for transitions in
	// the deposit state machine.
	DefaultTransitionTimeout = 5 * time.Second

	// PollInterval is the interval in which we poll for new deposits to our
	// static address.
	PollInterval = 10 * time.Second
)

var (
	// ErrConfirmationSnapshotUnavailable is returned to spending paths when
	// lnd's wallet view cannot be tied to a stable, chain-synced tip.
	ErrConfirmationSnapshotUnavailable = errors.New(
		"authoritative deposit confirmation snapshot unavailable",
	)
)

// ManagerConfig holds the configuration for the address manager.
type ManagerConfig struct {
	// LightningClient is used to obtain a chain-synced wallet height for
	// confirmation-height reconciliation.
	LightningClient LightningClient

	// AddressManager is the address manager that is used to fetch static
	// address parameters.
	AddressManager AddressManager

	// Store is the database store that is used to store static address
	// related records.
	Store Store

	// WalletKit is the wallet client that is used to derive new keys from
	// lnd's wallet.
	WalletKit lndclient.WalletKitClient

	// ChainNotifier is the chain notifier that is used to listen for new
	// blocks.
	ChainNotifier lndclient.ChainNotifierClient

	// Signer is the signer client that is used to sign transactions.
	Signer lndclient.SignerClient
}

// Manager manages the address state machines.
//
// Lock order: if both Manager.mu and a Deposit lock are needed, acquire
// Manager.mu before Deposit.Lock. Never acquire Manager.mu while holding a
// Deposit lock. Multiple deposits must be locked with lockDeposits, which
// canonicalizes lock order by outpoint.
type Manager struct {
	cfg *ManagerConfig

	// mu guards access to the activeDeposits map.
	mu sync.Mutex

	// reconcileMu serializes startup recovery and deposit reconciliation so
	// new deposits are discovered and retained exactly once per outpoint.
	reconcileMu sync.Mutex

	// activeDeposits contains all the active static address outputs.
	activeDeposits map[wire.OutPoint]*FSM

	// activeDepositHolds keeps wallet reconciliation from removing inputs
	// while a withdrawal publishes and records its result. Counts are
	// protected by mu; holds do not change deposit state or ownership.
	activeDepositHolds map[wire.OutPoint]uint32

	// deposits contain all the deposits that have ever been made to the
	// static address. This field is used to store and recover deposits. It
	// also serves as a basis for reconciliation of newly detected deposits
	// by matching them against deposits in this map that were already seen.
	deposits map[wire.OutPoint]*Deposit

	// finalizedDepositChan is a channel that receives deposits that have
	// been finalized. The manager will adjust its internal state and flush
	// finalized deposits from its memory.
	finalizedDepositChan chan wire.OutPoint

	// currentHeight stores the currently best known block height.
	currentHeight atomic.Uint32

	// onchainCostLookupFailing is true while the on-chain cost lookups keep
	// failing, so that only the first failure is logged as a warning. It is
	// only used by the on-chain cost loop.
	onchainCostLookupFailing bool
}

// NewManager creates a new deposit manager.
func NewManager(cfg *ManagerConfig) *Manager {
	return &Manager{
		cfg:                  cfg,
		activeDeposits:       make(map[wire.OutPoint]*FSM),
		activeDepositHolds:   make(map[wire.OutPoint]uint32),
		deposits:             make(map[wire.OutPoint]*Deposit),
		finalizedDepositChan: make(chan wire.OutPoint),
	}
}

// Run runs the address manager.
func (m *Manager) Run(ctx context.Context, initChan chan struct{}) error {
	newBlockChan, newBlockErrChan, err := m.cfg.ChainNotifier.RegisterBlockEpochNtfn(ctx) //nolint:lll
	if err != nil {
		log.Errorf("unable to register block epoch notifier: %v", err)

		return err
	}

	var startupHeight uint32
	select {
	case height := <-newBlockChan:
		startupHeight = uint32(height)
		m.currentHeight.Store(startupHeight)

	case err = <-newBlockErrChan:
		return err

	case <-ctx.Done():
		return ctx.Err()
	}

	// Recover previous deposits and static address parameters from the DB.
	err = m.recoverDeposits(ctx)
	if err != nil {
		log.Errorf("unable to recover deposits: %v", err)

		return err
	}

	// Reconcile immediately on startup so deposits are available
	// before the first ticker fires.
	confirmationTipHeight, err := m.reconcileDeposits(ctx)
	if err != nil {
		log.Errorf("unable to reconcile deposits: %v", err)
	} else if confirmationTipHeight != 0 {
		// The startup height was consumed before recovered deposit FSMs
		// existed. Replay it so already-expired recovered deposits can act
		// immediately, but only after their wallet view and confirmation
		// heights are fresh.
		err = m.notifyActiveDeposits(
			ctx, expiryNotificationHeight(
				startupHeight, confirmationTipHeight,
			),
		)
		if err != nil {
			return err
		}
	}

	// Start the deposit notifier.
	m.pollDeposits(ctx)

	// Determine the on-chain cost of new deposits in a separate loop, so
	// that a slow wallet lookup doesn't delay reconciling deposits.
	m.pollOnchainCosts(ctx)

	// Communicate to the caller that the address manager has completed its
	// initialization.
	close(initChan)

	for {
		select {
		case height := <-newBlockChan:
			m.currentHeight.Store(uint32(height))

			confirmationTipHeight, err :=
				m.reconcileDeposits(ctx)
			if err != nil {
				log.Errorf("unable to reconcile deposits: %v", err)
				continue
			}
			if confirmationTipHeight == 0 {
				continue
			}

			err = m.notifyActiveDeposits(
				ctx, expiryNotificationHeight(
					uint32(height), confirmationTipHeight,
				),
			)
			if err != nil {
				return err
			}

		case outpoint := <-m.finalizedDepositChan:
			// If deposits notify us about their finalization, flush
			// the finalized deposit from memory.
			m.removeActiveDeposit(outpoint)

		case err = <-newBlockErrChan:
			return err

		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// notifyActiveDeposits informs active deposit FSMs about a new block height.
// Held Deposited inputs defer expiry until withdrawal publication finishes.
func (m *Manager) notifyActiveDeposits(ctx context.Context,
	height uint32) error {

	m.mu.Lock()
	activeDeposits := make([]*FSM, 0, len(m.activeDeposits))
	for outpoint, fsm := range m.activeDeposits {
		// Retaining a spent input must not allow an expiry sweep to
		// compete with its pending withdrawal publication.
		if m.activeDepositHolds[outpoint] > 0 &&
			fsm.deposit.IsInState(Deposited) {

			continue
		}

		activeDeposits = append(activeDeposits, fsm)
	}
	m.mu.Unlock()

	for _, fsm := range activeDeposits {
		select {
		case fsm.blockNtfnChan <- height:

		case <-fsm.quitChan:
			continue

		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

// recoverDeposits recovers static address parameters, previous deposits and
// state machines from the database and starts the deposit notifier.
func (m *Manager) recoverDeposits(ctx context.Context) error {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	log.Infof("Recovering static address parameters and deposits...")

	// Recover deposits.
	deposits, err := m.cfg.Store.AllDeposits(ctx)
	if err != nil {
		return err
	}

	for i, d := range deposits {
		m.deposits[d.OutPoint] = deposits[i]

		// If the current deposit is final it wasn't active when we
		// shut down the client last. So we don't need to start a fsm
		// for it.
		if d.IsInFinalState() {
			continue
		}

		log.Debugf("Recovering deposit %x", d.ID)

		// A legacy mapping alone cannot identify the owner of a timeout
		// already in progress when the client restarted.
		d.recoveredTimeout = d.IsInState(SweepHtlcTimeout)

		// Create a state machine for a given deposit.
		fsm, err := NewFSM(ctx, d, m.cfg, m.finalizedDepositChan, true)
		if err != nil {
			return err
		}

		// Send the OnRecover event to the state machine.
		// TODO(hieblmi): Add a unit test that would fail with the
		//  dead-lock before the fsm was passed in.
		go func(fsm *FSM) {
			err := fsm.SendEvent(ctx, OnRecover, nil)
			if err != nil {
				log.Errorf("Error sending OnRecover event: %v",
					err)
			}
		}(fsm)

		m.mu.Lock()
		m.activeDeposits[d.OutPoint] = fsm
		m.mu.Unlock()
	}

	return nil
}

// pollDeposits periodically polls for new deposits to our static address. This
// complements the block-driven reconciliation in the main event loop: while new
// blocks trigger reconcileDeposits to promptly detect confirmations, the ticker
// here catches deposits that appear in the mempool between blocks.
func (m *Manager) pollDeposits(ctx context.Context) {
	log.Debugf("Waiting for new static address deposits...")

	go func() {
		ticker := time.NewTicker(PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_, err := m.reconcileDeposits(ctx)
				if err != nil {
					log.Errorf("unable to reconcile "+
						"deposits: %v", err)
				}

			case <-ctx.Done():
				return
			}
		}
	}()
}

// pollOnchainCosts periodically determines the on-chain cost of deposits that
// don't have one yet: new deposits, deposits found before an upgrade to a
// version that records the cost, and deposits whose funding transaction
// couldn't be looked up before. It runs separately from the deposit
// reconciliation, so a deposit is retained and usable while its cost is still
// undetermined. It starts right away, so that the deposits loaded at startup
// don't wait for the first tick.
func (m *Manager) pollOnchainCosts(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(PollInterval)
		defer ticker.Stop()

		m.determineOnchainCosts(ctx)
		for {
			select {
			case <-ticker.C:
				m.determineOnchainCosts(ctx)

			case <-ctx.Done():
				return
			}
		}
	}()
}

// determineOnchainCosts determines the on-chain cost of the deposits that
// don't have one yet, with one lookup per funding transaction. Deposits funded
// by the same transaction split its fee by value. It does nothing while lnd
// isn't synced to the chain, since lnd might not know a wallet transaction yet,
// and stops at the first funding transaction it can't look up, since lnd might
// be unavailable and every further lookup would wait for its timeout. The
// deposits it didn't determine are tried again at the next call.
func (m *Manager) determineOnchainCosts(ctx context.Context) {
	m.mu.Lock()
	deposits := make([]*Deposit, 0, len(m.deposits))
	for _, d := range m.deposits {
		deposits = append(deposits, d)
	}
	m.mu.Unlock()

	// Check the costs without holding m.mu, since a deposit's lock can be
	// held for a while, for example during a state transition.
	var pending []*Deposit
	for _, d := range deposits {
		if d.GetOnchainCost().Status == OnchainCostUndetermined {
			pending = append(pending, d)
		}
	}

	if len(pending) == 0 || m.cfg.LightningClient == nil {
		return
	}

	info, err := m.cfg.LightningClient.GetInfo(ctx)
	if err != nil {
		log.Debugf("Unable to get lnd info, determining the on-chain "+
			"cost of %d deposits later: %v", len(pending), err)

		return
	}
	if !info.SyncedToChain {
		log.Debugf("lnd isn't synced to the chain, determining the "+
			"on-chain cost of %d deposits once it is", len(pending))

		return
	}

	costs, lookupErr := onchainCosts(
		ctx, m.cfg.WalletKit, m.isKnownDeposit,
		func(pkScript []byte) bool {
			return m.cfg.AddressManager.GetParameters(pkScript) != nil
		}, pending,
	)

	byID := make(map[ID]OnchainCost, len(costs))
	for _, d := range pending {
		if cost, ok := costs[d.OutPoint]; ok {
			byID[d.ID] = cost
		}
	}

	// Nothing is stored while loopd shuts down. The costs are looked up
	// again at the next start.
	if ctx.Err() != nil {
		return
	}

	if len(byID) > 0 {
		err = m.cfg.Store.SetOnchainCosts(ctx, byID)
		if err != nil {
			log.Warnf("Unable to store the on-chain cost of "+
				"deposits: %v", err)

			return
		}

		for _, d := range pending {
			if cost, ok := costs[d.OutPoint]; ok {
				d.Lock()
				d.OnchainCost = cost
				d.Unlock()
			}
		}
	}

	// A lookup that keeps failing is tried again at every call, so only
	// the first failure is logged as a warning.
	if lookupErr == nil {
		m.onchainCostLookupFailing = false

		return
	}

	logf := log.Warnf
	if m.onchainCostLookupFailing {
		logf = log.Debugf
	}
	m.onchainCostLookupFailing = true
	logf("Determined the on-chain cost of %d of %d deposits, trying the "+
		"rest again later: %v", len(byID), len(pending), lookupErr)
}

// isKnownDeposit reports whether the outpoint is a deposit the manager knows.
// The manager keeps all deposits ever made to the static address, including
// spent ones.
func (m *Manager) isKnownDeposit(outpoint wire.OutPoint) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, ok := m.deposits[outpoint]

	return ok
}

// EnsureDepositsFresh reconciles the cached active deposit set with lnd's
// current wallet view. Spending paths call this before selecting deposits so
// stale persisted records are not treated as live funds. This can happen when
// an unconfirmed funding transaction is replaced, a confirmed deposit is
// reorged out, or the output was spent outside the active manager path.
func (m *Manager) EnsureDepositsFresh(ctx context.Context) error {
	confirmationTipHeight, err := m.reconcileDeposits(ctx)
	if err != nil {
		return err
	}
	knownHeight := m.currentHeight.Load()
	if confirmationTipHeight == 0 ||
		confirmationTipHeight < knownHeight {

		return ErrConfirmationSnapshotUnavailable
	}

	return nil
}

// reconcileDeposits fetches all spends to our static addresses from our lnd
// wallet and matches it against the deposits in our memory that we've seen so
// far. It picks the newly identified deposits and starts a state machine per
// deposit to track its progress. The returned height is the stable,
// chain-synced lnd tip that bracketed the wallet query. A zero height means
// confirmed deposit heights and expiry decisions must be deferred.
func (m *Manager) reconcileDeposits(ctx context.Context) (uint32, error) {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	log.Tracef("Reconciling new deposits...")

	if m.cfg.LightningClient == nil {
		return 0, errors.New("lightning client unavailable")
	}

	before, err := m.cfg.LightningClient.GetInfo(ctx)
	if err != nil {
		return 0, fmt.Errorf("unable to get lnd info before listing "+
			"deposits: %w", err)
	}

	utxos, err := m.cfg.AddressManager.ListUnspent(
		ctx, 0, MaxConfs,
	)
	if err != nil {
		return 0, fmt.Errorf("unable to list new deposits: %w", err)
	}

	after, err := m.cfg.LightningClient.GetInfo(ctx)
	if err != nil {
		return 0, fmt.Errorf("unable to get lnd info after listing "+
			"deposits: %w", err)
	}

	confirmationTipHeight := stableConfirmationTip(before, after)
	if confirmationTipHeight == 0 {
		log.Debugf("Deferring confirmed deposit heights while lnd's " +
			"wallet tip is changing or unsynced")
	}

	err = m.updateDepositConfirmations(
		ctx, utxos, confirmationTipHeight,
	)
	if err != nil {
		return 0, fmt.Errorf("unable to update deposit "+
			"confirmations: %w", err)
	}

	err = m.syncActiveDeposits(ctx, utxos)
	if err != nil {
		return 0, fmt.Errorf("unable to sync active deposits: %w", err)
	}

	newDeposits := m.filterNewDeposits(utxos)
	if len(newDeposits) == 0 {
		log.Tracef("No new deposits...")
		return confirmationTipHeight, nil
	}

	for _, utxo := range newDeposits {
		// A confirmed deposit must not be represented as unconfirmed just
		// because its absolute confirmation height is not yet known. Defer
		// retaining it until lnd provides an authoritative snapshot. Actual
		// mempool deposits continue to be retained immediately.
		if utxo.Confirmations > 0 && confirmationTipHeight == 0 {
			continue
		}

		deposit, err := m.createNewDeposit(
			ctx, utxo, confirmationTipHeight,
		)
		if err != nil {
			return 0, fmt.Errorf("unable to retain new deposit: %w",
				err)
		}

		log.Debugf("Received deposit: %v", deposit)
		err = m.startDepositFsm(ctx, deposit)
		if err != nil {
			return 0, fmt.Errorf("unable to start new deposit FSM: %w",
				err)
		}
	}

	return confirmationTipHeight, nil
}

// stableConfirmationTip returns the lnd height that brackets a wallet query
// only when both observations describe the same chain-synced tip. This keeps a
// queued block epoch from being combined with a newer wallet confirmation
// count while lnd is catching up.
func stableConfirmationTip(before, after *lndclient.Info) uint32 {
	if before == nil || after == nil || !before.SyncedToChain ||
		!after.SyncedToChain || before.BlockHeight == 0 ||
		before.BlockHeight != after.BlockHeight ||
		before.BestBlockHash != after.BestBlockHash {

		return 0
	}

	return after.BlockHeight
}

// expiryNotificationHeight caps a queued block epoch at the stable lnd tip
// that bracketed deposit reconciliation. This prevents a stale pre-reorg epoch
// from advancing expiry beyond lnd's current authoritative chain view.
func expiryNotificationHeight(blockEpochHeight,
	confirmationTipHeight uint32) uint32 {

	return min(blockEpochHeight, confirmationTipHeight)
}

// createNewDeposit transforms the wallet utxo into a deposit struct and stores
// it in our database and manager memory.
func (m *Manager) createNewDeposit(ctx context.Context,
	utxo *lnwallet.Utxo, confirmationTipHeight uint32) (*Deposit, error) {

	confirmationHeight, err := confirmationHeightForUtxo(
		confirmationTipHeight, utxo,
	)
	if err != nil {
		return nil, err
	}

	addressParams := m.cfg.AddressManager.GetParameters(utxo.PkScript)
	if addressParams == nil {
		return nil, fmt.Errorf("missing static address parameters "+
			"for deposit %v", utxo.OutPoint)
	}
	if addressParams.ID <= 0 {
		return nil, fmt.Errorf("missing static address ID for deposit %v",
			utxo.OutPoint)
	}

	// Get the sweep pk script.
	addr, err := m.cfg.WalletKit.NextAddr(
		ctx, lnwallet.DefaultAccountName,
		walletrpc.AddressType_TAPROOT_PUBKEY, false,
	)
	if err != nil {
		return nil, err
	}

	timeoutSweepPkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, err
	}

	id, err := GetRandomDepositID()
	if err != nil {
		return nil, err
	}

	deposit := &Deposit{
		ID:                   id,
		state:                Deposited,
		OutPoint:             utxo.OutPoint,
		Value:                utxo.Value,
		ConfirmationHeight:   confirmationHeight,
		TimeOutSweepPkScript: timeoutSweepPkScript,
		AddressParams:        addressParams,
	}

	err = m.cfg.Store.CreateDeposit(ctx, deposit)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.deposits[deposit.OutPoint] = deposit
	m.mu.Unlock()

	return deposit, nil
}

// confirmationHeightForUtxo derives the first confirmation height of a wallet
// UTXO from a stable lnd wallet-tip height. Unconfirmed UTXOs return 0.
func confirmationHeightForUtxo(confirmationTipHeight uint32,
	utxo *lnwallet.Utxo) (int64, error) {

	if utxo.Confirmations <= 0 {
		return 0, nil
	}

	if confirmationTipHeight == 0 {
		return 0, errors.New("confirmation tip height unavailable")
	}

	firstConfirmationHeight := int64(confirmationTipHeight) -
		utxo.Confirmations + 1
	if firstConfirmationHeight <= 0 {
		return 0, fmt.Errorf("invalid confirmation height %d for %v "+
			"with wallet tip height %d and %d confirmations",
			firstConfirmationHeight, utxo.OutPoint, confirmationTipHeight,
			utxo.Confirmations)
	}

	return firstConfirmationHeight, nil
}

// updateDepositConfirmations syncs first confirmation heights for deposits that
// are visible in lnd's wallet view.
func (m *Manager) updateDepositConfirmations(ctx context.Context,
	utxos []*lnwallet.Utxo, confirmationTipHeight uint32) error {

	for _, utxo := range utxos {
		m.mu.Lock()
		deposit, ok := m.deposits[utxo.OutPoint]
		m.mu.Unlock()
		if !ok {
			continue
		}

		err := func() error {
			deposit.Lock()
			defer deposit.Unlock()

			// A positive confirmation count can only be converted into an
			// absolute height when the wallet query was bracketed by the
			// same chain-synced lnd tip. An unconfirmed observation remains
			// authoritative and clears a stale height after a reorg.
			if utxo.Confirmations > 0 && confirmationTipHeight == 0 {
				return nil
			}

			previousConfirmationHeight := deposit.ConfirmationHeight

			confirmationHeight, err := confirmationHeightForUtxo(
				confirmationTipHeight, utxo,
			)
			if err != nil {
				return err
			}

			if deposit.ConfirmationHeight == confirmationHeight {
				return nil
			}

			deposit.ConfirmationHeight = confirmationHeight

			err = m.cfg.Store.UpdateDeposit(ctx, deposit)
			if err != nil {
				deposit.ConfirmationHeight = previousConfirmationHeight

				return err
			}

			return nil
		}()
		if err != nil {
			return err
		}
	}

	return nil
}

// syncActiveDeposits reconciles the live active set with lnd's current wallet
// view. Known Deposited records that are visible but inactive become active
// again, and active Deposited records that are no longer wallet-visible are
// removed from the live set unless held by an in-flight withdrawal. The DB
// record is left untouched as historical evidence that the outpoint was once
// detected.
func (m *Manager) syncActiveDeposits(ctx context.Context,
	utxos []*lnwallet.Utxo) error {

	currentUtxos := make(map[wire.OutPoint]struct{}, len(utxos))
	for _, utxo := range utxos {
		currentUtxos[utxo.OutPoint] = struct{}{}
	}

	type deactivatedDeposit struct {
		outpoint wire.OutPoint
		fsm      *FSM
	}

	toActivate := make([]*Deposit, 0, len(utxos))
	var toDeactivate []deactivatedDeposit
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		toDeactivate = make(
			[]deactivatedDeposit, 0, len(m.activeDeposits),
		)

		for _, utxo := range utxos {
			deposit, ok := m.deposits[utxo.OutPoint]
			if !ok {
				continue
			}

			if _, active := m.activeDeposits[utxo.OutPoint]; active {
				continue
			}

			if !deposit.IsInState(Deposited) {
				continue
			}

			toActivate = append(toActivate, deposit)
		}

		for outpoint, fsm := range m.activeDeposits {
			if _, ok := currentUtxos[outpoint]; ok {
				continue
			}

			if m.activeDepositHolds[outpoint] > 0 {
				continue
			}

			if fsm == nil || fsm.deposit == nil {
				continue
			}

			if !fsm.deposit.IsInState(Deposited) {
				continue
			}

			delete(m.activeDeposits, outpoint)
			toDeactivate = append(toDeactivate, deactivatedDeposit{
				outpoint: outpoint,
				fsm:      fsm,
			})
		}
	}()

	for _, deactivated := range toDeactivate {
		deactivated.fsm.Stop()

		log.Infof("Removed vanished deposit %v from active set",
			deactivated.outpoint)
	}

	for _, deposit := range toActivate {
		if !deposit.IsInState(Deposited) {
			continue
		}

		err := m.startDepositFsm(ctx, deposit)
		if err != nil {
			m.removeActiveDeposit(deposit.OutPoint)

			return err
		}

		log.Infof("Reactivated visible deposit %v", deposit.OutPoint)
	}

	return nil
}

// filterNewDeposits filters the given utxos for new deposits that we haven't
// seen before.
func (m *Manager) filterNewDeposits(utxos []*lnwallet.Utxo) []*lnwallet.Utxo {
	m.mu.Lock()
	defer m.mu.Unlock()

	var newDeposits []*lnwallet.Utxo
	for _, utxo := range utxos {
		_, ok := m.deposits[utxo.OutPoint]
		if !ok {
			newDeposits = append(newDeposits, utxo)
		}
	}

	return newDeposits
}

// startDepositFsm creates a new state machine flow from the latest deposit to
// our static address.
func (m *Manager) startDepositFsm(ctx context.Context, deposit *Deposit) error {
	// Create a state machine for a given deposit.
	fsm, err := NewFSM(ctx, deposit, m.cfg, m.finalizedDepositChan, false)
	if err != nil {
		return err
	}

	// Send the start event to the state machine.
	go func() {
		err := fsm.SendEvent(ctx, OnStart, nil)
		if err != nil {
			log.Errorf("Error sending OnStart event: %v", err)
		}
	}()

	err = fsm.DefaultObserver.WaitForState(ctx, time.Minute, Deposited)
	if err != nil {
		return err
	}

	// Add the FSM to the active FSMs map.
	m.mu.Lock()
	m.activeDeposits[deposit.OutPoint] = fsm
	m.mu.Unlock()

	return nil
}

// GetActiveDepositsInState returns active deposits in the requested state.
// Deposited inputs held by a withdrawal are excluded from new coin selection.
func (m *Manager) GetActiveDepositsInState(stateFilter fsm.StateType) (
	[]*Deposit, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	var deposits []*Deposit
	for _, fsm := range m.activeDeposits {
		deposits = append(deposits, fsm.deposit)
	}

	lockedDeposits := lockDeposits(deposits)
	defer unlockDeposits(lockedDeposits)

	filteredDeposits := make([]*Deposit, 0, len(deposits))
	for _, d := range deposits {
		if stateFilter == Deposited && m.activeDepositHolds[d.OutPoint] > 0 {
			continue
		}

		if !d.isInStateNoLock(stateFilter) {
			continue
		}

		filteredDeposits = append(filteredDeposits, d)
	}

	sort.Slice(filteredDeposits, func(i, j int) bool {
		return filteredDeposits[i].GetConfirmationHeightNoLock() <
			filteredDeposits[j].GetConfirmationHeightNoLock()
	})

	return filteredDeposits, nil
}

// HoldActiveDeposits temporarily prevents wallet reconciliation from removing
// the selected active deposits. A withdrawal must acquire the hold before
// publication and release it after its existing bookkeeping, on every return
// path. No mutex is held during publication, and no state is persisted or
// transitioned by a hold. Held Deposited inputs are excluded from new spending
// selections and block notifications, so retaining them does not start a
// competing expiry sweep. Normal expiry checks resume on the next block after
// release. Notifications for other deposit states remain unchanged.
//
// Acquisition is all-or-nothing with respect to reconciliation. The returned
// release function is idempotent; overlapping holds remain effective until
// all callers release them.
func (m *Manager) HoldActiveDeposits(outpoints []wire.OutPoint) (func(), error) {
	if err := CheckDuplicates(outpoints); err != nil {
		return nil, err
	}
	outpoints = slices.Clone(outpoints)

	m.mu.Lock()
	defer m.mu.Unlock()

	for _, outpoint := range outpoints {
		if sm := m.activeDeposits[outpoint]; sm == nil {
			return nil, fmt.Errorf("deposit %v is no longer active",
				outpoint)
		}
	}
	for _, outpoint := range outpoints {
		m.activeDepositHolds[outpoint]++
	}

	return sync.OnceFunc(func() {
		m.mu.Lock()
		defer m.mu.Unlock()

		for _, outpoint := range outpoints {
			if m.activeDepositHolds[outpoint] == 1 {
				delete(m.activeDepositHolds, outpoint)
			} else {
				m.activeDepositHolds[outpoint]--
			}
		}
	}), nil
}

// AllOutpointsActiveDeposits checks if all deposits referenced by the outpoints
// are in our in-mem active deposits map and in the specified state. If
// fsm.EmptyState is set as targetState all deposits are returned regardless of
// their state. Deposited selections exclude inputs held by a withdrawal. Each
// existent deposit is locked during the check.
func (m *Manager) AllOutpointsActiveDeposits(outpoints []wire.OutPoint,
	targetState fsm.StateType) ([]*Deposit, bool) {

	if CheckDuplicates(outpoints) != nil {
		return nil, false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	_, deposits := m.toActiveDeposits(&outpoints)
	if deposits == nil {
		return nil, false
	}

	// If the targetState is empty we return all active deposits regardless
	// of state.
	if targetState == fsm.EmptyState {
		return deposits, true
	}

	lockedDeposits := lockDeposits(deposits)
	defer unlockDeposits(lockedDeposits)
	for _, d := range deposits {
		if targetState == Deposited && m.activeDepositHolds[d.OutPoint] > 0 {
			return nil, false
		}

		if !d.isInStateNoLock(targetState) {
			return nil, false
		}
	}

	return deposits, true
}

// AllStringOutpointsActiveDeposits converts outpoint strings of format txid:idx
// to wire outpoints and checks if all deposits referenced by the outpoints are
// active and in the specified state. If fsm.EmptyState is referenced as
// stateFilter all deposits are returned regardless of their state.
func (m *Manager) AllStringOutpointsActiveDeposits(outpoints []string,
	stateFilter fsm.StateType) ([]*Deposit, bool) {

	outPoints := make([]wire.OutPoint, len(outpoints))
	for i, o := range outpoints {
		op, err := wire.NewOutPointFromString(o)
		if err != nil {
			return nil, false
		}

		outPoints[i] = *op
	}

	return m.AllOutpointsActiveDeposits(outPoints, stateFilter)
}

// TransitionDeposits allows a caller to transition a set of deposits to a new
// state. The deposits are identified by their outpoints: the transition always
// applies to, locks and checks the manager's own deposit objects, which the
// deposit state machines update, even if the caller holds copies, for example
// deposits loaded from the store. Deposits that are already in the expected
// final state are left untouched, so that retrying a transition that was
// applied before is harmless.
// Caveat: The action triggered by the state transitions should not compute
// heavy things or call external endpoints that can block for a long time as
// this function blocks until the expectedFinalState is reached. The default
// timeout for the transition is set to DefaultTransitionTimeout.
func (m *Manager) TransitionDeposits(ctx context.Context, deposits []*Deposit,
	event fsm.EventType, expectedFinalState fsm.StateType) error {

	return m.transitionDeposits(
		ctx, deposits, event, expectedFinalState, nil,
	)
}

// LockDepositsForSwap moves the deposits to LoopingIn and records the swap
// on them. It fails if a deposit is already looping in.
func (m *Manager) LockDepositsForSwap(ctx context.Context, deposits []*Deposit,
	swapHash lntypes.Hash) error {

	return m.transitionDeposits(
		ctx, deposits, OnLoopInInitiated, LoopingIn, &swapHash,
	)
}

// ReleaseDepositsForSwap moves the deposits that are still looping in for the
// swap back to Deposited and leaves the others alone, since another loop-in,
// a withdrawal or a channel open may have taken them.
func (m *Manager) ReleaseDepositsForSwap(ctx context.Context,
	deposits []*Deposit, swapHash lntypes.Hash) error {

	outpoints, err := depositOutpoints(deposits)
	if err != nil {
		return err
	}

	m.mu.Lock()
	stateMachines := make([]*FSM, 0, len(outpoints))
	activeDeposits := make([]*Deposit, 0, len(outpoints))
	for _, o := range outpoints {
		sm, ok := m.activeDeposits[o]
		if !ok {
			log.Debugf("Not releasing inactive deposit %v for "+
				"swap %v", o, swapHash)

			continue
		}

		stateMachines = append(stateMachines, sm)
		activeDeposits = append(activeDeposits, m.deposits[o])
	}
	m.mu.Unlock()

	lockedDeposits := lockDeposits(activeDeposits)
	defer unlockDeposits(lockedDeposits)

	for i, sm := range stateMachines {
		d := activeDeposits[i]
		ownedBySwap := d.SwapHash != nil && *d.SwapHash == swapHash
		if !d.isInStateNoLock(LoopingIn) || !ownedBySwap {
			log.Infof("Not releasing deposit %v in state %v for "+
				"swap %v: it is no longer looping in for it",
				d.OutPoint, d.getStateNoLock(), swapHash)

			continue
		}

		err = sm.SendEvent(ctx, fsm.OnError, nil)
		if err != nil {
			return err
		}

		err = sm.DefaultObserver.WaitForState(
			ctx, DefaultTransitionTimeout, Deposited,
		)
		if err != nil {
			return err
		}
	}

	return nil
}

// depositOutpoints returns the deposits' outpoints, rejecting nil deposits
// and duplicates.
func depositOutpoints(deposits []*Deposit) ([]wire.OutPoint, error) {
	outpoints := make([]wire.OutPoint, len(deposits))
	for i, d := range deposits {
		if d == nil {
			return nil, fmt.Errorf("nil deposit at index %d", i)
		}

		outpoints[i] = d.OutPoint
	}
	if err := CheckDuplicates(outpoints); err != nil {
		return nil, fmt.Errorf("duplicate deposit outpoint: %w", err)
	}

	return outpoints, nil
}

// transitionDeposits implements TransitionDeposits. A non-nil swapHash locks
// the deposits for that loop-in.
func (m *Manager) transitionDeposits(ctx context.Context, deposits []*Deposit,
	event fsm.EventType, expectedFinalState fsm.StateType,
	swapHash *lntypes.Hash) error {

	outpoints, err := depositOutpoints(deposits)
	if err != nil {
		return err
	}

	m.mu.Lock()
	outpoints = m.withoutFinishedDeposits(outpoints, expectedFinalState)
	stateMachines, activeDeposits := m.toActiveDeposits(&outpoints)
	m.mu.Unlock()

	// Every deposit already reached the final state.
	if len(outpoints) == 0 {
		return nil
	}

	if stateMachines == nil {
		return fmt.Errorf("deposits not found in active deposits")
	}

	// The state machines update the manager's deposit objects without
	// locking them for these events, so lock exactly those objects.
	lockedDeposits := lockDeposits(activeDeposits)
	defer unlockDeposits(lockedDeposits)
	for _, deposit := range activeDeposits {
		// A deposit that already reached the expected final state is
		// skipped below.
		if deposit.isInFinalStateNoLock() &&
			!deposit.isInStateNoLock(expectedFinalState) {

			return fmt.Errorf("deposit %v is no longer active in "+
				"state %v", deposit.OutPoint,
				deposit.getStateNoLock())
		}

		// Each loop-in locks its deposits once, so a deposit that is
		// already looping in belongs to another swap or to none.
		if swapHash != nil && deposit.isInStateNoLock(LoopingIn) {
			return fmt.Errorf("deposit %v is already looping in",
				deposit.OutPoint)
		}
	}

	// recordSwap records the loop-in on a deposit.
	recordSwap := func(d *Deposit) {
		if swapHash != nil && d.isInStateNoLock(expectedFinalState) {
			hash := *swapHash
			d.SwapHash = &hash
			d.recoveredTimeout = false
		}
	}

	for i, sm := range stateMachines {
		d := activeDeposits[i]
		if d.isInStateNoLock(expectedFinalState) {
			continue
		}

		err = sm.SendEvent(ctx, event, nil)
		if err != nil {
			return err
		}

		// Record the swap before waiting, so a failed wait still
		// leaves the deposit releasable.
		recordSwap(d)

		err = sm.DefaultObserver.WaitForState(
			ctx, DefaultTransitionTimeout, expectedFinalState,
		)
		if err != nil {
			return err
		}
	}

	return nil
}

// withoutFinishedDeposits returns the outpoints without the inactive deposits
// that are already in expectedFinalState, if that is a final state. Deposits
// leave the active set once they are final, so after an interrupted
// transition, for example by a restart, the deposits that it already moved
// are no longer active. They are done, and only the others are transitioned.
// The caller must hold m.mu.
func (m *Manager) withoutFinishedDeposits(outpoints []wire.OutPoint,
	expectedFinalState fsm.StateType) []wire.OutPoint {

	if !isFinalState(expectedFinalState) {
		return outpoints
	}

	remaining := make([]wire.OutPoint, 0, len(outpoints))
	for _, o := range outpoints {
		_, active := m.activeDeposits[o]
		d, known := m.deposits[o]
		if !active && known && d.IsInState(expectedFinalState) {
			log.Debugf("Deposit %v is already in state %v", o,
				expectedFinalState)

			continue
		}

		remaining = append(remaining, o)
	}

	return remaining
}

// RestoreLoopInClaim repairs a legacy ownership mapping in memory before
// recovered swaps or new requests can release the deposit.
func (m *Manager) RestoreLoopInClaim(ctx context.Context,
	deposits []*Deposit, swapHash lntypes.Hash) error {

	if err := ctx.Err(); err != nil {
		return err
	}
	outpoints, err := depositOutpoints(deposits)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, active := m.toActiveDeposits(&outpoints)
	if active == nil {
		return errors.New("cannot restore an inactive loop-in deposit")
	}
	locked := lockDeposits(active)
	defer unlockDeposits(locked)
	for _, d := range active {
		if !d.isInStateNoLock(LoopingIn) {
			return fmt.Errorf("deposit %v is no longer looping in", d.OutPoint)
		}
	}
	for _, d := range active {
		d.SwapHash = new(swapHash)
		d.recoveredTimeout = false
	}
	return nil
}

// ClaimHtlcTimeoutDeposits records the swap as the owner of deposits that its
// confirmed htlc tx spent and that are locked for its htlc timeout sweep. It
// also clears the restored timeout mark of each deposit. It fails without
// changing any deposit if one of them is not active or not in
// SweepHtlcTimeout, for example because another swap completed with it.
func (m *Manager) ClaimHtlcTimeoutDeposits(ctx context.Context,
	deposits []*Deposit, swapHash lntypes.Hash) error {

	if err := ctx.Err(); err != nil {
		return err
	}
	outpoints, err := depositOutpoints(deposits)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, active := m.toActiveDeposits(&outpoints)
	if active == nil {
		return errors.New("cannot claim an inactive htlc timeout " +
			"deposit")
	}
	locked := lockDeposits(active)
	defer unlockDeposits(locked)
	for _, d := range active {
		if !d.isInStateNoLock(SweepHtlcTimeout) {
			return fmt.Errorf("deposit %v is not locked for an "+
				"htlc timeout sweep", d.OutPoint)
		}
	}
	for _, d := range active {
		// The confirmed htlc tx identifies the owner, so a restored
		// timeout is no longer ambiguous.
		d.recoveredTimeout = false
		if d.SwapHash == nil || *d.SwapHash != swapHash {
			d.SwapHash = new(swapHash)
		}
	}
	return nil
}

// GetLoopInClaim returns the current owner of an active loop-in or timeout.
func (m *Manager) GetLoopInClaim(outpoint wire.OutPoint) (lntypes.Hash, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sm := m.activeDeposits[outpoint]
	if sm == nil {
		return lntypes.Hash{}, false
	}
	d := sm.deposit
	d.Lock()
	defer d.Unlock()
	if d.SwapHash == nil || d.recoveredTimeout ||
		!(d.isInStateNoLock(LoopingIn) || d.isInStateNoLock(SweepHtlcTimeout)) {

		return lntypes.Hash{}, false
	}
	return *d.SwapHash, true
}

// ClearLoopInClaim retains an ambiguous startup lock while preventing any
// recovered swap from releasing it.
func (m *Manager) ClearLoopInClaim(outpoint wire.OutPoint) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sm := m.activeDeposits[outpoint]; sm != nil {
		sm.deposit.Lock()
		defer sm.deposit.Unlock()
		sm.deposit.SwapHash = nil
	}
}

// lockDeposits locks deposits in canonical outpoint order and returns the
// ordered slice that must be passed to unlockDeposits.
func lockDeposits(deposits []*Deposit) []*Deposit {
	lockedDeposits := append([]*Deposit(nil), deposits...)
	sort.Slice(lockedDeposits, func(i, j int) bool {
		return lockedDeposits[i].OutPoint.String() <
			lockedDeposits[j].OutPoint.String()
	})

	for _, d := range lockedDeposits {
		d.Lock()
	}

	return lockedDeposits
}

// unlockDeposits unlocks deposits in reverse lock order.
func unlockDeposits(deposits []*Deposit) {
	for i := len(deposits) - 1; i >= 0; i-- {
		d := deposits[i]
		d.Unlock()
	}
}

// removeActiveDeposit removes and stops the FSM for an active outpoint.
func (m *Manager) removeActiveDeposit(outpoint wire.OutPoint) {
	m.mu.Lock()
	fsm, ok := m.activeDeposits[outpoint]
	if ok {
		delete(m.activeDeposits, outpoint)
	}
	m.mu.Unlock()

	if ok {
		fsm.Stop()
	}
}

// GetAllDeposits returns all known deposits from the database.
func (m *Manager) GetAllDeposits(ctx context.Context) ([]*Deposit, error) {
	return m.cfg.Store.AllDeposits(ctx)
}

// GetVisibleDeposits returns deposits that should be exposed through normal
// user-facing views. The database can contain historical Deposited rows whose
// outpoints are no longer present in lnd's current wallet view, for example
// after replacement or reorg. Once the manager has recovered its live cache,
// plain Deposited records are only visible while their outpoint is in the
// active set.
func (m *Manager) GetVisibleDeposits(ctx context.Context) ([]*Deposit, error) {
	deposits, err := m.cfg.Store.AllDeposits(ctx)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	return m.visibleDepositsLocked(deposits), nil
}

// GetVisibleAddressDeposits returns a page of addresses, applying the normal
// visibility rules to their deposits when those are requested.
func (m *Manager) GetVisibleAddressDeposits(ctx context.Context, labels []string,
	afterID, limit int32, includeDeposits bool) ([]AddressDeposits, int32,
	error) {

	groups, nextID, err := m.cfg.Store.AddressDeposits(
		ctx, labels, afterID, limit, includeDeposits,
	)
	if err != nil || !includeDeposits {
		return groups, nextID, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range groups {
		groups[i].Deposits = m.visibleDepositsLocked(groups[i].Deposits)
	}
	return groups, nextID, nil
}

func (m *Manager) visibleDepositsLocked(deposits []*Deposit) []*Deposit {
	liveCacheReady := len(m.deposits) > 0
	filtered := make([]*Deposit, 0, len(deposits))
	for _, d := range deposits {
		if liveCacheReady && d.IsInState(Deposited) {
			if _, ok := m.activeDeposits[d.OutPoint]; !ok {
				continue
			}
		}

		filtered = append(filtered, d)
	}

	return filtered
}

// UpdateDeposit overrides all fields of the deposit with given ID in the store.
func (m *Manager) UpdateDeposit(ctx context.Context, d *Deposit) error {
	d.Lock()
	defer d.Unlock()

	return m.cfg.Store.UpdateDeposit(ctx, d)
}

// toActiveDeposits converts a list of outpoints to a list of FSMs and deposits.
// The caller should call mu.Lock() before calling this function.
func (m *Manager) toActiveDeposits(outpoints *[]wire.OutPoint) ([]*FSM,
	[]*Deposit) {

	fsms := make([]*FSM, 0, len(*outpoints))
	deposits := make([]*Deposit, 0, len(*outpoints))
	for _, o := range *outpoints {
		sm, ok := m.activeDeposits[o]
		if !ok {
			return nil, nil
		}

		fsms = append(fsms, sm)
		deposits = append(deposits, m.deposits[o])
	}

	return fsms, deposits
}

// DepositsForOutpoints returns all deposits that are behind the given
// outpoints.
func (m *Manager) DepositsForOutpoints(ctx context.Context,
	outpoints []string, ignoreUnknown bool) ([]*Deposit, error) {

	// Check for duplicates.
	existingOutpoints := make(map[string]struct{}, len(outpoints))
	for i, o := range outpoints {
		if _, ok := existingOutpoints[o]; ok {
			return nil, fmt.Errorf("duplicate outpoint %s "+
				"at index %d", o, i)
		}
		existingOutpoints[o] = struct{}{}
	}

	deposits := make([]*Deposit, 0, len(outpoints))
	for _, o := range outpoints {
		op, err := wire.NewOutPointFromString(o)
		if err != nil {
			return nil, err
		}

		deposit, err := m.cfg.Store.DepositForOutpoint(ctx, op.String())
		if err != nil {
			if ignoreUnknown && errors.Is(err, ErrDepositNotFound) {
				continue
			}
			return nil, err
		}

		deposits = append(deposits, deposit)
	}

	return deposits, nil
}
