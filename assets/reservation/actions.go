package reservation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd/lnrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (f *FSM) selector() *swapserverrpc.AssetReservationSelector {
	return &swapserverrpc.AssetReservationSelector{
		Selector: &swapserverrpc.AssetReservationSelector_ReservationId{
			ReservationId: f.reservation.ID[:],
		},
	}
}

// hasExpiredQuote reports whether a saved quote exists and has expired.
func (f *FSM) hasExpiredQuote() bool {
	return f.reservation.Quote != nil &&
		f.cfg.Clock.Now().Unix() >= f.reservation.Quote.ExpiresAt
}

// RequestQuoteAction repeats the saved request ID after a lost reply.
func (f *FSM) RequestQuoteAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	// Stop after a failed write. Recovery must reload the saved reservation
	// before we make another server request.
	if f.persistErr != nil {
		return fsm.NoOp
	}

	r := f.reservation
	// Resume a saved quote, or cancel if it has expired.
	if r.Quote != nil {
		if f.hasExpiredQuote() {
			return OnCancel
		}

		return OnQuote
	}

	if !r.CreatedAt.IsZero() &&
		!f.cfg.Clock.Now().Before(r.CreatedAt.Add(time.Minute)) {

		return OnQuoteFailed
	}
	// Reuse the saved ID and key so a lost reply finds the same purchase.
	selector := r.selector()
	id, group := selector.Bytes()
	response, err := f.cfg.Server.QuoteAssetReservation(ctx,
		&swapserverrpc.QuoteAssetReservationRequest{
			ReservationId:   r.ID[:],
			AssetId:         id,
			GroupKey:        group,
			ProtocolVersion: selector.ProtocolVersion(),
			Amount:          r.Amount,
			ClientKey:       r.ClientKey.PubKey.SerializeCompressed(),
		},
	)
	if status.Code(err) == codes.OutOfRange {
		// Admission was refused before an invoice existed. Persist this
		// result so polling or restart cannot silently buy later.
		return OnQuoteRejected
	}
	if err != nil {
		return f.stayInState(err)
	}
	if response == nil || !bytes.Equal(response.ReservationId, r.ID[:]) {
		return OnQuoteFailed
	}
	if response.State ==
		swapserverrpc.AssetReservationStatus_ASSET_RESERVATION_CANCELED {

		return OnCancel
	}
	if response.Quote == nil {
		// The server has not supplied a quote yet. Stay here and retry.
		return fsm.NoOp
	}
	// Bind the terms to our request, then check the invoices and RFQ
	// before saving anything the user may later approve.
	if err := r.ValidateQuote(response.Quote); err != nil {
		return f.rejectQuote(err)
	}
	// Approval, especially with --yes, must not accept a reservation that
	// is too short-lived to use. ValidateQuote has already parsed the terms.
	terms, err := TermsFromRPC(response.Quote.Terms)
	if err != nil {
		return f.rejectQuote(err)
	}
	if err := f.cfg.LifetimeFloor.Check(terms); err != nil {
		return f.rejectQuote(err)
	}
	if err := f.cfg.Payments.ValidateQuote(ctx, response.Quote); err != nil {
		// The server repeats its saved quote, so an invoice dated just
		// ahead of our clock validates on a later attempt. The quote
		// deadline above still bounds the wait.
		if errors.Is(err, errInvoiceNotYetValid) {
			return f.stayInState(err)
		}
		return f.rejectQuote(err)
	}
	if response.Quote.Group != nil {
		err = f.cfg.Wallet.VerifyGroup(ctx, response.Quote)
	} else {
		err = f.cfg.Wallet.CheckIssuance(ctx, r.AssetID)
	}
	if errors.Is(err, ErrInvalidReservation) {
		return f.rejectQuote(err)
	}
	if err != nil {
		return f.stayInState(err)
	}
	r.Quote = proto.Clone(response.Quote).(*swapserverrpc.AssetReservationQuote)
	r.Terms, _ = TermsFromRPC(r.Quote.Terms)
	// Keep the exact quote across restarts before probing its routes.
	if !f.save(ctx) {
		return fsm.NoOp
	}

	// The quote may have expired while we validated or saved it.
	// CancelPrepay resolves any payment before marking the purchase canceled.
	if f.hasExpiredQuote() {
		return OnCancel
	}

	return OnQuote
}

