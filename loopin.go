package loop

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/labels"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/utils"
	"github.com/lightningnetwork/lnd/chainntnfs"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// MaxLoopInAcceptDelta configures the maximum acceptable number of
	// remaining blocks until the on-chain htlc expires. This value is used
	// to decide whether we want to continue with the swap parameters as
	// proposed by the server. It is a protection to prevent the server from
	// getting us to lock up our funds to an arbitrary point in the future.
	MaxLoopInAcceptDelta = int32(1500)

	// MinLoopInExpiryDelta defines the minimum number of remaining blocks
	// that we accept until htlc expiry path that opens up for us to sweep.
	MinLoopInExpiryDelta = int32(100)

	// MinLoopInPublishDelta defines the minimum number of remaining blocks
	// until on-chain htlc expiry required to proceed to publishing the htlc
	// tx. This value isn't critical, as we could even safely publish the
	// htlc after expiry. The reason we do implement this check is to
	// prevent us from publishing an htlc that the server surely wouldn't
	// follow up to.
	MinLoopInPublishDelta = int32(10)

	// TimeoutTxConfTarget defines the confirmation target for the loop in
	// timeout tx.
	TimeoutTxConfTarget = int32(2)

	// ErrSwapFinalized is returned when a to be executed swap is already in
	// a final state.
	ErrSwapFinalized = errors.New("swap is in a final state")
)

// isInvoiceAlreadySettledError reports whether err indicates that an invoice
// cancellation failed because the invoice was already settled. lnd also
// returns this error for an invoice whose preimage it released while the
// payment is still pending. If lnd returns the sentinel from an RPC handler,
// gRPC transports it as an Unknown status with the sentinel's error text.
func isInvoiceAlreadySettledError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, invpkg.ErrInvoiceAlreadySettled) {
		return true
	}

	rpcStatus, ok := status.FromError(err)
	return ok &&
		rpcStatus.Code() == codes.Unknown &&
		rpcStatus.Message() == invpkg.ErrInvoiceAlreadySettled.Error()
}

// collectedAmount returns the amount that the swap invoice collected, which is
// the value of its settled htlcs. lnd's paid amount can also include htlcs
// whose outcome is still pending, even for a settled invoice, for example a
// duplicate htlc that arrived after the settlement. lnd versions without
// pending settlement settle all accepted htlcs together with the invoice, so
// there the sum equals the paid amount. If the invoice lists no htlcs, the
// paid amount amtPaid is returned.
func collectedAmount(htlcs []lndclient.InvoiceHtlc,
	amtPaid btcutil.Amount) btcutil.Amount {

	if len(htlcs) == 0 {
		return amtPaid
	}

	var collected lnwire.MilliSatoshi
	for _, htlc := range htlcs {
		if htlc.State == lnrpc.InvoiceHTLCState_SETTLED {
			collected += htlc.Amount
		}
	}

	return collected.ToSatoshis()
}

// isInvoiceNotFoundError returns true if the error reports that lnd does not
// know the invoice, either as the sentinel itself or as its gRPC form.
func isInvoiceNotFoundError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, invpkg.ErrInvoiceNotFound) {
		return true
	}

	rpcStatus, ok := status.FromError(err)
	return ok &&
		rpcStatus.Code() == codes.Unknown &&
		rpcStatus.Message() == invpkg.ErrInvoiceNotFound.Error()
}

// isLookupInvoiceNotFoundError returns true if the error of an invoice lookup
// reports that lnd does not know the invoice. Unlike CancelInvoice, lnd's
// LookupInvoice reports this with the gRPC code NotFound.
func isLookupInvoiceNotFoundError(err error) bool {
	if isInvoiceNotFoundError(err) {
		return true
	}

	rpcStatus, ok := status.FromError(err)
	return ok && rpcStatus.Code() == codes.NotFound
}

// loopInSwap contains all the in-memory state related to a pending loop in
// swap.
type loopInSwap struct {
	swapKit

	executeConfig

	loopdb.LoopInContract

	htlc *swap.Htlc

	htlcP2WSH *swap.Htlc

	htlcP2TR *swap.Htlc

	// htlcTxHash is the confirmed htlc tx id.
	htlcTxHash *chainhash.Hash

	timeoutAddr btcaddr.Address

	// invoiceSettled is set once the swap invoice is known to be settled.
	// Settlement is final, so the flag is never cleared.
	invoiceSettled bool

	// invoiceCanceled is set once lnd acknowledged or reported the
	// cancellation of the swap invoice, or no longer knows the invoice.
	// Either way, the server can no longer pay it.
	invoiceCanceled bool

	// canceledInvoiceKnown is set once it is known whether lnd had
	// released the preimage of the canceled swap invoice: from the invoice
	// update, from a lookup of the invoice, or because lnd no longer knows
	// the invoice. Until then, the swap doesn't complete, since its server
	// cost would be unknown.
	canceledInvoiceKnown bool

	// releasedInvoiceCanceled is set if lnd reported the swap invoice as
	// canceled after it had released its preimage. The server may then
	// know the preimage and sweep the htlc, although the invoice only
	// collected releasedCollected.
	releasedInvoiceCanceled bool

	// releasedCollected is the amount that the swap invoice collected
	// before it was canceled after the release of its preimage.
	releasedCollected btcutil.Amount

	abandonChan chan struct{}

	wg sync.WaitGroup
}

// loopInInitResult contains information about a just-initiated loop in swap.
type loopInInitResult struct {
	swap          *loopInSwap
	serverMessage string
}

