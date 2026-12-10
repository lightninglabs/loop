package reservation

import (
	"context"
	"errors"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lntypes"
)

var (
	// ErrPaymentNotFound must come from an authoritative lookup on the
	// saved paying node. A timeout or a different node is not absence.
	ErrPaymentNotFound    = errors.New("prepay payment not found")
	ErrInvalidReservation = errors.New("invalid funded reservation")
)

// ErrChainNotReady means the local node cannot yet verify the output.
var ErrChainNotReady = errors.New("reservation chain view is not ready")

// errInvoiceNotYetValid means the invoice is dated after the local clock.
var errInvoiceNotYetValid = errors.New("payment invoice is not valid yet")

// PaymentPlan contains the exact LND request and node identity saved before
// sending a probe or prepay. Its hash must match the corresponding invoice.
type PaymentPlan struct {
	Hash    lntypes.Hash
	NodeKey *btcec.PublicKey
	Request *routerrpc.SendPaymentRequest
}

// Payments checks quotes and pays approved prepays through bounded LND calls.
type Payments interface {
	// ValidateQuote checks that the invoices and receiving RFQ agree with
	// the quote, including amounts, destinations, and validity periods.
	// It sends no payment and must run again before paying after recovery.
	ValidateQuote(context.Context, *swapserverrpc.AssetReservationQuote) error

	// PrepareProbe returns a request that must be saved before SendProbe.
	PrepareProbe(context.Context, *Reservation) (*PaymentPlan, error)
	SendProbe(context.Context, *Reservation, func(*lnrpc.Payment) error) error

	// TrackProbe streams the saved payment, including in-flight routes.
	// Both methods deliver updates synchronously for persistence by the FSM.
	TrackProbe(context.Context, *Reservation, func(*lnrpc.Payment) error) error

	// Prepare rechecks the approved quote, available balance, payment
	// lifetime, and routing limits without sending a payment. It returns
	// the exact request and paying node, which the caller must save before
	// calling Pay so that a restart cannot lose track of the payment.
	Prepare(context.Context, *Reservation) (*PaymentPlan, error)

	// Lookup retrieves the payment's current status by hash from the saved
	// paying node. The payment may still be in flight. ErrPaymentNotFound
	// means that node confirmed its absence; a timeout or node mismatch
	// must return a different error. Lookup never sends a payment.
	Lookup(context.Context, *btcec.PublicKey, lntypes.Hash) (*lnrpc.Payment, error)

	// WaitForPayment waits for a terminal update on the original paying node.
	WaitForPayment(context.Context, *btcec.PublicKey, lntypes.Hash) error

	// Pay sends the saved request through the saved paying node. A nil
	// error does not confirm settlement; an error does not prove that
	// nothing was sent. The caller must use Lookup to resolve the outcome
	// and must not pay again after a terminal failure.
	Pay(context.Context, *btcec.PublicKey, *routerrpc.SendPaymentRequest) error
}

// FundingStatus comes from a synchronized local LND-backed chain view, not
// server status. ConfirmationHeight is the original funding height.
type FundingStatus struct {
	Height             uint32
	ConfirmationHeight uint32
	Spent              bool
	pkScript           []byte
}

// ReservationVerifier uses tapd and the shared deposit kit. Verify checks full
// proof history, asset, amount, both keys, the local key locator, scripts,
// and exact output. Both reads report authoritative chain and spend status.
type ReservationVerifier interface {
	// DeriveKey allocates the next local key for jointly controlling the
	// reservation with the server. The caller must save its descriptor
	// before requesting a quote and reuse it when retrying that purchase.
	DeriveKey(context.Context) (*keychain.KeyDescriptor, error)

	// VerifyGroup authenticates the quoted funding and payment issuances
	// against the requested group before probing or paying.
	VerifyGroup(context.Context, *swapserverrpc.AssetReservationQuote) error

	// CheckIssuance confirms the local tapd knows the exact issuance.
	CheckIssuance(context.Context, [32]byte) error

	// Verify checks the supplied asset proof against the reservation's
	// terms, keys, and funding output, and checks its anchor against the
	// local chain. It returns the observed funding status; the caller must
	// still apply the required confirmation depth and lifetime limits.
	Verify(context.Context, *Reservation, []byte) (FundingStatus, error)

	// Inspect rechecks the saved proof and observes funding confirmations
	// and spends through the local chain backend. The confirmation height stays
	// anchored to the funding transaction so that recovery cannot extend
	// the reservation's lifetime.
	Inspect(context.Context, *Reservation) (FundingStatus, error)

	// WaitForChange watches a locally verified output for a spend or block.
	WaitForChange(context.Context, *Reservation, FundingStatus) (FundingStatus, error)
}

// Config provides the client's purchase services. Node adapters and daemon
// wiring remain separate from this FSM.
type Config struct {
	Store       Store
	Server      swapserverrpc.AssetReservationServiceClient
	Payments    Payments
	Wallet      ReservationVerifier
	Clock       clock.Clock
	NotifyAdmin func(ID, error)

	// LifetimeFloor rejects new quotes whose lifetime is too short to use.
	// The zero value accepts any consistent terms. Saved quotes keep the
	// terms checked when they were received.
	LifetimeFloor LifetimeFloor
}

// Validate rejects a client that cannot recover its purchases.
func (c *Config) Validate() error {
	if c == nil || c.Store == nil || c.Server == nil || c.Payments == nil ||
		c.Wallet == nil || c.Clock == nil || c.NotifyAdmin == nil {

		return errors.New("incomplete reservation client configuration")
	}
	return nil
}
