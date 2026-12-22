package reservation

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

func startClientManager(t *testing.T, cfg *Config,
	maxActiveReservations int) (*Manager, func()) {

	t.Helper()
	m, err := NewManager(ManagerConfig{
		FSM:                   cfg,
		RetryInterval:         10 * time.Millisecond,
		CallTimeout:           5 * time.Second,
		MaxActiveReservations: maxActiveReservations,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- m.Run(ctx) }()
	require.NoError(t, m.WaitInitComplete(t.Context()))
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-result:
			require.ErrorIs(t, err, context.Canceled)

		case <-time.After(2 * time.Second):
			t.Fatal("reservation manager did not stop")
		}
	})
	t.Cleanup(stop)
	return m, stop
}

func TestClientManagerDuplicateRequests(t *testing.T) {
	h := newClientHarness(t)
	h.store.Store = NewSqlStore(loopdb.NewTestDB(t).BaseDB)
	h.store.Store.(*SqlStore).clock = h.cfg.Clock
	m, stop := startClientManager(t, h.cfg, 1)
	ctx := t.Context()
	results := make(chan error, 4)
	var requests sync.WaitGroup
	for range 4 {
		requests.Go(func() {
			_, err := m.NewPurchase(ctx, h.id, AssetSelector{AssetID: [32]byte{2}}, 10000, false)
			results <- err
		})
	}
	requests.Wait()
	for range 4 {
		require.NoError(t, <-results)
	}
	require.Eventually(t, func() bool {
		r, err := m.Get(ctx, h.id)
		return err == nil && r.State == AwaitApproval
	}, 2*time.Second, time.Millisecond)
	_, err := m.NewPurchase(ctx, h.id, AssetSelector{AssetID: [32]byte{2}}, 10001, false)
	require.ErrorIs(t, err, ErrRequestConflict)
	_, err = m.NewPurchase(ctx, ID{9}, AssetSelector{AssetID: [32]byte{2}}, 10000, false)
	require.ErrorIs(t, err, ErrReservationLimit)
	reservations, err := m.List(ctx, StateFilter{})
	require.NoError(t, err)
	require.Len(t, reservations, 1)
	// An unapproved purchase expires without a caller canceling it.
	h.cfg.Clock.(*clock.TestClock).SetTime(time.Unix(h.quote.ExpiresAt, 0))
	require.Eventually(t, func() bool {
		r, err := m.Get(ctx, h.id)
		return err == nil && r.State == Canceled
	}, 2*time.Second, time.Millisecond)
	stop()
	require.Equal(t, 1, h.deriveCalls)
	require.Equal(t, 1, h.quotes)
	require.Zero(t, h.sends)
}

func TestClientManagerRestoresBeyondAdmissionLimit(t *testing.T) {
	h := newClientHarness(t)
	h.store.Store = NewSqlStore(loopdb.NewTestDB(t).BaseDB)
	h.store.Store.(*SqlStore).clock = h.cfg.Clock
	for _, id := range []ID{{1}, {2}} {
		r := testReservation()
		r.ID, r.State = id, AwaitApproval
		r.Quote = testPurchaseQuote(r)
		// These purchases already passed their probes. Recovery should
		// restore their workers without new node calls or state writes.
		r.Probes = ProbeResults{
			Main: ProbeSucceeded, CheckedAt: h.cfg.Clock.Now(),
		}
		require.NoError(t, h.store.CreateReservation(t.Context(), r))
	}
	m, stop := startClientManager(t, h.cfg, 1)
	for _, id := range []ID{{1}, {2}} {
		// An invalid approval must reach each restored worker and be
		// rejected by its FSM, proving recovery started both workers.
		r, err := m.Approve(t.Context(), id,
			&looprpc.ApproveAssetReservationRequest{})
		require.ErrorContains(t, err, "missing reservation approval")
		require.Equal(t, AwaitApproval, r.State)
	}
	_, err := m.NewPurchase(t.Context(), ID{3}, AssetSelector{AssetID: [32]byte{2}}, 10000, false)
	require.ErrorIs(t, err, ErrReservationLimit)
	stop()
	require.Zero(t, h.sends)
	require.Zero(t, h.quotes)
}