// newLoopInSwap initiates a new loop in swap.
func newLoopInSwap(globalCtx context.Context, cfg *swapConfig,
	currentHeight int32, request *LoopInRequest) (*loopInInitResult,
	error) {

	var err error

	// Private and route hints are mutually exclusive as setting private
	// means we retrieve our own route hints from the connected node.
	if len(request.RouteHints) != 0 && request.Private {
		return nil, fmt.Errorf("private and route_hints both set")
	}

	// If Private is set, we generate route hints.
	if request.Private {
		// If last_hop is set, we'll only add channels with peers set to
		// the last_hop parameter.
		includeNodes := make(map[route.Vertex]struct{})
		if request.LastHop != nil {
			includeNodes[*request.LastHop] = struct{}{}
		}

		// Because the Private flag is set, we'll generate our own set
		// of hop hints.
		request.RouteHints, err = SelectHopHints(
			globalCtx, cfg.lnd.Client, request.Amount,
			DefaultMaxHopHints, includeNodes,
		)
		if err != nil {
			return nil, err
		}
	}

	// Request current server loop in terms and use these to calculate the
	// swap fee that we should subtract from the swap amount in the payment
	// request that we send to the server. We pass nil as optional route
	// hints as hop hint selection when generating invoices with private
	// channels is an LND side black box feature. Advanced users will quote
	// directly anyway and there they have the option to add specific route
	// hints.
	numDeposits := uint32(0)
	fast := false
	quote, err := cfg.server.GetLoopInQuote(
		globalCtx, request.Amount, cfg.lnd.NodePubkey, request.LastHop,
		request.RouteHints, request.Initiator, numDeposits, fast,
	)
	if err != nil {
		return nil, wrapGrpcError("loop in terms", err)
	}

	swapFee := quote.SwapFee

	if swapFee > request.MaxSwapFee {
		log.Warnf("Swap fee %v exceeding maximum of %v",
			swapFee, request.MaxSwapFee)

		return nil, ErrSwapFeeTooHigh
	}

	// Validate the server quote before subtraction and conversion to msat.
	// A negative fee can wrap the invoice amount into a smaller payable
	// invoice, while a fee at or above the swap amount leaves no positive
	// amount for the server to pay.
	if swapFee < 0 || swapFee >= request.Amount {
		log.Warnf("Invalid swap fee %v for swap amount %v", swapFee,
			request.Amount)

		return nil, ErrInvalidSwapFee
	}

	// Calculate the swap invoice amount. The prepay is added which
	// effectively forces the server to pay us back our prepayment on a
	// successful swap.
	swapInvoiceAmt := request.Amount - swapFee

	// Generate random preimage.
	var swapPreimage lntypes.Preimage
	if _, err := rand.Read(swapPreimage[:]); err != nil {
		log.Error("Cannot generate preimage")
	}
	swapHash := lntypes.Hash(sha256.Sum256(swapPreimage[:]))

	// Derive a sender key for this swap.
	keyDesc, err := cfg.lnd.WalletKit.DeriveNextKey(
		globalCtx, swap.KeyFamily,
	)
	if err != nil {
		return nil, err
	}
	var senderKey [33]byte
	copy(senderKey[:], keyDesc.PubKey.SerializeCompressed())

	// Create the swap invoice in lnd.
	_, swapInvoice, err := cfg.lnd.Client.AddInvoice(
		globalCtx, &invoicesrpc.AddInvoiceData{
			Preimage:   &swapPreimage,
			Value:      lnwire.NewMSatFromSatoshis(swapInvoiceAmt),
			Memo:       "swap",
			Expiry:     3600 * 24 * 365,
			RouteHints: request.RouteHints,
			Private:    true,
		},
	)
	if err != nil {
		return nil, err
	}

	// Create the probe invoice in lnd. Derive the payment hash
	// deterministically from the swap hash in such a way that the server
	// can be sure that we don't know the preimage.
	probeHash := lntypes.Hash(sha256.Sum256(swapHash[:]))
	probeHash[0] ^= 1

	log.Infof("Creating probe invoice %v", probeHash)
	probeInvoice, err := cfg.lnd.Invoices.AddHoldInvoice(
		globalCtx, &invoicesrpc.AddInvoiceData{
			Hash:       &probeHash,
			Value:      lnwire.NewMSatFromSatoshis(swapInvoiceAmt),
			Memo:       "loop in probe",
			Expiry:     3600,
			RouteHints: request.RouteHints,
			Private:    true,
		},
	)
	if err != nil {
		return nil, err
	}

	// The server may still be routing the probe when its call fails or is
	// canceled. It may also answer before the probe reaches us. Once we stop
	// waiting for the probe, a later HTLC would stay held until lnd releases
	// it shortly before expiry. Cancel the probe invoice on every subsequent
	// initiation failure, sharing the watcher's cancellation result.
	cancelProbe := newProbeInvoiceCanceler(cfg.lnd.Invoices, probeHash)
	initiationSucceeded := false
	defer func() {
		if !initiationSucceeded {
			cancelProbeInvoice(
				globalCtx, probeHash, cancelProbe,
			)
		}
	}()

	// Default the HTLC internal key to our sender key.
	senderInternalPubKey := senderKey

	// If this is a MuSig2 swap then we'll generate a brand new key pair and
	// will use that as the internal key for the HTLC.
	if loopdb.CurrentProtocolVersion() >= loopdb.ProtocolVersionMuSig2 {
		secret, err := sharedSecretFromHash(
			globalCtx, cfg.lnd.Signer, swapHash,
		)
		if err != nil {
			return nil, err
		}

		_, pubKey := btcec.PrivKeyFromBytes(secret[:])
		copy(senderInternalPubKey[:], pubKey.SerializeCompressed())
	}

	// Create a cancellable context that is used for monitoring the probe.
	probeWaitCtx, probeWaitCancel := context.WithCancel(globalCtx)

	// Launch a goroutine to monitor the probe.
	probeResult, err := awaitProbe(
		probeWaitCtx, *cfg.lnd, probeHash, cancelProbe,
	)
	if err != nil {
		probeWaitCancel()
		return nil, fmt.Errorf("probe failed: %v", err)
	}

	// Post the swap parameters to the swap server. The response contains
	// the server success key and the expiry height of the on-chain swap
	// htlc.
	log.Infof("Initiating swap request at height %v", currentHeight)
	swapResp, err := cfg.server.NewLoopInSwap(globalCtx, swapHash,
		request.Amount, senderKey, senderInternalPubKey, swapInvoice,
		probeInvoice, request.LastHop, request.Initiator,
	)

	probeWaitCancel()
	if err != nil {
		return nil, wrapGrpcError("cannot initiate swap", err)
	}

	// Because the context is cancelled, it is guaranteed that we will be
	// able to read from the probeResult channel.
	err = <-probeResult
	if err != nil {
		return nil, fmt.Errorf("probe error: %v", err)
	}

	// Validate if the response parameters are outside our allowed range
	// preventing us from continuing with a swap.
	err = ValidateLoopInContract(currentHeight, swapResp.expiry)
	if err != nil {
		return nil, err
	}

	// Instantiate a struct that contains all required data to start the
	// swap.
	initiationTime := cfg.clock.Now()

	contract := loopdb.LoopInContract{
		HtlcConfTarget: request.HtlcConfTarget,
		LastHop:        request.LastHop,
		ExternalHtlc:   request.ExternalHtlc,
		SwapContract: loopdb.SwapContract{
			InitiationHeight: currentHeight,
			InitiationTime:   initiationTime,
			HtlcKeys: loopdb.HtlcKeys{
				SenderScriptKey:        senderKey,
				SenderInternalPubKey:   senderKey,
				ReceiverScriptKey:      swapResp.receiverKey,
				ReceiverInternalPubKey: swapResp.receiverKey,
				ClientScriptKeyLocator: keyDesc.KeyLocator,
			},
			Preimage:        swapPreimage,
			AmountRequested: request.Amount,
			CltvExpiry:      swapResp.expiry,
			MaxMinerFee:     request.MaxMinerFee,
			MaxSwapFee:      request.MaxSwapFee,
			Label:           request.Label,
			ProtocolVersion: loopdb.CurrentProtocolVersion(),
		},
	}

	// For MuSig2 swaps we store the proper internal keys that we generated
	// and received from the server.
	if loopdb.CurrentProtocolVersion() >= loopdb.ProtocolVersionMuSig2 {
		contract.HtlcKeys.SenderInternalPubKey = senderInternalPubKey
		contract.HtlcKeys.ReceiverInternalPubKey = swapResp.receiverInternalKey
	}

	swapKit := newSwapKit(
		swapHash, swap.TypeIn,
		cfg, &contract.SwapContract,
	)

	swapKit.lastUpdateTime = initiationTime

	swap := &loopInSwap{
		LoopInContract: contract,
		swapKit:        *swapKit,
	}

	if err := swap.initHtlcs(); err != nil {
		return nil, err
	}

	// Persist the data before exiting this function, so that the caller can
	// trust that this swap will be resumed on restart.
	err = cfg.store.CreateLoopIn(globalCtx, swapHash, &swap.LoopInContract)
	if err != nil {
		return nil, fmt.Errorf("cannot store swap: %v", err)
	}

	if swapResp.serverMessage != "" {
		swap.log.Infof("Server message: %v", swapResp.serverMessage)
	}

	swap.abandonChan = make(chan struct{}, 1)

	initiationSucceeded = true

	return &loopInInitResult{
		swap:          swap,
		serverMessage: swapResp.serverMessage,
	}, nil
}