// rejectQuote ends local quote work before any payment can be prepared. The
// server independently expires unpaid invoices; cleanup cannot keep this
// unapproved purchase retrying an invalid quote indefinitely.
func (f *FSM) rejectQuote(err error) fsm.EventType {
	f.LastActionError = err
	return OnQuoteFailed
}

// ProbeRoutesAction resumes one payment, never starts another after failure.
// Success requires server asset acceptance and cancellation plus local failure.
func (f *FSM) ProbeRoutesAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	if f.persistErr != nil {
		return fsm.NoOp
	}
	r := f.reservation
	if r.Quote == nil {
		return OnCancel
	}
	if !r.Probes.CheckedAt.IsZero() {
		if r.Probes.Main != ProbeSucceeded {
			return OnCancel
		}
		return OnProbed
	}
	if r.ProbeRequest == nil && r.Probes.Main == ProbeNotRun &&
		!r.SkipProbe && !f.hasExpiredQuote() {

		plan, err := f.cfg.Payments.PrepareProbe(ctx, r)
		if err != nil {
			// No request has been saved or sent. A temporary node
			// failure can retry while the original quote is valid.
			switch status.Code(err) {
			case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
				return f.stayInState(err)
			}
			if errors.Is(err, context.DeadlineExceeded) ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, ErrChainNotReady) {

				return f.stayInState(err)
			}

			return f.finishProbe(ctx, ProbeFailed, 0)
		}
		if plan == nil || plan.Request == nil || plan.NodeKey == nil ||
			plan.Hash != ProbeHash(r.ID) ||
			plan.Request.TimeoutSeconds <= 0 {

			return f.finishProbe(ctx, ProbeFailed, 0)
		}
		r.ProbeNodeKey, r.ProbeRequest = plan.NodeKey, plan.Request
		r.ProbeDeadline = f.cfg.Clock.Now().UTC().Add(
			time.Duration(plan.Request.TimeoutSeconds) * time.Second,
		).Truncate(time.Microsecond)
		if !f.save(ctx) {
			return fsm.NoOp
		}
	}

	resolved := r.ProbeRequest == nil
	notFound := false
	if !resolved && r.ProbeResult == nil {
		result, err := f.cfg.Payments.Lookup(
			ctx, r.ProbeNodeKey, ProbeHash(r.ID),
		)
		switch {
		case errors.Is(err, ErrPaymentNotFound):
			notFound, resolved = true, true
		case err != nil:
			return f.retryProbe(ctx, err)
		case result == nil || result.PaymentHash != ProbeHash(r.ID).String():
			return f.finishProbe(ctx, ProbeFailed, 0)
		case result.Status == lnrpc.Payment_SUCCEEDED:
			return f.fail(errors.New("probe unexpectedly settled"))
		case result.Status == lnrpc.Payment_FAILED,
			result.Status == lnrpc.Payment_IN_FLIGHT:

			if err := f.observeProbe(ctx, result); err != nil {
				if f.persistErr != nil {
					return fsm.NoOp
				}
				return f.finishProbe(ctx, ProbeFailed, 0)
			}
		}
	}
	resolved = resolved || r.ProbeResult != nil
	cancelProbe := r.SkipProbe || r.ProbeResult != nil
	selector := f.selector()
	var remote *swapserverrpc.AssetReservation
	var err error
	if cancelProbe {
		remote, err = f.cfg.Server.CancelAssetReservation(ctx,
			&swapserverrpc.CancelAssetReservationRequest{
				Reservation: selector,
				ProbeOnly:   true,
			})
	} else {
		remote, err = f.cfg.Server.GetAssetReservation(ctx, selector)
	}
	if err != nil {
		return f.retryProbe(ctx, err)
	}
	if remote == nil || !bytes.Equal(remote.ReservationId, r.ID[:]) ||
		!proto.Equal(remote.Quote, r.Quote) {

		return f.finishProbe(ctx, ProbeFailed, 0)
	}
	if f.hasExpiredQuote() {
		return f.finishProbe(ctx, ProbeTimedOut, 0)
	}
	if r.SkipProbe && r.ProbeRequest == nil && remote.ProbeCanceled {
		return OnProbed
	}
	// LND may prune every failed HTLC attempt. Its payment-level reason,
	// together with the server's exact asset receipt and cancellation,
	// establishes success without depending on retained attempts.
	// Check completion before applying the dispatch deadline on recovery.
	if remote.ProbeSucceeded && remote.ProbeCanceled &&
		r.ProbeResult != nil &&
		r.ProbeResult.FailureReason ==
			lnrpc.PaymentFailureReason_FAILURE_REASON_INCORRECT_PAYMENT_DETAILS {

		return f.finishProbe(ctx, ProbeSucceeded, r.Probes.MainFeeMsat)
	}
	timedOut := r.ProbeResult != nil && r.ProbeResult.FailureReason ==
		lnrpc.PaymentFailureReason_FAILURE_REASON_TIMEOUT
	if timedOut || (!r.ProbeDeadline.IsZero() &&
		!f.cfg.Clock.Now().Before(r.ProbeDeadline)) {

		return f.finishProbe(ctx, ProbeTimedOut, 0)
	}
	observe := func(update *lnrpc.Payment) error {
		return f.observeProbe(ctx, update)
	}
	var streamErr error
	switch {
	case notFound && !cancelProbe && !remote.ProbeCanceled:
		streamErr = f.cfg.Payments.SendProbe(ctx, r, observe)
	case !resolved:
		streamErr = f.cfg.Payments.TrackProbe(ctx, r, observe)
	default:
		if !remote.ProbeCanceled {
			return fsm.NoOp
		}
		return f.finishProbe(ctx, ProbeFailed, 0)
	}
	if f.persistErr != nil {
		return fsm.NoOp
	}
	if streamErr != nil {
		if errors.Is(streamErr, context.DeadlineExceeded) {
			return f.finishProbe(ctx, ProbeTimedOut, 0)
		}
		// A terminal payment failure was saved by observe and is
		// classified from that record on the next pass.
		return f.retryProbe(ctx, streamErr)
	}
	return fsm.NoOp
}