func TestClientManagerRecoveryFiltersCompleted(t *testing.T) {
	h := newClientHarness(t)
	db := loopdb.NewTestDB(t)
	h.store.Store = NewSqlStore(db.BaseDB)
	active := testReservation()
	active.Quote = testPurchaseQuote(active)
	require.NoError(t, h.store.CreateReservation(t.Context(), active))
	for i, state := range []fsm.StateType{
		QuoteFailed, QuoteRejected, Canceled, Expired,
	} {
		r := testReservation()
		r.ID, r.State = ID{byte(i + 2)}, state
		require.NoError(t, h.store.CreateReservation(t.Context(), r))
		// Loading these snapshots would fail validation. Recovery must
		// exclude them in the database, before decoding their quotes.
		_, err := db.ExecContext(t.Context(), `UPDATE asset_reservations
			SET quote = $1 WHERE reservation_id = $2`, []byte{0xff}, r.ID[:])
		require.NoError(t, err)
	}
	m, stop := startClientManager(t, h.cfg, 1)
	require.Eventually(t, func() bool {
		r, err := m.Get(t.Context(), active.ID)
		return err == nil && r.State == AwaitApproval
	}, 2*time.Second, time.Millisecond)
	rows, err := m.List(t.Context(), StateFilter{
		State: AwaitApproval,
	})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows, err = m.List(t.Context(), StateFilter{ActiveOnly: true})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	stop()
}

