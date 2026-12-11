package loopin

import (
	"context"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/loop"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/zpay32"
)

const (
	// DefaultLoopInOnChainCltvDelta is the time lock relative to current
	// block height that swap server will accept on the swap initiation
	// call.
	DefaultLoopInOnChainCltvDelta = 1000

	// DepositHtlcDelta is a safety buffer of blocks that needs to exist
	// between the deposit expiry height and the htlc expiry height.
	DepositHtlcDelta = 50
)

type (
	// ValidateLoopInContract validates the contract parameters against our
	// request.
	ValidateLoopInContract func(height int32, htlcExpiry int32) error
)

// AddressManager handles fetching of address parameters.
type AddressManager interface {
	// GetStaticAddressParameters returns the static address parameters.
	GetStaticAddressParameters(ctx context.Context) (*script.Parameters,
		error)

	// PrepareChangeAddress derives a fresh change key and script without
	// persisting the address or importing a wallet watch. It inherits the
	// distinct labels of the spent static address scripts, joined with ", ".
	PrepareChangeAddress(ctx context.Context,
		spentPkScripts [][]byte) (*address.AddressParameters, error)

	// ActivateChangeAddress persists and imports the prepared address before
	// the swap is stored or any spend signatures are released.
	ActivateChangeAddress(ctx context.Context,
		params *address.AddressParameters) error
}

// DepositManager handles the interaction of loop-ins with deposits.
type DepositManager interface {
	// RestoreLoopInClaim repairs only in-memory ownership during startup,
	// before recovered swaps or new requests can release the deposit.
	RestoreLoopInClaim(context.Context, []*deposit.Deposit,
		lntypes.Hash) error

	// ClaimHtlcTimeoutDeposits records the swap as the in-memory owner of
	// deposits that its confirmed htlc tx spent and that are locked for
	// its htlc timeout sweep.
	ClaimHtlcTimeoutDeposits(context.Context, []*deposit.Deposit,
		lntypes.Hash) error

	// GetLoopInClaim returns the current in-memory owner, including claims
	// made before persistence and ownership repairs made during startup.
	GetLoopInClaim(wire.OutPoint) (lntypes.Hash, bool)

	// ClearLoopInClaim prevents cleanup by any recovered swap from releasing
	// a deposit whose owner is ambiguous at startup. It retains its lock.
	ClearLoopInClaim(wire.OutPoint)

	// EnsureDepositsFresh reconciles active deposits with the wallet view.
	EnsureDepositsFresh(ctx context.Context) error

	// GetAllDeposits returns all known deposits from the database store.
	GetAllDeposits(ctx context.Context) ([]*deposit.Deposit, error)

	// AllStringOutpointsActiveDeposits returns all deposits that have the
	// given outpoints and are in the given state. If any of the outpoints
	// does not correspond to an active deposit, the function returns false.
	AllStringOutpointsActiveDeposits(outpoints []string,
		stateFilter fsm.StateType) ([]*deposit.Deposit, bool)

	// TransitionDeposits transitions the given deposits to the next state
	// based on the given event. It returns an error if the transition is
	// invalid.
	TransitionDeposits(ctx context.Context, deposits []*deposit.Deposit,
		event fsm.EventType, expectedFinalState fsm.StateType) error

	// LockDepositsForSwap moves the deposits to LoopingIn for the swap and
	// records the swap hash on them. It refuses deposits that are already
	// looping in. If it fails part way, the deposits it did lock have the
	// hash, so ReleaseDepositsForSwap can still release them.
	LockDepositsForSwap(ctx context.Context, deposits []*deposit.Deposit,
		swapHash lntypes.Hash) error

	// ReleaseDepositsForSwap moves the deposits still looping in for the
	// swap back to Deposited.
	ReleaseDepositsForSwap(ctx context.Context,
		deposits []*deposit.Deposit, swapHash lntypes.Hash) error

	// DepositsForOutpoints returns all deposits that behind the given
	// outpoints. If ignoreUnknown is false, the function returns an error
	// if any of the outpoints is not known, no error otherwise.
	DepositsForOutpoints(ctx context.Context, outpoints []string,
		ignoreUnknown bool) ([]*deposit.Deposit, error)

	// GetActiveDepositsInState returns all active deposits in the given
	// state.
	GetActiveDepositsInState(stateFilter fsm.StateType) ([]*deposit.Deposit,
		error)
}

// LoopInClaim contains the ownership metadata needed to reconcile a recovered
// deposit without loading the swap's keys, deposits and full update history.
type LoopInClaim struct {
	ID               int32
	SwapHash         lntypes.Hash
	DepositOutpoints []string
	State            fsm.StateType
}