// retryProbe keeps a temporary node or server failure retryable. Every pass
// looks up the single saved probe before dispatching, so another attempt can
// neither send it twice nor outlast its deadline or the quote.
func (f *FSM) retryProbe(ctx context.Context, err error) fsm.EventType {
	r := f.reservation
	if f.hasExpiredQuote() || (!r.ProbeDeadline.IsZero() &&
		!f.cfg.Clock.Now().Before(r.ProbeDeadline)) {

		return f.finishProbe(ctx, ProbeTimedOut, 0)
	}
	return f.stayInState(err)
}

// observeProbe saves fees from live routes before failed attempts are pruned.
// Terminal success classification uses only the payment-level failure reason.
func (f *FSM) observeProbe(ctx context.Context, update *lnrpc.Payment) error {
	r := f.reservation
	if update == nil || update.PaymentHash != ProbeHash(r.ID).String() {
		return errors.New("invalid probe payment update")
	}
	switch update.Status {
	case lnrpc.Payment_FAILED:
		r.ProbeResult = proto.Clone(update).(*lnrpc.Payment)

	case lnrpc.Payment_IN_FLIGHT:
		for _, attempt := range update.Htlcs {
			if attempt == nil || attempt.Route == nil ||
				attempt.Status != lnrpc.HTLCAttempt_IN_FLIGHT {

				continue
			}
			route := attempt.Route
			if route.TotalFeesMsat < 0 ||
				route.TotalAmtMsat < route.TotalFeesMsat ||
				route.TotalAmtMsat-route.TotalFeesMsat !=
					int64(r.Quote.EstimatedMainAmountMsat) {

				return errors.New("invalid live probe route")
			}
			r.Probes.MainFeeMsat = uint64(route.TotalFeesMsat)
			r.Probes.FeeKnown = true
		}

	case lnrpc.Payment_SUCCEEDED:
		return errors.New("probe unexpectedly settled")

	default:
		return nil
	}
	if !f.save(ctx) {
		return f.persistErr
	}
	return nil
}