// TestClientManagerSkipsInvalidRecords checks that one active record that
// cannot be loaded, or whose saved state cannot be restored, is reported to
// the operator without stopping recovery of the others. Listing stays strict.
func TestClientManagerSkipsInvalidRecords(t *testing.T) {
	h := newClientHarness(t)
	db := loopdb.NewTestDB(t)
	h.store.Store = NewSqlStore(db.BaseDB)
	h.store.Store.(*SqlStore).clock = h.cfg.Clock
	var (
		mu       sync.Mutex
		notified = make(map[ID]error)
	)
	h.cfg.NotifyAdmin = func(id ID, err error) {
		mu.Lock()
		defer mu.Unlock()
		notified[id] = err
	}
	healthy, undecodable, unknownState := ID{1}, ID{2}, ID{3}
	for _, id := range []ID{healthy, undecodable, unknownState} {
		r := testReservation()
		r.ID, r.State = id, AwaitApproval
		r.Quote = testPurchaseQuote(r)
		r.Probes = ProbeResults{
			Main: ProbeSucceeded, CheckedAt: h.cfg.Clock.Now(),
		}
		require.NoError(t, h.store.CreateReservation(t.Context(), r))
	}
	_, err := db.ExecContext(t.Context(), `UPDATE asset_reservations
		SET quote = $1 WHERE reservation_id = $2`, []byte{0xff},
		undecodable[:])
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE asset_reservation_updates
		SET update_state = $1 WHERE reservation_id = $2`, "Unknown",
		unknownState[:])
	require.NoError(t, err)

	m, stop := startClientManager(t, h.cfg, 10)

	// The healthy purchase was restored: its worker rejects an invalid
	// approval through its FSM.
	r, err := m.Approve(t.Context(), healthy,
		&looprpc.ApproveAssetReservationRequest{})
	require.ErrorContains(t, err, "missing reservation approval")
	require.Equal(t, AwaitApproval, r.State)

	mu.Lock()
	require.Len(t, notified, 2)
	require.Contains(t, notified, undecodable)
	require.ErrorContains(t, notified[unknownState], "unknown client "+
		"reservation state")
	mu.Unlock()

	// Listing never hides an invalid record.
	_, err = m.List(t.Context(), StateFilter{ActiveOnly: true})
	var invalid *InvalidReservationsError
	require.ErrorAs(t, err, &invalid)
	stop()
	require.Zero(t, h.sends)
}

func TestClientManagerCancelsPendingNodeCalls(t *testing.T) {
	h := newClientHarness(t)
	h.blockQuote = true
	h.quoteStarted = make(chan struct{}, 1)
	_, stop := startClientManager(t, h.cfg, 1)
	select {
	case <-h.quoteStarted:

	case <-time.After(2 * time.Second):
		t.Fatal("quote call did not start")
	}
	stop()
	require.Zero(t, h.sends)
	r := h.record()
	require.Equal(t, RequestQuote, r.State)
}

func TestClientManagerSkipsProbeAcrossRestart(t *testing.T) {
	h := newClientHarness(t)
	h.store.Store = NewSqlStore(loopdb.NewTestDB(t).BaseDB)
	h.store.Store.(*SqlStore).clock = h.cfg.Clock
	h.blockQuote = true
	h.quoteStarted = make(chan struct{}, 1)
	m, stop := startClientManager(t, h.cfg, 1)
	_, err := m.NewPurchase(t.Context(), h.id, AssetSelector{AssetID: [32]byte{2}}, 10000, true)
	require.NoError(t, err)
	select {
	case <-h.quoteStarted:

	case <-time.After(2 * time.Second):
		t.Fatal("quote call did not start")
	}
	stop()
	require.True(t, h.record().SkipProbe)
	require.Empty(t, h.probeInvoices)

	// A restart before the quote arrives must retain the skip preference.
	h.blockQuote = false
	m, stop = startClientManager(t, h.cfg, 1)
	var r *Reservation
	require.Eventually(t, func() bool {
		r, err = m.Get(t.Context(), h.id)
		return err == nil && r.State == AwaitApproval
	}, 2*time.Second, time.Millisecond)
	require.True(t, r.SkipProbe)
	require.Equal(t, ProbeResults{}, r.Probes)
	require.Equal(t, AwaitApproval, r.State)
	require.Zero(t, r.MaxRouteFeeMsat)
	require.True(t, r.SkipProbe)

	a := testApproval(t, r)
	_, err = m.Approve(t.Context(), h.id, a)
	require.Error(t, err)
	r, err = m.Get(t.Context(), h.id)
	require.NoError(t, err)
	require.Nil(t, r.PaymentRequest)
	require.Equal(t, AwaitApproval, r.State)
	require.Zero(t, r.MaxRouteFeeMsat)
	require.True(t, r.SkipProbe)

	// Skipping alone cannot pay. The approval must explicitly accept the
	// missing probe, and storage must retain that consent for recovery.
	a.SkipProbe = true
	r, err = m.Approve(t.Context(), h.id, a)
	require.ErrorContains(t, err, "lost send reply")
	require.Equal(t, a.MaxRouteFeeMsat, r.MaxRouteFeeMsat)
	require.Equal(t, a.SkipProbe, r.SkipProbe)
	stop()
	require.Empty(t, h.probeInvoices)
	require.Equal(t, 1, h.sends)
	h.restart()
	h.event(OnRecover, nil)
	require.Equal(t, 1, h.sends)
	require.Empty(t, h.probeInvoices)
}

// blockedCreationWallet holds key derivation until its context is canceled.
type blockedCreationWallet struct {
	ReservationVerifier

	started chan struct{}
}

func (w *blockedCreationWallet) DeriveKey(ctx context.Context) (
	*keychain.KeyDescriptor, error) {

	close(w.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

// blockedSnapshotStore lets creation load an existing reservation, then holds
// the response snapshot read until its context is canceled.
type blockedSnapshotStore struct {
	Store

	started chan struct{}
	reads   int
}

func (s *blockedSnapshotStore) GetReservation(ctx context.Context,
	id ID) (*Reservation, error) {

	s.reads++
	if s.reads == 2 {
		close(s.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Store.GetReservation(ctx, id)
}

// TestClientManagerCancelsCreation checks shutdown while a new-purchase request
// is waiting on key derivation or the saved snapshot returned to its caller.
func TestClientManagerCancelsCreation(t *testing.T) {
	for _, phase := range []string{"key derivation", "snapshot read"} {
		t.Run(phase, func(t *testing.T) {
			h := newClientHarness(t)
			started := make(chan struct{})
			if phase == "key derivation" {
				h.store.Store = NewSqlStore(loopdb.NewTestDB(t).BaseDB)
				h.store.Store.(*SqlStore).clock = h.cfg.Clock
				h.cfg.Wallet = &blockedCreationWallet{
					ReservationVerifier: h.cfg.Wallet,
					started:             started,
				}
			} else {
				// A final reservation has no worker, so only the
				// creation request reads it during this test.
				r := h.record()
				r.State = Canceled
				require.NoError(t, h.store.UpdateReservation(t.Context(), r))
				h.cfg.Store = &blockedSnapshotStore{
					Store:   h.store,
					started: started,
				}
			}

			m, err := NewManager(ManagerConfig{
				FSM:                   h.cfg,
				RetryInterval:         time.Hour,
				CallTimeout:           5 * time.Second,
				MaxActiveReservations: 1,
			})
			require.NoError(t, err)
			runCtx, cancelRun := context.WithCancel(t.Context())
			requestCtx, cancelRequest := context.WithCancel(t.Context())
			done := make(chan struct{})
			var runErr error
			go func() {
				runErr = m.Run(runCtx)
				close(done)
			}()
			t.Cleanup(func() {
				cancelRequest()
				cancelRun()
				select {
				case <-done:

				case <-time.After(2 * time.Second):
					t.Error("reservation manager did not stop after cleanup")
				}
			})
			require.NoError(t, m.WaitInitComplete(t.Context()))
			response := make(chan error, 1)
			go func() {
				_, err := m.NewPurchase(
					requestCtx, h.id, AssetSelector{AssetID: [32]byte{2}}, 10000, false,
				)
				response <- err
			}()
			select {
			case <-started:

			case <-time.After(2 * time.Second):
				t.Fatal("creation call did not start")
			}

			cancelRun()
			select {
			case <-done:
				require.ErrorIs(t, runErr, context.Canceled)

			case <-time.After(time.Second):
				t.Fatal("shutdown did not cancel the creation call")
			}
			require.NoError(t, requestCtx.Err())
			select {
			case err := <-response:
				require.Error(t, err)

			case <-time.After(time.Second):
				t.Fatal("purchase caller did not return")
			}
		})
	}
}

// watchedPrepay lets the test disconnect a live subscription or deliver a
// settlement while the client is idle.
type watchedPrepay struct {
	Payments

	listening chan struct{}
	updates   chan error
}

func (p *watchedPrepay) WaitForPayment(ctx context.Context, _ *btcec.PublicKey,
	_ lntypes.Hash) error {

	select {
	case p.listening <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-p.updates:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestClientPrepayReconnect(t *testing.T) {
	h := newClientHarness(t)
	h.event(OnRecover, nil)
	h.approve()
	h.state(PayPrepay)
	p := &watchedPrepay{
		Payments: h, listening: make(chan struct{}), updates: make(chan error),
	}
	h.cfg.Payments = p
	m, stop := startClientManager(t, h.cfg, 1)
	waitForStream := func() {
		t.Helper()
		select {
		case <-p.listening:
		case <-time.After(2 * time.Second):
			t.Fatal("payment subscription did not start")
		}
	}
	waitForStream()
	reads := h.lookups
	require.Never(t, func() bool {
		select {
		case <-p.listening:
			return true
		default:
			return false
		}
	}, 50*time.Millisecond, time.Millisecond)
	require.Equal(t, reads, h.lookups)

	p.updates <- errors.New("router disconnected")
	waitForStream()
	require.Greater(t, h.lookups, reads)
	h.settle()
	p.updates <- nil
	require.Eventually(t, func() bool {
		r, err := m.Get(t.Context(), h.id)
		return err == nil && r.State == WaitForDelivery
	}, time.Second, time.Millisecond)
	stop()
	require.Equal(t, 1, h.sends)
}