// awaitProbe waits for a probe payment to arrive and cancels it. This is a
// workaround for the current lack of multi-path probing.
func awaitProbe(ctx context.Context, lnd lndclient.LndServices,
	probeHash lntypes.Hash,
	cancelProbe func(context.Context) error) (chan error, error) {

	// Subscribe to the probe invoice.
	updateChan, errChan, err := lnd.Invoices.SubscribeSingleInvoice(
		ctx, probeHash,
	)
	if err != nil {
		return nil, err
	}

	// Wait in the background for the probe to arrive.
	probeResult := make(chan error, 1)

	go func() {
		for {
			select {
			case update := <-updateChan:
				switch update.State {
				case invpkg.ContractAccepted:
					log.Infof("Server probe successful")

					probeResult <- nil

					// Cancel probe invoice so that the
					// server will know that its probe was
					// successful.
					err := cancelProbe(
						context.WithoutCancel(ctx),
					)
					if err != nil {
						log.Errorf("Cancel probe "+
							"invoice: %v", err)
					}

					return

				case invpkg.ContractCanceled:
					probeResult <- errors.New(
						"probe invoice expired")

					return

				case invpkg.ContractSettled:
					probeResult <- errors.New(
						"impossible that probe " +
							"invoice was settled")

					return
				}

			case err := <-errChan:
				probeResult <- err
				return

			case <-ctx.Done():
				probeResult <- ctx.Err()
				return
			}
		}
	}()

	return probeResult, nil
}

// invoiceCanceler is the invoice RPC needed for probe cancellation.
type invoiceCanceler interface {
	CancelInvoice(context.Context, lntypes.Hash) error
}

// newProbeInvoiceCanceler returns a cancellation function shared by the probe
// watcher and initiation cleanup. It serializes attempts and remembers only
// successful cancellations, so a failed attempt can be retried by the other
// caller. Its state lives only as long as this probe's callers.
func newProbeInvoiceCanceler(invoices invoiceCanceler,
	probeHash lntypes.Hash) func(context.Context) error {

	// The gate acts as a mutex protecting canceled and the cancellation RPC,
	// while allowing a waiting caller to stop when its context is canceled
	// or its deadline expires.
	gate := make(chan struct{}, 1)
	canceled := false

	return func(ctx context.Context) error {
		select {
		case gate <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() { <-gate }()

		if canceled {
			return nil
		}

		// The context may have expired while waiting, even if the select
		// chose the gate. Do not start another RPC with an expired budget.
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := invoices.CancelInvoice(ctx, probeHash); err != nil {
			return err
		}

		canceled = true

		return nil
	}
}

// probeInvoiceCleanupTimeout bounds both waiting for an in-flight cancellation
// and canceling a probe invoice after a failed swap initiation.
const probeInvoiceCleanupTimeout = 10 * time.Second

// cancelProbeInvoice cancels the probe invoice of a swap whose initiation
// failed. The cancellation uses its own context, since the initiation's
// context may already be canceled. The shared cancelProbe function skips the
// RPC if either caller has already successfully canceled this probe. All
// errors, including an invoice deleted without a confirmed cancellation, are
// logged and leave a subsequent caller free to try again.
func cancelProbeInvoice(ctx context.Context, probeHash lntypes.Hash,
	cancelProbe func(context.Context) error) {

	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), probeInvoiceCleanupTimeout,
	)
	defer cancel()

	if err := cancelProbe(cleanupCtx); err != nil {
		log.Warnf("Unable to cancel probe invoice %v: %v", probeHash,
			err)
	}
}

// resumeLoopInSwap returns a swap object representing a pending swap that has
// been restored from the database.
func resumeLoopInSwap(_ context.Context, cfg *swapConfig,
	pend *loopdb.LoopIn) (*loopInSwap, error) {

	hash := lntypes.Hash(sha256.Sum256(pend.Contract.Preimage[:]))

	log.Infof("Resuming loop in swap %v", hash)

	swapKit := newSwapKit(
		hash, swap.TypeIn, cfg,
		&pend.Contract.SwapContract,
	)

	swap := &loopInSwap{
		LoopInContract: *pend.Contract,
		swapKit:        *swapKit,
	}

	if err := swap.initHtlcs(); err != nil {
		return nil, err
	}

	lastUpdate := pend.LastUpdate()
	if lastUpdate == nil {
		swap.lastUpdateTime = pend.Contract.InitiationTime
	} else {
		swap.state = lastUpdate.State
		swap.lastUpdateTime = lastUpdate.Time
		swap.htlcTxHash = lastUpdate.HtlcTxHash
		swap.cost = lastUpdate.Cost
	}

	// Upon restoring the swap we also need to assign a new abandon channel
	// that the client can use to signal that the swap should be abandoned.
	swap.abandonChan = make(chan struct{}, 1)

	return swap, nil
}

// ValidateLoopInContract validates the contract parameters against our
// configured maximum values.
func ValidateLoopInContract(height int32, htlcExpiry int32) error {
	// Verify that we are not forced to publish a htlc that locks up our
	// funds for too long in case the server doesn't follow through.
	if htlcExpiry-height > MaxLoopInAcceptDelta {
		return ErrExpiryTooFar
	}

	// Ensure that the expiry height is in the future.
	if htlcExpiry < height+MinLoopInExpiryDelta {
		return ErrExpiryTooSoon
	}

	return nil
}