// finishProbe saves success for approval or failure for quote abandonment.
func (f *FSM) finishProbe(ctx context.Context, outcome ProbeOutcome,
	fee uint64) fsm.EventType {

	if fee > math.MaxInt64 {
		return f.fail(errors.New("invalid probe fee"))
	}
	r := f.reservation
	var prepay uint64
	if outcome == ProbeSucceeded {
		var err error
		prepay, err = estimatePrepayRoutingFee(
			fee, r.Quote.PrepayAmountMsat,
			r.Quote.EstimatedMainAmountMsat,
		)
		if err != nil {
			return f.fail(err)
		}
	}
	r.Probes = ProbeResults{
		Main: outcome, MainFeeMsat: fee, PrepayFeeMsat: prepay,
		FeeKnown:  outcome == ProbeSucceeded && r.Probes.FeeKnown,
		CheckedAt: f.cfg.Clock.Now().UTC().Truncate(time.Microsecond),
	}
	if !f.save(ctx) {
		return fsm.NoOp
	}
	if outcome != ProbeSucceeded {
		return OnCancel
	}
	return OnProbed
}

// AwaitApprovalAction requires explicit approval of the exact saved quote.
// Recovery waits here until consent and the PayPrepay transition are saved.
func (f *FSM) AwaitApprovalAction(_ context.Context,
	data fsm.EventContext) fsm.EventType {

	if f.persistErr != nil {
		return fsm.NoOp
	}
	// Approval cannot revive a missing or expired quote. Start prepay
	// cancellation instead of accepting consent on stale terms.
	if f.reservation.Quote == nil || f.hasExpiredQuote() {
		return OnCancel
	}

	// Recovery alone is not consent to pay. Wait for explicit approval.
	if f.event != OnApprove {
		expiry := time.Unix(f.reservation.Quote.ExpiresAt, 0)
		f.wait = func(ctx context.Context) error {
			deadline := f.cfg.Clock.TickAfter(expiry.Sub(f.cfg.Clock.Now()))
			if !f.cfg.Clock.Now().Before(expiry) {
				return nil
			}
			select {
			case <-deadline:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return fsm.NoOp
	}

	a, ok := data.(*looprpc.ApproveAssetReservationRequest)
	if !ok {
		return f.stayInState(errors.New("missing quote approval"))
	}
	if err := f.reservation.CheckApproval(a); err != nil {
		return f.stayInState(err)
	}
	// The entry hook saves only the routing cap and SkipProbe choice, in
	// the same transaction as PayPrepay. A failed write leaves us unapproved.
	return OnApproved
}

// observePayment records only a terminal result from the saved paying node.
func (f *FSM) observePayment(ctx context.Context) (bool, error) {
	r := f.reservation
	if r.PaymentResult != nil &&
		(r.PaymentResult.Status == lnrpc.Payment_SUCCEEDED ||
			r.PaymentResult.Status == lnrpc.Payment_FAILED) {

		return true, nil
	}
	result, err := f.cfg.Payments.Lookup(ctx, r.PayingNodeKey, r.PaymentHash)
	if err != nil {
		return false, err
	}
	if result == nil || result.PaymentHash != r.PaymentHash.String() {
		return false, errors.New("invalid prepay payment observation")
	}
	if result.Status != lnrpc.Payment_SUCCEEDED &&
		result.Status != lnrpc.Payment_FAILED {

		// An in-flight payment is unresolved; it must not trigger a resend.
		return false, nil
	}
	next := *r
	next.PaymentResult = proto.Clone(result).(*lnrpc.Payment)
	if err := next.Validate(); err != nil {
		return false, err
	}
	r.PaymentResult = next.PaymentResult
	if !f.save(ctx) {
		return false, f.persistErr
	}
	return true, nil
}

// PayPrepayAction looks up the saved hash before any send. A lost send reply
// or an in-flight payment is not permission for another payment attempt.
func (f *FSM) PayPrepayAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	if f.persistErr != nil {
		return fsm.NoOp
	}
	r := f.reservation
	if r.PaymentRequest == nil {
		// With no saved payment plan, a missing or expired quote must
		// go straight to prepay cancellation.
		if f.reservation.Quote == nil || f.hasExpiredQuote() {
			return OnCancel
		}
		if err := r.checkPrepay(); err != nil {
			return f.fail(err)
		}

		plan, err := f.cfg.Payments.Prepare(ctx, r)
		if err != nil {
			return f.stayInState(err)
		}
		if plan == nil || plan.Request == nil || plan.NodeKey == nil {
			return f.fail(errors.New("missing prepay payment plan"))
		}
		r.PaymentHash, r.PayingNodeKey = plan.Hash, plan.NodeKey
		r.PaymentRequest = plan.Request
		// Save the exact request and node before sending, so a lost reply
		// can be resolved by looking up this payment after a restart.
		if !f.save(ctx) {
			return fsm.NoOp
		}
	}
	// Resolve an existing attempt before checking quote expiry: a settled
	// prepay still entitles the client to delivery after the quote expires.
	terminal, err := f.observePayment(ctx)
	if terminal {
		if r.PaymentResult.Status == lnrpc.Payment_SUCCEEDED {
			return OnPaid
		}
		return OnCancel
	}
	// Only confirmed absence on the saved paying node permits a send.
	// In-flight payments and lookup errors must wait for another lookup.
	if !errors.Is(err, ErrPaymentNotFound) {
		if err == nil {
			f.waitForPrepay()
		}
		return f.stayInState(err)
	}
	// No payment was found. Cancel the prepay if its quote is now missing
	// or expired, rather than starting a payment on stale terms.
	if f.reservation.Quote == nil || f.hasExpiredQuote() {
		return OnCancel
	}
	// Validate the invoice again after a potentially long offline period.
	if err := f.cfg.Payments.ValidateQuote(ctx, r.Quote); err != nil {
		return f.stayInState(err)
	}
	// Recheck before a new send, including quotes saved by older clients.
	// A payment that already exists was resolved above.
	if r.Quote.Group == nil {
		err := f.cfg.Wallet.CheckIssuance(ctx, r.AssetID)
		if errors.Is(err, ErrInvalidReservation) {
			f.LastActionError = err
			return OnCancel
		}
		if err != nil {
			return f.stayInState(err)
		}
	}
	// Validation can take time; check expiry once more before sending.
	if f.reservation.Quote == nil || f.hasExpiredQuote() {
		return OnCancel
	}

	payErr := f.cfg.Payments.Pay(ctx, r.PayingNodeKey, r.PaymentRequest)

	// A send reply does not establish settlement. Stay here and look up
	// the payment on the next attempt, whether Pay returns an error or nil.
	if payErr == nil {
		f.waitForPrepay()
	}
	return f.stayInState(payErr)
}

func (f *FSM) waitForPrepay() {
	r := f.reservation
	f.wait = func(ctx context.Context) error {
		return f.cfg.Payments.WaitForPayment(ctx, r.PayingNodeKey, r.PaymentHash)
	}
}

// WaitForDeliveryAction retrieves delivery facts but never trusts server Ready
// as proof that the client can use the reservation.
func (f *FSM) WaitForDeliveryAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	if f.persistErr != nil {
		return fsm.NoOp
	}
	r := f.reservation
	if r.PaymentResult == nil ||
		r.PaymentResult.Status != lnrpc.Payment_SUCCEEDED {

		return f.fail(errors.New("reservation has no settled prepay"))
	}
	status, err := f.cfg.Server.GetAssetReservation(ctx, f.selector())
	if err != nil {
		return f.stayInState(err)
	}
	if status == nil || !bytes.Equal(status.ReservationId, r.ID[:]) ||
		!proto.Equal(status.Quote, r.Quote) {

		return f.fail(errors.New("server changed the reservation"))
	}
	if status.State ==
		swapserverrpc.AssetReservationStatus_ASSET_RESERVATION_CANCELED {

		// A settled prepay is still owed delivery. Server cancellation
		// is an inconsistency that needs attention, not a normal exit.
		return f.fail(errors.New("server canceled a paid reservation"))
	}
	switch status.State {
	case swapserverrpc.AssetReservationStatus_ASSET_RESERVATION_EXPIRED,
		swapserverrpc.AssetReservationStatus_ASSET_RESERVATION_NEED_ADMIN:

		// The server no longer expects to deliver. Keep polling in case
		// it recovers, but tell the operator now.
		f.alertDelivery(fmt.Errorf("server reports paid reservation as %v",
			status.State))
	}
	// Wait until the server can identify the output and supply its proof.
	// Its state alone cannot establish that delivery is valid.
	if status.Outpoint == "" || !status.ProofAvailable {
		settled := prepaySettledAt(r)
		if settled.IsZero() {
			settled = r.UpdatedAt
		}
		if !f.cfg.Clock.Now().Before(settled.Add(DeliveryAlertDelay)) {
			f.alertDelivery(fmt.Errorf("no delivery %v after the "+
				"prepay settled", DeliveryAlertDelay))
		}
		return fsm.NoOp
	}
	// The entire service fee was prepaid and must be credited to this
	// reservation for its later swap.
	if status.PrepayCredit != r.Fee {
		return f.fail(errors.New("incorrect settled reservation credit"))
	}
	outpoint, err := ParseOutpoint(status.Outpoint)
	if err != nil {
		return f.fail(err)
	}
	savedOutpoint, savedCredit := r.FundingOutpoint, r.PrepayCredit
	r.FundingOutpoint, r.PrepayCredit = outpoint, status.PrepayCredit
	if !f.save(ctx) {
		if !errors.Is(f.persistErr, ErrFundingOutpointConflict) {
			return fsm.NoOp
		}
		// Retrying the save can never succeed. Restore the durable
		// values so that saving the attention state does not repeat
		// the conflict, then report the server's duplicate delivery.
		err := f.persistErr
		r.FundingOutpoint, r.PrepayCredit = savedOutpoint, savedCredit
		f.persistErr = nil
		return f.fail(err)
	}
	return OnDelivery
}

