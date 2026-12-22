package reservation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightninglabs/loop/swapserverrpc"
	"google.golang.org/protobuf/proto"
)

var (
	ErrManagerStopped   = errors.New("reservation manager stopped")
	ErrReservationBusy  = errors.New("reservation is busy")
	ErrReservationLimit = errors.New("active reservation limit reached")
)

// ManagerConfig bounds node work and admission. Saved purchases resume even
// when they exceed MaxActiveReservations after a configuration change.
type ManagerConfig struct {
	FSM                   *Config
	RetryInterval         time.Duration
	CallTimeout           time.Duration
	MaxActiveReservations int
}

type managerRequest struct {
	ctx       context.Context
	id        ID
	selector  AssetSelector
	amount    uint64
	skipProbe bool
	create    bool
	event     fsm.EventType
	approval  *looprpc.ApproveAssetReservationRequest
	response  chan managerResponse
}

type managerResponse struct {
	reservation *Reservation
	err         error
}

// Manager restores purchases and owns one worker per live reservation.
// Its main loop owns the registry; workers serialize actions without holding
// a registry mutex across database, payment, or proof calls.
type Manager struct {
	cfg      ManagerConfig
	requests chan *managerRequest
	finished chan ID
	ready    chan struct{}
	done     chan struct{}
	started  atomic.Bool
}

// DiscoverAssets queries the server without starting a purchase worker.
func (m *Manager) DiscoverAssets(ctx context.Context) (
	[]*looprpc.ClientReservationAsset, error) {

	ctx, cancel := context.WithTimeout(ctx, m.cfg.CallTimeout)
	defer cancel()

	res, err := m.cfg.FSM.Server.DiscoverAssets(
		ctx, &swapserverrpc.DiscoverAssetsRequest{},
	)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, errors.New("missing discovery response")
	}
	var offers []*looprpc.ClientReservationAsset
	for _, item := range res.Assets {
		if item.GetName() == "" {
			return nil, errors.New("missing reservation asset name")
		}
		selector, err := ParseAssetSelector(
			item.GetAssetId(), item.GetGroupKey(),
		)
		if err != nil {
			return nil, err
		}
		id, group := selector.Bytes()
		offers = append(offers, &looprpc.ClientReservationAsset{
			Name: item.Name, AssetId: id, GroupKey: group,
		})
	}
	return offers, nil
}

// NewManager validates the services and limits and prepares the request queues.
// Call Run to restore saved reservations and start processing requests.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if err := cfg.FSM.Validate(); err != nil {
		return nil, err
	}
	if cfg.RetryInterval <= 0 || cfg.CallTimeout <= 0 ||
		cfg.MaxActiveReservations <= 0 {

		return nil, errors.New("invalid reservation manager limits")
	}
	return &Manager{
		cfg:      cfg,
		requests: make(chan *managerRequest),
		finished: make(chan ID),
		ready:    make(chan struct{}),
		done:     make(chan struct{}),
	}, nil
}

// Run restores unfinished reservations and starts their workers before accepting
// requests. MaxActiveReservations limits only new purchases; saved reservations
// always resume. This loop owns the worker registry and routes each command to
// the worker for its reservation.
//
// Run may be called once. Canceling ctx stops the workers and waits for them to
// exit. Their saved progress remains available to the next manager.
func (m *Manager) Run(ctx context.Context) error {
	if !m.started.CompareAndSwap(false, true) {
		return errors.New("reservation manager already started")
	}

	runCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
		close(m.done)
	}()

	readCtx, readCancel := context.WithTimeout(runCtx, m.cfg.CallTimeout)
	reservations, err := m.cfg.FSM.Store.GetReservations(readCtx, StateFilter{
		ActiveOnly: true,
	})
	readCancel()

	// One record that cannot be loaded must not stop recovery of every
	// other purchase, including paid ones and ready reservations being
	// watched. Report each such record and resume the rest.
	var invalid *InvalidReservationsError
	switch {
	case errors.As(err, &invalid):
		for id, err := range invalid.Invalid {
			m.cfg.FSM.NotifyAdmin(id, fmt.Errorf("cannot restore "+
				"reservation: %w", err))
		}

	case err != nil:
		return err
	}
	active := make(map[ID]chan *managerRequest)
	start := func(r *Reservation) error {
		machine, err := NewFSM(m.cfg.FSM, r)
		if err != nil {
			return err
		}
		id := r.ID
		commands := make(chan *managerRequest, 1)
		active[id] = commands
		workers.Go(func() { m.runFSM(runCtx, id, machine, commands) })
		return nil
	}
	for _, r := range reservations {
		if err := start(r); err != nil {
			m.cfg.FSM.NotifyAdmin(r.ID, fmt.Errorf(
				"cannot restore reservation: %w", err))
		}
	}

	// All existing non-final reservations restored. Signal ready to process
	// new reservation requests.
	close(m.ready)

	for {
		select {
		case <-runCtx.Done():
			return runCtx.Err()

		case id := <-m.finished:
			delete(active, id)

		case request := <-m.requests:
			if request.ctx.Err() != nil {
				request.response <- managerResponse{
					err: request.ctx.Err(),
				}
				continue
			}

			// NewPurchase takes this path, including retries of a saved ID.
			// Create a missing reservation or reuse its saved progress,
			// starting a worker only if needed. This request carries no FSM
			// event; approval and recovery commands go below.
			if request.create {
				// Creation and its snapshot read share one timeout.
				// Either the caller or manager shutdown can cancel
				// this work without canceling the caller's context.
				callCtx, callCancel := context.WithTimeout(
					request.ctx, m.cfg.CallTimeout,
				)
				stopCancel := context.AfterFunc(runCtx, callCancel)
				r, err := m.create(callCtx, request, len(active))

				if err == nil && !IsFinal(r.State) &&
					active[r.ID] == nil {

					err = start(r)
				}
				// Never return the worker's live reservation to a caller.
				if err == nil {
					r, err = m.Get(callCtx, request.id)
				}
				stopCancel()
				callCancel()
				request.response <- managerResponse{
					reservation: r,
					err:         err,
				}
				continue
			}

			// Route this command to the reservation's existing worker.
			// Missing or finalized reservations have no worker to receive it.
			worker := active[request.id]
			if worker == nil {
				request.response <- managerResponse{
					err: ErrNotFound,
				}
				continue
			}
			select {
			case worker <- request:

			default:
				request.response <- managerResponse{
					err: ErrReservationBusy,
				}
			}
		}
	}
}

