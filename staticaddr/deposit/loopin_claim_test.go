package deposit

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestLoopInClaimOwnership protects a retry's pre-persistence claim from an
// older swap's cleanup, including when the deposit has no durable swap hash.
func TestLoopInClaimOwnership(t *testing.T) {
	h := newManagerTestContext(t)
	m := h.manager
	params, err := h.mockAddressManager.GetStaticAddressParameters(t.Context())
	require.NoError(t, err)
	d := &Deposit{
		Hash:          chainhash.Hash{31},
		AddressParams: params,
	}
	d.SetState(Deposited)
	sm, err := NewFSM(t.Context(), d, m.cfg, m.finalizedDepositChan, true)
	require.NoError(t, err)
	m.activeDeposits[d.OutPoint] = sm
	m.deposits[d.OutPoint] = d
	deposits := []*Deposit{d}
	a, b := lntypes.Hash{1}, lntypes.Hash{2}
	require.NoError(t, m.LockDepositsForSwap(t.Context(), deposits, a))
	require.Equal(t, a, *d.SwapHash)
	require.Equal(t, LoopingIn, d.GetState())
	require.NoError(t, m.ReleaseDepositsForSwap(t.Context(), deposits, a))
	require.NoError(t, m.LockDepositsForSwap(t.Context(), deposits, b))

	// B is not persisted yet. A repeated cleanup must neither release B nor
	// change its owner, even though both operations saw a nil durable hash.
	require.NoError(t, m.ReleaseDepositsForSwap(t.Context(), deposits, a))
	require.Equal(t, LoopingIn, d.GetState())
	owner, known := m.GetLoopInClaim(d.OutPoint)
	require.True(t, known)
	require.Equal(t, b, owner)
	require.Error(t, m.LockDepositsForSwap(t.Context(), deposits, a))
	require.NoError(t, m.ReleaseDepositsForSwap(t.Context(), deposits, b))
	require.Equal(t, Deposited, d.GetState())
	_, known = m.GetLoopInClaim(d.OutPoint)
	require.False(t, known)

	// An already reused deposit in another operation must stay untouched.
	require.NoError(t, m.LockDepositsForSwap(t.Context(), deposits, a))
	require.NoError(t, m.ReleaseDepositsForSwap(t.Context(), deposits, a))
	require.NoError(t, m.TransitionDeposits(t.Context(), deposits,
		OnWithdrawInitiated, Withdrawing))
	require.NoError(t, m.ReleaseDepositsForSwap(t.Context(), deposits, a))
	require.Equal(t, Withdrawing, d.GetState())
}

// TestClaimHtlcTimeoutDepositsClearsRecoveredTimeout checks that a restored
// timeout deposit that already has the claiming swap's hash gets a known owner
// after the claim.
func TestClaimHtlcTimeoutDepositsClearsRecoveredTimeout(t *testing.T) {
	h := newManagerTestContext(t)
	m := h.manager
	params, err := h.mockAddressManager.GetStaticAddressParameters(
		t.Context(),
	)
	require.NoError(t, err)
	a := lntypes.Hash{1}
	d := &Deposit{
		Hash:          chainhash.Hash{32},
		AddressParams: params,
		SwapHash:      new(a),
	}
	d.SetState(SweepHtlcTimeout)
	d.recoveredTimeout = true
	sm, err := NewFSM(t.Context(), d, m.cfg, m.finalizedDepositChan, true)
	require.NoError(t, err)
	m.activeDeposits[d.OutPoint] = sm
	m.deposits[d.OutPoint] = d

	// After a restart the owner of the timeout is unknown.
	_, known := m.GetLoopInClaim(d.OutPoint)
	require.False(t, known)

	require.NoError(t, m.ClaimHtlcTimeoutDeposits(
		t.Context(), []*Deposit{d}, a,
	))
	owner, known := m.GetLoopInClaim(d.OutPoint)
	require.True(t, known)
	require.Equal(t, a, owner)
}