// DeliveryAlertDelay is how long after the prepay settles a client waits for
// delivery before alerting the operator. The server settles the prepay when it
// publishes the funding transaction, so delivery normally follows within the
// quoted confirmation depth.
const DeliveryAlertDelay = 24 * time.Hour

// alertDelivery reports a stalled delivery once per live FSM without leaving
// WaitForDelivery, so that a late delivery can still complete the purchase.
// After a restart the alert is repeated once if the stall persists. The error
// is recorded only with the alert, because the manager logs LastActionError on
// every poll and a stall can last indefinitely.
func (f *FSM) alertDelivery(err error) {
	if f.deliveryAlerted {
		return
	}
	f.LastActionError = err
	f.cfg.NotifyAdmin(f.reservation.ID, err)
	f.deliveryAlerted = true
}

// prepaySettledAt returns when the prepay settled, using the resolve time of
// its latest successful HTLC and falling back to the payment's creation time.
// It returns the zero time if the payment carries neither timestamp.
func prepaySettledAt(r *Reservation) time.Time {
	p := r.PaymentResult
	if p == nil {
		return time.Time{}
	}
	var resolved int64
	for _, htlc := range p.Htlcs {
		if htlc.GetStatus() == lnrpc.HTLCAttempt_SUCCEEDED &&
			htlc.ResolveTimeNs > resolved {

			resolved = htlc.ResolveTimeNs
		}
	}
	if resolved <= 0 {
		resolved = p.CreationTimeNs
	}
	if resolved <= 0 {
		return time.Time{}
	}
	return time.Unix(0, resolved)
}