// runFSM serializes commands and recovery. Each action can subscribe to its
// wake-up source after its bounded observation. A command interrupts that wait.
func (m *Manager) runFSM(ctx context.Context, id ID, machine *FSM,
	commands <-chan *managerRequest) {

	defer func() {
		select {
		case m.finished <- id:

		case <-ctx.Done():
		}

		// The registry no longer dispatches here. Answer anything queued
		// just before the final state instead of leaving its caller waiting.
		for {
			select {
			case pending := <-commands:
				pending.response <- managerResponse{
					err: ErrNotFound,
				}

			default:
				return
			}
		}
	}()

	retry := m.cfg.RetryInterval
	var request *managerRequest
	for ctx.Err() == nil {
		event := OnRecover
		var data fsm.EventContext
		if request != nil {
			event, data = request.event, request.approval
		}
		before := machine.reservation.State
		callCtx, cancel := context.WithTimeout(ctx, m.cfg.CallTimeout)
		err := machine.SendEvent(callCtx, event, data)
		cancel()
		if err == nil {
			err = machine.LastActionError
		}
		if err != nil && ctx.Err() == nil {
			log.ErrorS(ctx, "Reservation action will resume", err,
				"reservation_id", id)
		}
		final := IsFinal(machine.reservation.State)
		if request != nil || final {
			r, readErr := m.Get(ctx, id)
			if request != nil {
				if err == nil {
					err = readErr
				}
				request.response <- managerResponse{reservation: r, err: err}
				request = nil
			}
			if readErr == nil && IsFinal(r.State) {
				return
			}
		}

		if before != machine.reservation.State {
			retry = m.cfg.RetryInterval
		}
		if machine.wait != nil {
			request, err = waitForCommand(ctx, commands, machine.wait)
			if ctx.Err() != nil {
				return
			}
			if err == nil || request != nil {
				retry = m.cfg.RetryInterval
				continue
			}
			log.ErrorS(ctx, "Reservation subscription ended", err,
				"reservation_id", id)
		}

		// The server exposes quote and proof readiness through unary RPCs.
		// Retry those, and failed observations, with bounded backoff.
		timer := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case request = <-commands:
			timer.Stop()
			retry = m.cfg.RetryInterval
		case <-timer.C:
			retry = min(2*retry, 30*time.Second)
		}
	}
}

// waitForCommand joins the action's subscription before the next event can
// change the purchase. Commands and shutdown can interrupt even a quiet chain.
func waitForCommand(ctx context.Context, commands <-chan *managerRequest,
	watch func(context.Context) error) (*managerRequest, error) {

	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- watch(watchCtx) }()
	var request *managerRequest
	select {
	case err := <-done:
		return nil, err
	case request = <-commands:
	case <-ctx.Done():
	}
	stop()
	// Join the canceled watch. The command or shutdown takes precedence.
	<-done //nolint:errcheck
	return request, ctx.Err()
}

