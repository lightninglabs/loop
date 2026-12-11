package withdraw

import (
	"context"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/script"
)

// AddressManager handles fetching of address parameters.
type AddressManager interface {
	// GetStaticAddressParameters returns the static address parameters.
	GetStaticAddressParameters(ctx context.Context) (*script.Parameters,
		error)

	// GetStaticAddress returns the deposit address for the given
	// client and server public keys.
	GetStaticAddress(ctx context.Context) (*script.StaticAddress, error)

	// NewChangeAddress derives and persists a fresh static address from the
	// change key family for this operation's change output. The change
	// address inherits the distinct labels of the spent static address
	// scripts, joined with ", ".
	NewChangeAddress(ctx context.Context,
		spentPkScripts [][]byte) (*address.AddressParameters, error)

	// GetParameters returns active static address parameters for a pkScript.
	GetParameters(pkScript []byte) *address.AddressParameters
}

type DepositManager interface {
	// EnsureDepositsFresh reconciles active deposits with the wallet view.
	EnsureDepositsFresh(ctx context.Context) error

	// HoldActiveDeposits prevents wallet reconciliation from removing the
	// selected deposits and defers their expiry while still Deposited,
	// until the returned release function is called.
	HoldActiveDeposits(outpoints []wire.OutPoint) (func(), error)

	// GetActiveDepositsInState returns all active deposits in the given
	// state.
	GetActiveDepositsInState(stateFilter fsm.StateType) ([]*deposit.Deposit,
		error)

	// AllOutpointsActiveDeposits returns all active deposits referenced by
	// the outpoints if every deposit is active and in the given state.
	AllOutpointsActiveDeposits(outpoints []wire.OutPoint,
		stateFilter fsm.StateType) ([]*deposit.Deposit, bool)

	// TransitionDeposits transitions the deposits with the given event and
	// waits until they reach the expected final state.
	TransitionDeposits(ctx context.Context, deposits []*deposit.Deposit,
		event fsm.EventType, expectedFinalState fsm.StateType) error

	// UpdateDeposit persists the current deposit fields.
	UpdateDeposit(ctx context.Context, d *deposit.Deposit) error
}