// VerifyReservationAction independently checks the full exported proof. An
// offline client uses the original CSV clock, not a new delivery window.
func (f *FSM) VerifyReservationAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	if f.persistErr != nil {
		return fsm.NoOp
	}
	r := f.reservation
	if r.FundingOutpoint == nil {
		return f.fail(errors.New("missing reservation funding outpoint"))
	}
	// Full histories can exceed gRPC's default 4 MiB receive limit. Keep
	// the transport bound aligned with the verifier's proof limit.
	response, err := f.cfg.Server.GetAssetReservationProof(
		ctx, f.selector(),
		grpc.MaxCallRecvMsgSize(maxReservationProofMessageSize),
	)
	if err != nil {
		return f.stayInState(err)
	}
	if response == nil || !bytes.Equal(response.ReservationId, r.ID[:]) ||
		response.Outpoint != r.FundingOutpoint.String() || len(response.Proof) == 0 {

		return f.fail(errors.New("proof does not match reservation"))
	}
	status, err := f.cfg.Wallet.Verify(ctx, r, response.Proof)
	// A proof mismatch needs attention; node or transport errors can be
	// retried without accepting the delivered output.
	if errors.Is(err, ErrInvalidReservation) {
		return f.fail(err)
	}
	if err != nil {
		return f.stayInState(err)
	}
	if err := f.checkChain(status); err != nil {
		if !status.Spent && status.ConfirmationHeight > 0 &&
			status.Height >= status.ConfirmationHeight &&
			status.Height-status.ConfirmationHeight+1 < r.RequiredConfirmations {

			f.watchOutput(status)
		}
		return f.stayInState(err)
	}
	f.readyVerified = true
	r.ConfirmationHeight = status.ConfirmationHeight
	r.ReservationProof = bytes.Clone(response.Proof)
	// Preserve the verified proof and original confirmation height before
	// declaring readiness or expiry. Recovery must use the same CSV clock.
	if !f.save(ctx) {
		return fsm.NoOp
	}
	lifetime, _ := r.Terms.Lifetime(r.ConfirmationHeight)
	return f.checkLifetime(status, lifetime, OnProof)
}