// initHtlcs creates and updates the native and nested segwit htlcs of the
// loopInSwap.
func (s *loopInSwap) initHtlcs() error {
	htlc, err := utils.GetHtlc(
		s.hash, &s.SwapContract, s.swapKit.lnd.ChainParams,
	)
	if err != nil {
		return err
	}

	switch htlc.OutputType {
	case swap.HtlcP2WSH:
		s.htlcP2WSH = htlc

	case swap.HtlcP2TR:
		s.htlcP2TR = htlc

	default:
		return fmt.Errorf("invalid output type")
	}

	s.swapKit.log.Infof("Htlc address (%s): %v", htlc.OutputType,
		htlc.Address)

	return nil
}

// sendUpdate reports an update to the swap state.
func (s *loopInSwap) sendUpdate(ctx context.Context) error {
	info := s.swapInfo()
	s.log.Infof("Loop in swap state: %v", info.State)

	if IsTaprootSwap(&s.SwapContract) {
		info.HtlcAddressP2TR = s.htlcP2TR.Address
	} else {
		info.HtlcAddressP2WSH = s.htlcP2WSH.Address
	}

	info.ExternalHtlc = s.ExternalHtlc

	// In order to avoid potentially dangerous ownership sharing we copy the
	// last hop vertex.
	if s.LastHop != nil {
		lastHop := &route.Vertex{}
		copy(lastHop[:], s.LastHop[:])
		info.LastHop = lastHop
	}

	select {
	case s.statusChan <- *info:
	case <-ctx.Done():
		return ctx.Err()
	}

	return nil
}

// execute starts/resumes the swap. It is a thin wrapper around executeSwap to
// conveniently handle the error case.
func (s *loopInSwap) execute(mainCtx context.Context,
	cfg *executeConfig, height int32) error {

	defer s.wg.Wait()

	s.executeConfig = *cfg
	s.height = height

	// Create context for our state subscription which we will cancel once
	// swap execution has completed, ensuring that we kill the subscribe
	// goroutine.
	subCtx, cancel := context.WithCancel(mainCtx)
	defer cancel()

	s.wg.Go(func() {
		subscribeAndLogUpdates(
			subCtx, s.hash, s.log, s.server.SubscribeLoopInUpdates,
		)
	})

	// Announce swap by sending out an initial update.
	err := s.sendUpdate(mainCtx)
	if err != nil {
		return err
	}

	// Execute the swap until it either reaches a final state or a temporary
	// error occurs.
	err = s.executeSwap(mainCtx)

	// If there are insufficient confirmed funds to publish the swap, we
	// finalize its state so a new swap will be published if funds become
	// available.
	if errors.Is(err, ErrInsufficientBalance) {
		return err
	}

	// Stop the execution if the swap has been abandoned.
	if err != nil && s.state == loopdb.StateFailAbandoned {
		return err
	}

	// Sanity check. If there is no error, the swap must be in a final
	// state.
	if err == nil && s.state.Type() == loopdb.StateTypePending {
		err = fmt.Errorf("swap in non-final state %v", s.state)
	}

	// If an unexpected error happened, report a temporary failure but don't
	// persist the error. Otherwise, for example a connection error could
	// lead to abandoning the swap permanently and losing funds.
	if err != nil {
		s.log.Errorf("Swap error: %v", err)
		s.setState(loopdb.StateFailTemporary)

		// If we cannot send out this update, there is nothing we can
		// do.
		_ = s.sendUpdate(mainCtx)

		return err
	}

	s.log.Infof("Loop in swap completed: %v "+
		"(final cost: server %v, onchain %v, offchain %v)",
		s.state,
		s.cost.Server,
		s.cost.Onchain,
		s.cost.Offchain,
	)

	return nil
}

// executeSwap executes the swap.
func (s *loopInSwap) executeSwap(globalCtx context.Context) error {
	var err error

	// If the swap is already in a final state, we can return immediately.
	if s.state.IsFinal() {
		return ErrSwapFinalized
	}

	// For loop in, the client takes the first step by publishing the
	// on-chain htlc. Only do this if we haven't already done so in a
	// previous run.
	if s.state == loopdb.StateInitiated {
		if s.ExternalHtlc {
			// If an external htlc was indicated, we can move to the
			// HtlcPublished state directly and wait for
			// confirmation.
			s.setState(loopdb.StateHtlcPublished)
			err = s.persistAndAnnounceState(globalCtx)
			if err != nil {
				return err
			}
		} else {
			published, err := s.publishOnChainHtlc(globalCtx)
			if err != nil {
				return err
			}
			if !published {
				return nil
			}
		}
	}

	// Wait for the htlc to confirm. After a restart, this will pick up a
	// previously published tx.
	conf, err := s.waitForHtlcConf(globalCtx)
	if err != nil {
		return err
	}

	// Determine the htlc outpoint by inspecting the htlc tx.
	htlcOutpoint, htlcValue, err := swap.GetScriptOutput(
		conf.Tx, s.htlc.PkScript,
	)
	if err != nil {
		return err
	}

	// Verify that the confirmed (external) htlc value matches the swap
	// amount. If the amounts mismatch we update the swap state to indicate
	// this, but end processing the swap. Instead, we continue to wait for
	// the htlc to expire and publish a timeout tx to reclaim the funds. We
	// skip this part if the swap was recovered from this state.
	if s.state != loopdb.StateFailIncorrectHtlcAmt &&
		htlcValue != s.LoopInContract.AmountRequested {

		s.setState(loopdb.StateFailIncorrectHtlcAmt)
		err = s.persistAndAnnounceState(globalCtx)
		if err != nil {
			log.Errorf("Error persisting state: %v", err)
		}
	}

	// The server is expected to see the htlc on-chain and know that it can
	// sweep that htlc with the preimage, it should pay our swap invoice,
	// receive the preimage and sweep the htlc. We are waiting for this to
	// happen and simultaneously watch the htlc expiry height. When the htlc
	// expires, we will publish a timeout tx to reclaim the funds.
	err = s.waitForSwapComplete(globalCtx, htlcOutpoint, htlcValue)
	if err != nil {
		return err
	}

	// Persist swap outcome.
	if err := s.persistAndAnnounceState(globalCtx); err != nil {
		return err
	}

	return nil
}