// create reuses a saved reservation when its asset and amount match the request.
// For a new ID, it checks the active limit, derives a client key, and saves the
// request and probe preference before a worker can ask for a quote. Run calls
// this method serially so concurrent requests cannot create duplicate purchases.
func (m *Manager) create(ctx context.Context, request *managerRequest,
	active int) (*Reservation, error) {

	r, err := m.cfg.FSM.Store.GetReservation(ctx, request.id)
	if err == nil {
		if r.selector() != request.selector || r.Amount != request.amount {
			return nil, ErrRequestConflict
		}
		return r, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if active >= m.cfg.MaxActiveReservations {
		return nil, ErrReservationLimit
	}
	key, err := m.cfg.FSM.Wallet.DeriveKey(ctx)
	if err != nil {
		return nil, err
	}
	if key == nil {
		return nil, errors.New("missing reservation client key")
	}
	r = &Reservation{
		ID:        request.id,
		ClientKey: *key,
		State:     RequestQuote,
		AssetID:   request.selector.AssetID,
		GroupKey:  request.selector.GroupKey,
		Amount:    request.amount,
		SkipProbe: request.skipProbe,
	}
	if err := m.cfg.FSM.Store.CreateReservation(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// WaitInitComplete waits until saved reservations have workers and Run can
// accept requests. Individual workers may still be recovering their purchases.
// Waiting ends if ctx is canceled or the manager stops before becoming ready.
func (m *Manager) WaitInitComplete(ctx context.Context) error {
	select {
	case <-m.done:
		return ErrManagerStopped

	case <-ctx.Done():
		return ctx.Err()

	case <-m.ready:
		return nil
	}
}

// submit waits for initialization, hands the request to Run, and waits for its
// reply. A buffered reply lets the worker finish if the caller stops waiting.
// Once a command is queued, canceling the caller's context may end this wait
// while the worker still processes the command under the manager's context.
func (m *Manager) submit(request *managerRequest) (*Reservation, error) {
	if err := m.WaitInitComplete(request.ctx); err != nil {
		return nil, err
	}
	request.response = make(chan managerResponse, 1)
	select {
	case <-request.ctx.Done():
		return nil, request.ctx.Err()

	case <-m.done:
		return nil, ErrManagerStopped

	case m.requests <- request:
	}
	select {
	case <-request.ctx.Done():
		return nil, request.ctx.Err()

	case <-m.done:
		return nil, ErrManagerStopped

	case result := <-request.response:
		return result.reservation, result.err
	}
}

// NewPurchase validates and saves a purchase, then returns its saved progress
// while a worker requests the quote. Reuse id after a lost response to retrieve
// the same reservation and client key; changing its asset or amount is rejected.
// skipProbe applies only to a new purchase. Payment requires separate approval.
func (m *Manager) NewPurchase(ctx context.Context, id ID, selector AssetSelector,
	amount uint64, skipProbe bool) (*Reservation, error) {

	if _, err := ParseAssetSelector(selector.Bytes()); err != nil {
		return nil, err
	}
	if id == (ID{}) || amount == 0 ||
		amount > math.MaxInt64 {

		return nil, errors.New("invalid reservation request")
	}
	return m.submit(&managerRequest{
		ctx:       ctx,
		id:        id,
		selector:  selector,
		amount:    amount,
		create:    true,
		skipProbe: skipProbe,
	})
}

// Approve copies the caller's consent and sends it to the reservation's worker.
// The FSM checks the quote hash and payment choices, then saves those choices
// with the state that permits payment. The reply reports progress after that
// attempt; the worker continues resolving payment and delivery afterward.
func (m *Manager) Approve(ctx context.Context, id ID,
	approval *looprpc.ApproveAssetReservationRequest) (*Reservation, error) {

	if approval == nil {
		return nil, errors.New("missing quote approval")
	}
	request := proto.Clone(approval).(*looprpc.ApproveAssetReservationRequest)
	return m.submit(&managerRequest{
		ctx:      ctx,
		id:       id,
		event:    OnApprove,
		approval: request,
	})
}

// Get loads one reservation from storage within CallTimeout. The returned
// snapshot is independent of the worker and may include a final state.
func (m *Manager) Get(ctx context.Context, id ID) (*Reservation, error) {
	readCtx, cancel := context.WithTimeout(ctx, m.cfg.CallTimeout)
	defer cancel()
	return m.cfg.FSM.Store.GetReservation(readCtx, id)
}

// List loads saved reservations matching the filter within CallTimeout. An
// empty filter includes final purchases. It reads storage directly,
// independently of the live worker registry.
func (m *Manager) List(ctx context.Context, filter StateFilter) (
	[]*Reservation, error) {

	readCtx, cancel := context.WithTimeout(ctx, m.cfg.CallTimeout)
	defer cancel()
	return m.cfg.FSM.Store.GetReservations(readCtx, filter)
}