// checkLifetime classifies verified funding against its derived deadlines.
// At CSV maturity the reservation has expired, and a spend is the server's
// expected timeout sweep. Before maturity an observed spend is unexpected in
// this purchase flow and needs attention. From the execution cutoff on, no
// swap may start, so an unspent output can no longer be used and the
// reservation expires as well. This covers an offline client that first
// verifies delivery late and a server that delivers after the cutoff.
func (f *FSM) checkLifetime(status FundingStatus, lifetime Lifetime,
	usable fsm.EventType) fsm.EventType {

	if status.Height >= lifetime.TimeoutHeight {
		return OnTimeout
	}
	if status.Spent {
		return f.fail(errors.New("reservation spent before timeout"))
	}
	if status.Height >= lifetime.ExecutionCutoff {
		return OnTimeout
	}
	return usable
}

// checkChain validates local funding heights when verifying delivery and
// monitoring a ready reservation. It requires the quoted confirmation depth,
// preserves any saved first-confirmation height, and checks that the derived
// deadlines fit LND's block-height range. Keeping the confirmation height fixed
// prevents recovery or a chain change from shifting the reservation's expiry.
// The caller then checks whether the reservation has expired or been spent.
func (f *FSM) checkChain(status FundingStatus) error {
	r := f.reservation
	// Require a valid local height and the quoted confirmation depth before
	// treating the output as ready.
	if status.Height > math.MaxInt32 || status.ConfirmationHeight == 0 ||
		status.Height < status.ConfirmationHeight ||
		(status.Height-status.ConfirmationHeight+1) < r.RequiredConfirmations {

		return errors.New("reservation needs confirmed chain data")
	}
	// Do not move an established confirmation height and thereby shift
	// the reservation's expiry during recovery or a chain change.
	if r.ConfirmationHeight != 0 &&
		r.ConfirmationHeight != status.ConfirmationHeight {

		return ErrInvalidReservation
	}
	_, err := r.Terms.Lifetime(status.ConfirmationHeight)
	return err
}

// ReadyAction watches the verified output until its execution cutoff, after
// which no swap may start and the reservation expires. A later swap must still
// enforce the same cutoff when it starts and its own claim margin.
func (f *FSM) ReadyAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	if f.persistErr != nil {
		return fsm.NoOp
	}
	// Verify persisted evidence once after restart. Routine watches only
	// refresh chain state; immutable proof history need not be reverified.
	if !f.readyVerified {
		_, err := f.cfg.Wallet.Verify(ctx, f.reservation,
			f.reservation.ReservationProof)
		if err != nil {
			return f.readyError(err)
		}
		f.readyVerified = true
	}
	status, err := f.cfg.Wallet.Inspect(ctx, f.reservation)
	if err != nil {
		return f.readyError(err)
	}
	if err := f.checkChain(status); err != nil {
		return f.readyError(err)
	}
	lifetime, _ := f.reservation.Terms.Lifetime(
		f.reservation.ConfirmationHeight,
	)
	// A historical spend may arrive only after registration. Preserve that
	// notification across the wake-up and recheck the anchor before use.
	if f.spend != nil {
		spend := *f.spend
		f.spend = nil
		return f.checkLifetime(spend, lifetime, fsm.NoOp)
	}
	event := f.checkLifetime(status, lifetime, fsm.NoOp)
	if event == fsm.NoOp {
		f.watchOutput(status)
	}
	return event
}