// waitForHtlcConf watches the chain until the htlc confirms.
func (s *loopInSwap) waitForHtlcConf(globalCtx context.Context) (
	*chainntnfs.TxConfirmation, error) {

	// Register for confirmation of the htlc. It is essential to specify not
	// just the pk script, because an attacker may publish the same htlc
	// with a lower value, and we don't want to follow through with that tx.
	// In the unlikely event that our call to SendOutputs crashes, and we
	// restart, htlcTxHash will be nil at this point. Then only register
	// with PkScript and accept the risk that the call triggers on a
	// different htlc outpoint.
	s.log.Infof("Register for htlc conf (hh=%v, txid=%v)",
		s.InitiationHeight, s.htlcTxHash)

	if s.htlcTxHash == nil {
		s.log.Warnf("No htlc tx hash available, registering with " +
			"just the pkscript")
	}

	ctx, cancel := context.WithCancel(globalCtx)
	defer cancel()

	notifier := s.lnd.ChainNotifier

	notifyConfirmation := func(htlc *swap.Htlc) (
		chan *chainntnfs.TxConfirmation, chan error, error) {

		if htlc == nil {
			return nil, nil, nil
		}

		return notifier.RegisterConfirmationsNtfn(
			ctx, s.htlcTxHash, htlc.PkScript, 1, s.InitiationHeight,
		)
	}

	confChanP2WSH, confErrP2WSH, err := notifyConfirmation(s.htlcP2WSH)
	if err != nil {
		return nil, err
	}

	confChanP2TR, confErrP2TR, err := notifyConfirmation(s.htlcP2TR)
	if err != nil {
		return nil, err
	}

	var conf *chainntnfs.TxConfirmation
	for conf == nil {
		select {
		// P2WSH htlc confirmed.
		case conf = <-confChanP2WSH:
			s.htlc = s.htlcP2WSH
			s.log.Infof("P2WSH htlc confirmed")

		// P2TR htlc confirmed.
		case conf = <-confChanP2TR:
			s.htlc = s.htlcP2TR
			s.log.Infof("P2TR htlc confirmed")

		// Conf ntfn error.
		case err := <-confErrP2WSH:
			return nil, err

		// Conf ntfn error.
		case err := <-confErrP2TR:
			return nil, err

		// Keep up with block height.
		case notification := <-s.blockEpochChan:
			s.height = notification.(int32)

		// If the client requested the swap to be abandoned, we override
		// the status in the database.
		case <-s.abandonChan:
			return nil, s.setStateAbandoned(ctx)

		// Cancel.
		case <-globalCtx.Done():
			return nil, globalCtx.Err()
		}
	}

	// Store htlc tx hash for accounting purposes. Usually this call is a
	// no-op because the htlc tx hash was already known. Exceptions are:
	//
	// - Old pending swaps that were initiated before we persisted the htlc
	//   tx hash directly after publish.
	//
	// - Swaps that experienced a crash during their call to SendOutputs. In
	//   that case, we weren't able to record the tx hash.
	txHash := conf.Tx.TxHash()
	s.htlcTxHash = &txHash

	return conf, nil
}

// publishOnChainHtlc checks whether there are still enough blocks left and if
// so, it publishes the htlc and advances the swap state.
func (s *loopInSwap) publishOnChainHtlc(ctx context.Context) (bool, error) {
	var err error

	blocksRemaining := s.CltvExpiry - s.height
	s.log.Infof("Blocks left until on-chain expiry: %v", blocksRemaining)

	// Verify whether it still makes sense to publish the htlc.
	if blocksRemaining < MinLoopInPublishDelta {
		s.setState(loopdb.StateFailTimeout)
		return false, s.persistAndAnnounceState(ctx)
	}

	// Get fee estimate from lnd.
	feeRate, err := s.lnd.WalletKit.EstimateFeeRate(
		ctx, s.LoopInContract.HtlcConfTarget,
	)
	if err != nil {
		return false, fmt.Errorf("estimate fee: %v", err)
	}

	// Transition to state HtlcPublished before calling SendOutputs to
	// prevent us from ever paying multiple times after a crash.
	s.setState(loopdb.StateHtlcPublished)
	err = s.persistAndAnnounceState(ctx)
	if err != nil {
		return false, err
	}

	s.log.Infof("Publishing on chain HTLC with fee rate %v", feeRate)

	var pkScript []byte
	if IsTaprootSwap(&s.SwapContract) {
		pkScript = s.htlcP2TR.PkScript
	} else {
		pkScript = s.htlcP2WSH.PkScript
	}

	tx, err := s.lnd.WalletKit.SendOutputs(
		ctx, []*wire.TxOut{{
			PkScript: pkScript,
			Value:    int64(s.LoopInContract.AmountRequested),
		}}, feeRate, labels.LoopInHtlcLabel(swap.ShortHash(&s.hash)),
	)
	if err != nil {
		s.log.Errorf("send outputs: %v", err)
		s.setState(loopdb.StateFailInsufficientConfirmedBalance)

		// If we cannot send out this update, there is nothing we can
		// do.
		_ = s.persistAndAnnounceState(ctx)

		return false, ErrInsufficientBalance
	}

	txHash := tx.TxHash()
	fee := getTxFee(tx, feeRate.FeePerKVByte())

	s.log.Infof("Published on chain HTLC tx %v, fee: %v", txHash, fee)

	// Persist the htlc hash so that after a restart we are still waiting
	// for our own htlc. We don't need to announce to clients, because the
	// state remains unchanged.
	s.htlcTxHash = &txHash

	// We do not expect any on-chain fees to be recorded yet, and we only
	// publish our htlc once, so we set our total on-chain costs to equal
	// the fee for publishing the htlc.
	s.cost.Onchain = fee

	s.lastUpdateTime = s.clock.Now()
	if err := s.persistState(ctx); err != nil {
		return false, fmt.Errorf("persist htlc tx: %v", err)
	}

	return true, nil
}

// getTxFee calculates our fee for a transaction that we have broadcast. We use
// sat per kvbyte because this is what lnd uses, and we will run into rounding
// issues if we do not use the same fee rate as lnd.
func getTxFee(tx *wire.MsgTx, fee chainfee.SatPerKVByte) btcutil.Amount {
	btcTx := btcutil.NewTx(tx)
	vsize := mempool.GetTxVirtualSize(btcTx)

	return fee.FeeForVSize(lntypes.VByte(vsize))
}