// StaticAddressLoopInStore provides access to the static address loop-in DB.
type StaticAddressLoopInStore interface {
	// CreateLoopIn creates a loop-in record in the database.
	CreateLoopIn(ctx context.Context, loopIn *StaticAddressLoopIn) error

	// UpdateLoopIn updates a loop-in record in the database.
	UpdateLoopIn(ctx context.Context, loopIn *StaticAddressLoopIn) error

	// GetStaticAddressLoopInSwapsByStates returns all loop-ins with given
	// states.
	GetStaticAddressLoopInSwapsByStates(ctx context.Context,
		states []fsm.StateType) ([]*StaticAddressLoopIn, error)

	// GetPaidStaticAddressLoopInClaims returns only the metadata for paid
	// terminal swaps newer than afterID, including successful swaps whose
	// deposit write failed.
	GetPaidStaticAddressLoopInClaims(context.Context, int32) (
		[]LoopInClaim, error)

	// IsStored checks if the loop-in is already stored in the database.
	IsStored(ctx context.Context, swapHash lntypes.Hash) (bool, error)

	// RecordStaticAddressRiskDecision persists the server's
	// confirmation-risk decision for the loop-in identified by swapHash.
	RecordStaticAddressRiskDecision(ctx context.Context,
		swapHash lntypes.Hash, decision ConfirmationRiskDecision) error

	// GetLoopInByHash returns the loop-in swap with the given hash.
	GetLoopInByHash(ctx context.Context, swapHash lntypes.Hash) (
		*StaticAddressLoopIn, error)

	// SwapHashesForDepositIDs returns a map of swap hashes to deposit IDs
	// for the given deposit IDs.
	SwapHashesForDepositIDs(ctx context.Context,
		depositIDs []deposit.ID) (map[lntypes.Hash][]deposit.ID, error)

	// BatchMapDepositsToSwapHashes maps the given deposits to their swap
	// hashes in a single transaction.
	BatchMapDepositsToSwapHashes(ctx context.Context,
		depositsToHashes map[deposit.ID]lntypes.Hash) error
}

type QuoteGetter interface {
	// GetLoopInQuote returns a quote for a loop-in swap.
	GetLoopInQuote(ctx context.Context, amt btcutil.Amount,
		pubKey route.Vertex, lastHop *route.Vertex,
		routeHints [][]zpay32.HopHint, initiator string,
		numDeposits uint32, fast bool) (*loop.LoopInQuote, error)
}

// TxOutChecker checks outpoints against lnd's wallet transactions. This is
// lnd's wallet view, not the chain's UTXO set: lnd can miss or forget
// transactions that are valid on chain.
type TxOutChecker interface {
	// GetTxOuts returns entries for the requested outpoints that are
	// available and unspent. Missing entries are unavailable or spent.
	GetTxOuts(ctx context.Context, outpoints []wire.OutPoint) (
		map[wire.OutPoint]*wire.TxOut, error)

	// SpentByTxPayingTo reports whether a wallet transaction spends one of
	// the outpoints and has an output with the given pkScript. Only
	// unconfirmed transactions and transactions confirmed at or above
	// startHeight are considered.
	SpentByTxPayingTo(ctx context.Context, outpoints []wire.OutPoint,
		pkScript []byte, startHeight int32) (bool, error)

	// ConfirmedSpendingTx returns a confirmed wallet transaction that
	// spends the outpoint, or nil if there is none. Only transactions
	// confirmed at or above startHeight are considered.
	ConfirmedSpendingTx(ctx context.Context, outpoint wire.OutPoint,
		startHeight int32) (*wire.MsgTx, error)
}

// depositSpendChecker supplements availability with positive proof that an
// original input was confirmed in a transaction that does not fund this HTLC.
type depositSpendChecker interface {
	CheckDepositSpend(context.Context, []wire.OutPoint, []byte, []*wire.MsgTx) (
		map[wire.OutPoint]*wire.TxOut, bool, error)
}

type NotificationManager interface {
	// SubscribeStaticLoopInSweepRequests subscribes to the static loop in
	// sweep requests. These are sent by the server to the client to request
	// a sweep of a static loop in that has been finished.
	SubscribeStaticLoopInSweepRequests(ctx context.Context,
	) <-chan *swapserverrpc.ServerStaticLoopInSweepNotification

	// SubscribeStaticLoopInRiskAccepted subscribes to static loop in risk
	// accepted notifications. These are sent by the server after the selected
	// deposits are accepted by confirmation risk tracking.
	SubscribeStaticLoopInRiskAccepted(
		ctx context.Context, swapHash lntypes.Hash,
	) <-chan *swapserverrpc.ServerStaticLoopInRiskAcceptedNotification

	// SubscribeStaticLoopInRiskRejected subscribes to static loop in risk
	// rejected notifications. These are sent by the server if it aborts the
	// confirmation risk wait before payment.
	SubscribeStaticLoopInRiskRejected(
		ctx context.Context, swapHash lntypes.Hash,
	) <-chan *swapserverrpc.ServerStaticLoopInRiskRejectedNotification
}