func (f *FSM) watchOutput(status FundingStatus) {
	f.wait = func(ctx context.Context) error {
		update, err := f.cfg.Wallet.WaitForChange(ctx, f.reservation, status)
		if err == nil && update.Spent {
			f.spend = &update
		}
		return err
	}
}

// readyError keeps transient node failures retryable while withdrawing a
// reservation whose saved evidence no longer matches the active chain.
func (f *FSM) readyError(err error) fsm.EventType {
	if errors.Is(err, ErrInvalidReservation) {
		return f.fail(err)
	}
	return f.stayInState(err)
}

// CancelPrepayAction waits for both server cancellation and a resolved local
// payment. A settled payment resumes delivery, even after a cancel request.
func (f *FSM) CancelPrepayAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	if !f.save(ctx) {
		return fsm.NoOp
	}
	r := f.reservation
	resolved := f.reservation.PaymentRequest == nil
	if !resolved {
		terminal, err := f.observePayment(ctx)
		// Settlement wins over cancellation: continue toward delivery
		// even if cancellation was requested or the quote has expired.
		if terminal && f.reservation.PaymentResult.Status == lnrpc.Payment_SUCCEEDED {
			return OnPaid
		}
		if err != nil && !errors.Is(err, ErrPaymentNotFound) {
			return f.stayInState(err)
		}
		resolved = terminal || errors.Is(err, ErrPaymentNotFound)
	}
	// Ask the server to cancel even while a payment is in flight, so its
	// hold invoice can be canceled and the local payment can resolve.
	status, err := f.cfg.Server.CancelAssetReservation(ctx,
		&swapserverrpc.CancelAssetReservationRequest{
			Reservation: f.selector(),
		})
	if err != nil {
		return f.stayInState(err)
	}
	if status == nil || !bytes.Equal(status.ReservationId, r.ID[:]) {
		return f.fail(errors.New("invalid reservation cancellation"))
	}
	if f.reservation.ProbeRequest != nil && f.reservation.ProbeResult == nil {
		result, err := f.cfg.Payments.Lookup(
			ctx, f.reservation.ProbeNodeKey,
			ProbeHash(f.reservation.ID),
		)
		switch {
		case errors.Is(err, ErrPaymentNotFound):
		case err != nil:
			return f.stayInState(err)
		case result == nil:
			return f.stayInState(errors.New("missing probe result"))
		case result.Status == lnrpc.Payment_SUCCEEDED:
			return f.fail(errors.New("probe unexpectedly settled"))
		case result.Status != lnrpc.Payment_FAILED:
			resolved = false
		default:
			f.reservation.ProbeResult = proto.Clone(result).(*lnrpc.Payment)
			if !f.save(ctx) {
				return fsm.NoOp
			}
		}
	}
	// Finish only when the local payment is resolved and the server has
	// confirmed cancellation. Either side alone leaves an open obligation.
	if resolved && status.State ==
		swapserverrpc.AssetReservationStatus_ASSET_RESERVATION_CANCELED {

		if status.FundingUnavailable {
			return OnQuoteRejected
		}
		return OnCanceled
	}
	if !resolved && r.PaymentRequest != nil && r.PaymentResult == nil &&
		(r.ProbeRequest == nil || r.ProbeResult != nil) &&
		status.State == swapserverrpc.AssetReservationStatus_ASSET_RESERVATION_CANCELED {

		f.waitForPrepay()
	}
	return fsm.NoOp
}

// NeedAdminAttentionAction retains the purchase and reports the inconsistency.
func (f *FSM) NeedAdminAttentionAction(_ context.Context,
	_ fsm.EventContext) fsm.EventType {

	// Notify only after the state was saved, once per live FSM. Keep the
	// reservation available for investigation and recovery.
	if f.persistErr == nil {
		f.wait = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
	}
	if f.persistErr == nil && !f.adminNotified {
		f.cfg.NotifyAdmin(f.reservation.ID, f.LastActionError)
		f.adminNotified = true
	}
	return fsm.NoOp
}