// waitForSwapComplete waits until a spending tx of the HTLC gets confirmed and
// the swap invoice is either settled or canceled. If the HTLC times out and the
// invoice is still not paid, the timeout tx will be published. If the HTLC
// times out and the invoice is paid, the function stops waiting and returns
// clearly.
func (s *loopInSwap) waitForSwapComplete(ctx context.Context,
	htlcOutpoint *wire.OutPoint, htlcValue btcutil.Amount) error {

	// Register the htlc spend notification.
	rpcCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	spendChan, spendErr, err := s.lnd.ChainNotifier.RegisterSpendNtfn(
		rpcCtx, htlcOutpoint, s.htlc.PkScript, s.InitiationHeight,
	)
	if err != nil {
		return fmt.Errorf("register spend ntfn: %v", err)
	}

	// Register for swap invoice updates.
	rpcCtx, cancel = context.WithCancel(ctx)
	defer cancel()
	s.log.Infof("Subscribing to swap invoice %v", s.hash)
	swapInvoiceChan, swapInvoiceErr, err := s.lnd.Invoices.SubscribeSingleInvoice(
		rpcCtx, s.hash,
	)
	if err != nil {
		return fmt.Errorf("subscribe to swap invoice: %v", err)
	}

	if s.state == loopdb.StateInvoiceSettled ||
		s.state == loopdb.StateSuccess {

		s.invoiceSettled = true
	}

	// publishTxOnTimeout publishes the timeout tx if the contract has
	// expired and the invoice can no longer be settled.
	publishTxOnTimeout := func() (btcutil.Amount, error) {
		// Don't publish the timeout tx if the invoice was settled or
		// the swap succeeded.
		if s.invoiceSettled || s.state == loopdb.StateInvoiceSettled ||
			s.state == loopdb.StateSuccess {

			return 0, nil
		}

		if s.height < s.LoopInContract.CltvExpiry {
			return 0, nil
		}

		refund, err := s.authorizeRefund(ctx)
		if err != nil || !refund {
			return 0, err
		}

		return s.publishTimeoutTx(ctx, htlcOutpoint, htlcValue)
	}

	// Check timeout at current height. After a restart we may want to
	// publish the tx immediately.
	var sweepFee btcutil.Amount
	sweepFee, err = publishTxOnTimeout()
	if err != nil {
		return err
	}

	htlcSpend := false
	invoiceFinalized := false
	htlcKeyRevealed := false
	for {
		// Check stop conditions. A canceled invoice is final even if
		// lnd deleted it and never reports the cancellation. The swap
		// only completes once it is known whether lnd released the
		// preimage before the cancellation, which decides the server
		// cost.
		canceled := s.invoiceCanceled && s.canceledInvoiceKnown
		if htlcSpend && (invoiceFinalized || canceled) {
			break
		}
		if s.state == loopdb.StateInvoiceSettled {
			if s.height >= s.LoopInContract.CltvExpiry {
				s.setState(loopdb.StateSuccess)
				break
			}
		}

		select {
		// If the client requested the swap to be abandoned, we override
		// the status in the database.
		case <-s.abandonChan:
			return s.setStateAbandoned(ctx)

		// Spend notification error.
		case err := <-spendErr:
			return err

		// Receive block epochs and start publishing the timeout tx
		// whenever possible.
		case notification := <-s.blockEpochChan:
			s.height = notification.(int32)

			// Once the htlc is spent and the invoice canceled, only
			// the lookup of the invoice is left, so the timeout tx
			// isn't published again.
			if !htlcSpend || !s.invoiceCanceled {
				sweepFee, err = publishTxOnTimeout()
				if err != nil {
					return err
				}
			}

			// A failed lookup of the canceled invoice is retried
			// at every block, until the invoice update or a lookup
			// tells whether lnd released the preimage.
			if s.invoiceCanceled && !s.canceledInvoiceKnown {
				s.lookupCanceledInvoice(ctx)
			}

			if s.invoiceSettled && !htlcKeyRevealed {
				htlcKeyRevealed = s.tryPushHtlcKey(ctx)
			}

		// The htlc spend is confirmed. Inspect the spending tx to
		// determine the final swap state.
		case spendDetails := <-spendChan:
			s.log.Infof("Htlc spend by tx: %v",
				spendDetails.SpenderTxHash)

			err := s.processHtlcSpend(ctx, spendDetails, sweepFee)
			if err != nil {
				return err
			}

			htlcSpend = true

			// The swap can only complete once it is known whether
			// lnd released the preimage of the canceled invoice.
			if s.invoiceCanceled && !s.canceledInvoiceKnown {
				s.lookupCanceledInvoice(ctx)
			}

		// Swap invoice ntfn error.
		case err, ok := <-swapInvoiceErr:
			// If the channel has been closed, the server has
			// finished sending updates, so we set the channel to
			// nil because we don't want to constantly select this
			// case.
			if !ok {
				swapInvoiceErr = nil
				continue
			}

			return err

		// An update to the swap invoice occurred. Check the new state
		// and update the swap state accordingly.
		case update, ok := <-swapInvoiceChan:
			// If the channel has been closed, the server has
			// finished sending updates, so we set the channel to
			// nil because we don't want to constantly select this
			// case.
			if !ok {
				swapInvoiceChan = nil
				continue
			}

			s.log.Infof("Received swap invoice update: %v",
				update.State)

			switch update.State {
			// lnd released the preimage, but the payment can still
			// fail, for example if the server reclaims its htlc on
			// chain. Wait for the final invoice state before the
			// swap is treated as paid.
			case invpkg.ContractPendingSettle:
				s.log.Infof("Swap invoice preimage released, " +
					"waiting for the payment to settle")

			// Swap invoice was paid, so update server cost balance.
			case invpkg.ContractSettled:
				// If invoice settlement and htlc spend happen
				// in the expected order, move the swap to an
				// intermediate state that indicates that the
				// swap is complete from the user point of view,
				// but still incomplete with regards to
				// accounting data.
				if s.state == loopdb.StateHtlcPublished {
					s.setState(loopdb.StateInvoiceSettled)
					err := s.persistAndAnnounceState(ctx)
					if err != nil {
						return err
					}
				}

				invoiceFinalized = true
				s.invoiceSettled = true
				htlcKeyRevealed = s.tryPushHtlcKey(ctx)
				collected := collectedAmount(
					update.Htlcs, update.AmtPaid,
				)
				s.cost.Server = s.AmountRequested - collected

			// Canceled invoice has no effect on server cost
			// balance, unless lnd released the preimage before the
			// payment failed. The cancellation is final, so the
			// refund doesn't need to cancel the invoice again.
			case invpkg.ContractCanceled:
				invoiceFinalized = true
				s.invoiceCanceled = true
				s.canceledInvoiceKnown = true

				if update.PreimageReleased {
					s.handleReleasedInvoiceCanceled(
						collectedAmount(
							update.Htlcs,
							update.AmtPaid,
						),
					)
				}
			}

		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// A swap invoice that lnd canceled after the release of its preimage
	// still keeps what it collected.
	if s.releasedInvoiceCanceled {
		switch {
		// If the server swept the htlc with the preimage after the
		// payment failed, it only paid what the swap invoice collected.
		case s.state == loopdb.StateSuccess:
			s.log.Errorf("Server swept the htlc with the swap "+
				"preimage, but the swap invoice only collected "+
				"%v", s.releasedCollected)

			s.cost.Server = s.AmountRequested - s.releasedCollected

		// The htlc was refunded, so the server paid what the swap
		// invoice collected without getting anything in return.
		case s.releasedCollected != 0:
			s.log.Warnf("Htlc refunded, but the swap invoice "+
				"collected %v before it was canceled",
				s.releasedCollected)

			s.cost.Server = -s.releasedCollected
		}
	}

	return nil
}

// handleReleasedInvoiceCanceled records that lnd canceled the swap invoice
// after it had released its preimage. The payment failed, for example because
// the server reclaimed its htlc on chain, but the server may have learned the
// preimage and can still sweep the swap htlc. The swap keeps waiting for the
// htlc spend, and refunds the htlc at its expiry if the server doesn't sweep
// it.
func (s *loopInSwap) handleReleasedInvoiceCanceled(collected btcutil.Amount) {
	// Both the refund check and the invoice update can report the
	// cancellation.
	if s.releasedInvoiceCanceled {
		return
	}

	s.log.Errorf("Swap invoice canceled after its preimage was "+
		"released. The server may sweep the htlc with the preimage, "+
		"although the invoice only collected %v. The htlc is refunded "+
		"at its expiry if it is still unspent", collected)

	s.releasedInvoiceCanceled = true
	s.releasedCollected = collected
}

// checkCanceledInvoice records if lnd canceled the swap invoice after it had
// released its preimage.
func (s *loopInSwap) checkCanceledInvoice(invoice *lndclient.Invoice) {
	if invoice.State != invpkg.ContractCanceled {
		return
	}

	s.canceledInvoiceKnown = true
	if !invoice.PreimageReleased {
		return
	}

	s.handleReleasedInvoiceCanceled(collectedAmount(
		invoice.Htlcs, invoice.AmountPaid.ToSatoshis(),
	))
}

// lookupCanceledInvoice looks up the swap invoice that Loop canceled. lnd's
// CancelInvoice also succeeds if lnd had already canceled the invoice after
// the release of its preimage, and the swap can see the htlc spend before the
// invoice update that reports this. So the lookup tells whether lnd released
// the preimage. A failed lookup is only logged: the cancellation is final and
// the refund must not wait for it. The swap then doesn't complete until a later
// lookup or the invoice update tells. lnd only deletes canceled invoices, so
// for an invoice that lnd no longer knows, it can't tell anymore.
func (s *loopInSwap) lookupCanceledInvoice(ctx context.Context) {
	invoice, err := s.lnd.Client.LookupInvoice(ctx, s.hash)
	switch {
	case err == nil:
		s.checkCanceledInvoice(invoice)

	case isLookupInvoiceNotFoundError(err):
		s.canceledInvoiceKnown = true

	default:
		s.log.Warnf("Unable to look up the canceled swap invoice, "+
			"retrying at the next block: %v", err)
	}
}

// authorizeRefund makes sure that the swap invoice can no longer be settled
// before the expired htlc is refunded, and reports whether the refund may
// proceed.
//
// Once the htlc expired, the server must not be able to pay the invoice
// anymore: a late payment would give the server the preimage while the client
// takes back the htlc. lnd's CancelInvoice resolves the race with settlement
// atomically. It succeeds for an open or already canceled invoice and fails
// for a settled one, which then blocks the refund. lnd also refuses to cancel
// an invoice whose preimage it released while the payment is still pending.
// The refund then waits until the payment either settles, which blocks the
// refund, or fails. lnd only deletes canceled invoices, so an invoice that it
// no longer knows can't be settled either, for example one that its garbage
// collection removed after an earlier cancellation. Any other error leaves
// the outcome unresolved, so the refund waits for a later attempt.
func (s *loopInSwap) authorizeRefund(ctx context.Context) (bool, error) {
	if s.invoiceCanceled {
		return true, nil
	}

	err := s.lnd.Invoices.CancelInvoice(ctx, s.hash)
	switch {
	case err == nil:
		s.lookupCanceledInvoice(ctx)

	case isInvoiceNotFoundError(err):
		s.canceledInvoiceKnown = true

	case isInvoiceAlreadySettledError(err):
		// The swap can complete before the invoice update that
		// reports the paid amount arrives, so take the amount from the
		// invoice itself. If the lookup fails, retry at the next block
		// rather than complete the swap with an unknown server cost.
		// Until then invoiceSettled stays unset, since it would skip
		// this check, and the lookup with it, on later blocks.
		invoice, lookupErr := s.lnd.Client.LookupInvoice(ctx, s.hash)
		if lookupErr != nil {
			s.log.Warnf("Unable to look up the paid amount of the "+
				"settled swap invoice, retrying at the next "+
				"block: %v", lookupErr)

			return false, nil
		}

		// The payment failed after lnd refused the cancellation. A
		// canceled invoice can't be settled anymore, so the htlc can be
		// refunded right away.
		if invoice.State == invpkg.ContractCanceled {
			s.log.Infof("Swap invoice canceled after its preimage " +
				"release, refunding the htlc")
			s.checkCanceledInvoice(invoice)
			s.invoiceCanceled = true

			return true, nil
		}

		// lnd refused the cancellation because it released the
		// preimage. Until the payment settles, it can still fail, so
		// neither refund the htlc nor treat the swap as paid. Check
		// again at the next block.
		if invoice.State != invpkg.ContractSettled {
			s.log.Infof("Swap invoice is %v after its preimage "+
				"release, not refunding the htlc until the "+
				"payment settles or fails", invoice.State)

			return false, nil
		}

		s.log.Infof("Swap invoice settled before the refund, not " +
			"refunding the htlc")

		s.cost.Server = s.AmountRequested - collectedAmount(
			invoice.Htlcs, invoice.AmountPaid.ToSatoshis(),
		)
		s.invoiceSettled = true
		if s.state == loopdb.StateHtlcPublished {
			s.setState(loopdb.StateInvoiceSettled)
			return false, s.persistAndAnnounceState(ctx)
		}

		return false, nil

	default:
		s.log.Warnf("Unable to cancel the swap invoice before the "+
			"refund, retrying at the next block: %v", err)

		return false, nil
	}

	s.invoiceCanceled = true

	return true, nil
}

// tryPushHtlcKey attempts to push the htlc key to the server. If the server
// returns an error of any kind we'll log it as a warning but won't act as the
// swap execution can just go on without the server gaining knowledge of our
// internal key.
//
// The internal key lets the server spend the htlc through its key path, so it
// is only revealed after the swap invoice was settled. For a canceled invoice
// the key must stay secret while the htlc can still be spent.
func (s *loopInSwap) tryPushHtlcKey(ctx context.Context) bool {
	if s.ProtocolVersion < loopdb.ProtocolVersionMuSig2 {
		return false
	}
	if !s.invoiceSettled {
		return false
	}

	log.Infof("Attempting to reveal internal HTLC key to the server")

	internalPrivKey, err := sharedSecretFromHash(
		ctx, s.swapConfig.lnd.Signer, s.hash,
	)
	if err != nil {
		s.log.Warnf("Unable to derive HTLC internal private key: %v",
			err)

		return false
	}

	err = s.server.PushKey(ctx, s.ProtocolVersion, s.hash, internalPrivKey)
	if err != nil {
		s.log.Warnf("Internal HTLC key reveal failed: %v", err)
		return false
	}

	return true
}

func (s *loopInSwap) processHtlcSpend(ctx context.Context,
	spend *chainntnfs.SpendDetail, sweepFee btcutil.Amount) error {

	// Determine the htlc input of the spending tx and inspect the witness
	// to find out whether a success or a timeout tx spent the htlc.
	htlcInput := spend.SpendingTx.TxIn[spend.SpenderInputIndex]

	if s.htlc.IsSuccessWitness(htlcInput.Witness) {
		s.setState(loopdb.StateSuccess)
	} else {
		// We needed another on chain tx to sweep the timeout clause,
		// which we now include in our costs.
		s.cost.Onchain += sweepFee

		// If the swap is in state StateFailIncorrectHtlcAmt we know
		// that the deposited htlc amount wasn't equal to the contract
		// amount. We can finalize the swap by setting an appropriate
		// state.
		if s.state == loopdb.StateFailIncorrectHtlcAmt {
			s.setState(loopdb.StateFailIncorrectHtlcAmtSwept)
		} else {
			s.setState(loopdb.StateFailTimeout)
		}

		// Now that the timeout tx confirmed, we can safely cancel the
		// swap invoice. We still need to query the final invoice state.
		// This is not a hodl invoice, so it may be that the invoice was
		// already settled, or that lnd released its preimage and the
		// payment is still pending. This means that the server didn't
		// succeed in sweeping the htlc after paying the invoice. The
		// invoice update then reports the final state. An invoice that
		// lnd no longer knows was canceled before the refund.
		err := s.lnd.Invoices.CancelInvoice(ctx, s.hash)
		switch {
		case err == nil:
			s.invoiceCanceled = true

		case isInvoiceNotFoundError(err):
			s.invoiceCanceled = true
			s.canceledInvoiceKnown = true

		case !isInvoiceAlreadySettledError(err):
			return err
		}
	}

	return nil
}

// publishTimeoutTx publishes a timeout tx after the on-chain htlc has expired,
// returning the fee that is paid by the sweep tx. We cannot update our swap
// costs in this function because it is called multiple times. The swap failed
// and we are reclaiming our funds.
func (s *loopInSwap) publishTimeoutTx(ctx context.Context,
	htlcOutpoint *wire.OutPoint, htlcValue btcutil.Amount) (btcutil.Amount,
	error) {

	if s.timeoutAddr == nil {
		var err error
		s.timeoutAddr, err = s.lnd.WalletKit.NextAddr(
			ctx, "", walletrpc.AddressType_WITNESS_PUBKEY_HASH,
			false,
		)
		if err != nil {
			return 0, err
		}
	}

	label := fmt.Sprintf("loopin-timeout-%x", s.hash[:6])

	// Calculate sweep tx fee.
	fee, err := s.sweeper.GetSweepFee(
		ctx, s.htlc.AddTimeoutToEstimator, s.timeoutAddr,
		TimeoutTxConfTarget, label,
	)
	if err != nil {
		return 0, err
	}

	// Create a function that will assemble our timeout witness.
	witnessFunc := func(sig []byte) (wire.TxWitness, error) {
		return s.htlc.GenTimeoutWitness(sig)
	}

	// Retrieve the full script required to unlock the output.
	redeemScript := s.htlc.TimeoutScript()

	sequence := uint32(0)
	timeoutTx, err := s.sweeper.CreateSweepTx(
		ctx, s.height, sequence, s.htlc, *htlcOutpoint,
		s.HtlcKeys.SenderScriptKey, redeemScript, witnessFunc,
		htlcValue, fee, s.timeoutAddr,
	)
	if err != nil {
		return 0, err
	}

	timeoutTxHash := timeoutTx.TxHash()
	s.log.Infof("Publishing timeout tx %v with fee %v to addr %v",
		timeoutTxHash, fee, s.timeoutAddr)

	err = s.lnd.WalletKit.PublishTransaction(
		ctx, timeoutTx,
		labels.LoopInSweepTimeout(swap.ShortHash(&s.hash)),
	)
	if err != nil {
		s.log.Warnf("publish timeout: %v", err)
	}

	return fee, nil
}

// setStateAbandoned stores the abandoned state and announces it. It also
// cancels the swap invoice so the server can't settle it.
func (s *loopInSwap) setStateAbandoned(ctx context.Context) error {
	s.log.Infof("Abandoning swap %v...", s.hash)

	if !s.state.IsPending() {
		return fmt.Errorf("cannot abandon swap in state %v", s.state)
	}

	s.setState(loopdb.StateFailAbandoned)

	err := s.persistAndAnnounceState(ctx)
	if err != nil {
		return err
	}

	// Cancel the invoice so the server can no longer settle it. If the
	// invoice is already settled we ignore the error, matching the
	// behaviour of the timeout path. Any other unexpected error is logged
	// but does not prevent the abandon from completing.
	err = s.lnd.Invoices.CancelInvoice(ctx, s.hash)
	if err != nil && !isInvoiceAlreadySettledError(err) {
		s.log.Warnf("Failed to cancel invoice for abandoned swap: %v",
			err)
	}

	return fmt.Errorf("swap hash abandoned by client, swap ID: %v", s.hash)
}

// persistAndAnnounceState updates the swap state on disk and sends out an
// update notification.
func (s *loopInSwap) persistAndAnnounceState(ctx context.Context) error {
	// Update state in store.
	if err := s.persistState(ctx); err != nil {
		return err
	}

	// Send out swap update
	return s.sendUpdate(ctx)
}

// persistState updates the swap state on disk.
func (s *loopInSwap) persistState(ctx context.Context) error {
	return s.store.UpdateLoopIn(
		ctx, s.hash, s.lastUpdateTime,
		loopdb.SwapStateData{
			State:      s.state,
			Cost:       s.cost,
			HtlcTxHash: s.htlcTxHash,
		},
	)
}

// setState updates the swap state and last update timestamp.
func (s *loopInSwap) setState(state loopdb.SwapState) {
	s.lastUpdateTime = s.clock.Now()
	s.state = state
}

// sharedSecretFromHash derives the shared secret from the swap hash using the
// swap.KeyFamily family and zero as index. The swap hash is first interpreted
// with btcec.PrivKeyFromBytes semantics, so the derived ephemeral pubkey uses
// the same modulo-N normalization as the internal-key code paths that consume
// the resulting shared secret.
func sharedSecretFromHash(ctx context.Context, signer lndclient.SignerClient,
	hash lntypes.Hash) ([32]byte, error) {

	_, hashPubKey := btcec.PrivKeyFromBytes(hash[:])

	return signer.DeriveSharedKey(
		ctx, hashPubKey, &keychain.KeyLocator{
			Family: keychain.KeyFamily(swap.KeyFamily),
			Index:  0,
		},
	)
}
