package deposit

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/loop/fsm"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// activeDepositInState adds an active deposit in the given state to m.
func activeDepositInState(m *Manager, index byte,
	state fsm.StateType) *Deposit {

	d := heldDeposit(m, index)
	d.SetState(state)
	sm := m.activeDeposits[d.OutPoint]
	sm.StateMachine = fsm.NewStateMachineWithState(
		sm.DepositStatesV0(), state, DefaultObserverSize,
	)
	sm.ActionEntryFunc = sm.updateDeposit

	return d
}

// inactiveDepositInState adds a deposit in the given state to m that has no
// state machine, like a final deposit after a restart.
func inactiveDepositInState(m *Manager, index byte,
	state fsm.StateType) *Deposit {

	d := &Deposit{
		Hash:               chainhash.Hash{index},
		ConfirmationHeight: 1,
	}
	d.SetState(state)
	m.deposits[d.OutPoint] = d

	return d
}

// newTransitionTestManager returns a manager whose store accepts updates.
func newTransitionTestManager(t *testing.T) (*Manager, *mockStore) {
	t.Helper()

	store := new(mockStore)
	store.On("UpdateDeposit", mock.Anything, mock.Anything).Return(nil)

	return NewManager(&ManagerConfig{Store: store}), store
}

// storeCopy returns a copy of d with only its outpoint, like the deposits
// that a loop-in loads from the store.
func storeCopy(d *Deposit) *Deposit {
	return &Deposit{OutPoint: d.OutPoint}
}

// TestTransitionDepositsResumesAfterRestart checks that a transition to a
// final state, which a restart interrupted after it moved some deposits, can
// be retried with all deposits. The deposits that already reached the final
// state are no longer active and are skipped.
func TestTransitionDepositsResumesAfterRestart(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	m, store := newTransitionTestManager(t)

	done := inactiveDepositInState(m, 1, LoopedIn)
	pending := activeDepositInState(m, 2, LoopingIn)

	err := m.TransitionDeposits(
		ctx, []*Deposit{storeCopy(done), storeCopy(pending)},
		OnLoopedIn, LoopedIn,
	)
	require.NoError(t, err)
	require.Equal(t, LoopedIn, done.GetState())
	require.Equal(t, LoopedIn, pending.GetState())

	// Only the pending deposit was written.
	store.AssertNumberOfCalls(t, "UpdateDeposit", 1)
	store.AssertCalled(t, "UpdateDeposit", mock.Anything, pending)
}

// TestTransitionDepositsAllFinished checks that retrying a transition whose
// deposits all reached the final state succeeds without changing them.
func TestTransitionDepositsAllFinished(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	m, store := newTransitionTestManager(t)

	first := inactiveDepositInState(m, 1, LoopedIn)
	second := inactiveDepositInState(m, 2, LoopedIn)

	err := m.TransitionDeposits(
		ctx, []*Deposit{storeCopy(first), storeCopy(second)},
		OnLoopedIn, LoopedIn,
	)
	require.NoError(t, err)
	store.AssertNotCalled(t, "UpdateDeposit", mock.Anything, mock.Anything)
}

// TestTransitionDepositsActiveFinished checks that an active deposit that
// already reached the expected final state, before the manager removed it
// from the active set, is skipped.
func TestTransitionDepositsActiveFinished(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	m, store := newTransitionTestManager(t)

	done := activeDepositInState(m, 1, LoopedIn)
	pending := activeDepositInState(m, 2, LoopingIn)

	err := m.TransitionDeposits(
		ctx, []*Deposit{storeCopy(done), storeCopy(pending)},
		OnLoopedIn, LoopedIn,
	)
	require.NoError(t, err)
	require.Equal(t, LoopedIn, pending.GetState())
	store.AssertNumberOfCalls(t, "UpdateDeposit", 1)
}

// TestTransitionDepositsRejectsOtherFinalState checks that a deposit in
// another final state still fails the transition, active or not, and that
// no deposit is changed.
func TestTransitionDepositsRejectsOtherFinalState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		other func(*Manager) *Deposit
	}{
		{
			name: "inactive",
			other: func(m *Manager) *Deposit {
				return inactiveDepositInState(m, 1, Withdrawn)
			},
		},
		{
			name: "active",
			other: func(m *Manager) *Deposit {
				return activeDepositInState(m, 1, Withdrawn)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			m, store := newTransitionTestManager(t)

			other := test.other(m)
			pending := activeDepositInState(m, 2, LoopingIn)

			err := m.TransitionDeposits(
				ctx, []*Deposit{
					storeCopy(other), storeCopy(pending),
				}, OnLoopedIn, LoopedIn,
			)
			require.Error(t, err)
			require.Equal(t, Withdrawn, other.GetState())
			require.Equal(t, LoopingIn, pending.GetState())
			store.AssertNotCalled(
				t, "UpdateDeposit", mock.Anything, mock.Anything,
			)
		})
	}
}

// TestTransitionDepositsUnknownOutpoint checks that an outpoint the manager
// doesn't know still fails the transition.
func TestTransitionDepositsUnknownOutpoint(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	m, _ := newTransitionTestManager(t)

	pending := activeDepositInState(m, 2, LoopingIn)
	unknown := &Deposit{Hash: chainhash.Hash{9}}

	err := m.TransitionDeposits(
		ctx, []*Deposit{storeCopy(unknown), storeCopy(pending)},
		OnLoopedIn, LoopedIn,
	)
	require.ErrorContains(t, err, "deposits not found in active deposits")
	require.Equal(t, LoopingIn, pending.GetState())
}

// TestLockDepositsForSwapIgnoresInactiveLoopingIn checks that locking deposits
// for a loop-in, whose target state isn't final, never skips a deposit that
// isn't active.
func TestLockDepositsForSwapIgnoresInactiveLoopingIn(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	m, _ := newTransitionTestManager(t)

	inactive := inactiveDepositInState(m, 1, LoopingIn)

	err := m.LockDepositsForSwap(
		ctx, []*Deposit{storeCopy(inactive)}, releaseSwapA,
	)
	require.ErrorContains(t, err, "deposits not found in active deposits")
	require.Nil(t, swapHashOf(inactive))
}
