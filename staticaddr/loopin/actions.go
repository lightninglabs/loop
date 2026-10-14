package loopin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/staticutil"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultConfTarget = 3

	DefaultPaymentTimeoutSeconds = 60

	defaultInvoiceCleanupTimeout = 5 * time.Second

	monitorRetryDelay = time.Second
)

var (
	// ErrInvalidSwapFee is returned when the quoted fee is negative or
	// leaves no positive swap invoice amount.
	ErrInvalidSwapFee = errors.New("invalid swap fee")

	// ErrFeeTooHigh is returned if the server sets a fee rate for the htlc
	// tx that is too high. We prevent here against a low htlc timeout sweep
	// amount.
	ErrFeeTooHigh = errors.New("server htlc tx fee is higher than the " +
		"configured allowed maximum")

	// ErrBackupFeeTooHigh is returned if the server sets a fee rate for the
	// htlc backup tx that is too high. We prevent here against a low htlc
	// timeout sweep amount.
	ErrBackupFeeTooHigh = errors.New("server htlc backup tx fee is " +
		"higher than the configured allowed maximum")
)

// InitHtlcAction is executed if all loop-in information has been validated. We
// assemble a loop-in request and send it to the server.
func (f *FSM) InitHtlcAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	var event fsm.EventType
	invoiceNeedsCleanup := false
	defer func() {
		// If we created the private invoice but failed before persisting the
		// swap, cancel it so retries do not accumulate orphan invoices.
		if !invoiceNeedsCleanup || event != fsm.OnError {
			return
		}

		if err := f.cancelSwapInvoice(); err != nil {
			f.Warnf("unable to clean up invoice for swap %v: %v",
				f.loopIn.SwapHash, err)
		}
	}()

	returnError := func(err error) fsm.EventType {
		// The manager reports initiation errors to the log and caller.
		f.LastActionError = err
		event = fsm.OnError

		return event
	}

	// Generate the preimage first so the lock can record the swap hash.
	var swapPreimage lntypes.Preimage
	if _, err := rand.Read(swapPreimage[:]); err != nil {
		err = fmt.Errorf("unable to create random swap preimage: %w",
			err)

		return returnError(err)
	}
	f.loopIn.SwapPreimage = swapPreimage
	f.loopIn.SwapHash = swapPreimage.Hash()

	// Lock the deposits and transition them to the LoopingIn state.
	err := f.cfg.DepositManager.LockDepositsForSwap(
		ctx, f.loopIn.Deposits, f.loopIn.SwapHash,
	)
	if err != nil {
		err = fmt.Errorf("unable to loop-in deposits: %w", err)

		return returnError(err)
	}

	// Calculate the swap invoice amount. The server needs to pay us the
	// swap amount minus the fees that the server charges for the swap. The
	// swap amount is either the total value of the selected deposits, or
	// the selected amount if a specific amount was requested.
	totalDepositAmount := f.loopIn.TotalDepositAmount()
	swapAmount := totalDepositAmount
	var changeAmount btcutil.Amount
	var hasChange bool
	if f.loopIn.SelectedAmount > 0 {
		swapAmount = f.loopIn.SelectedAmount
		changeAmount = totalDepositAmount - swapAmount
		hasChange = changeAmount > 0 && changeAmount < totalDepositAmount
	}
	// Validate the server quote before subtraction and conversion to msat
	// so an invalid fee cannot wrap into a smaller payable invoice.
	if f.loopIn.QuotedSwapFee < 0 || f.loopIn.QuotedSwapFee >= swapAmount {
		return returnError(ErrInvalidSwapFee)
	}
	swapInvoiceAmt := swapAmount - f.loopIn.QuotedSwapFee

	var changeOutput *swapserverrpc.StaticAddressChangeOutput
	if hasChange {
		changeAmount := f.loopIn.ExpectedChangeAmount()
		f.loopIn.ChangeAddressParams, err =
			f.cfg.AddressManager.PrepareChangeAddress(
				ctx, staticutil.DepositPkScripts(
					f.loopIn.Deposits,
				),
			)
		if err != nil {
			err = fmt.Errorf("unable to create static address "+
				"change output: %w", err)

			return returnError(err)
		}

		changeOutput, err = staticutil.ChangeOutput(
			f.loopIn.ChangeAddressParams, changeAmount,
		)
		if err != nil {
			err = fmt.Errorf("unable to prepare static address "+
				"change output: %w", err)

			return returnError(err)
		}
	}

	// Derive a client key for the HTLC.
	keyDesc, err := f.cfg.WalletKit.DeriveNextKey(
		ctx, swap.StaticSingleAddressKeyFamily,
	)
	if err != nil {
		err = fmt.Errorf("unable to derive client htlc key: %w", err)

		return returnError(err)
	}
	f.loopIn.ClientPubkey = keyDesc.PubKey
	f.loopIn.HtlcKeyLocator = keyDesc.KeyLocator

	// Create the swap invoice in lnd.
	_, swapInvoice, err := f.cfg.LndClient.AddInvoice(
		ctx, &invoicesrpc.AddInvoiceData{
			Preimage:   &swapPreimage,
			Value:      lnwire.NewMSatFromSatoshis(swapInvoiceAmt),
			Memo:       "static address loop-in",
			Expiry:     3600 * 24 * 365,
			RouteHints: f.loopIn.RouteHints,
			Private:    true,
		},
	)
	if err != nil {
		err = fmt.Errorf("unable to create swap invoice: %w", err)

		return returnError(err)
	}
	f.loopIn.SwapInvoice = swapInvoice

	// From here until CreateLoopIn succeeds, any error path would otherwise
	// leave behind a live invoice with no persisted swap to recover it.
	invoiceNeedsCleanup = true

	depositDescriptors, err := staticutil.DepositAddressDescriptors(
		f.loopIn.Deposits,
	)
	if err != nil {
		err = fmt.Errorf("unable to prepare static address input "+
			"proofs: %w", err)

		return returnError(err)
	}

	loopInReq := &swapserverrpc.ServerStaticAddressLoopInRequest{
		SwapHash:         f.loopIn.SwapHash[:],
		DepositOutpoints: f.loopIn.DepositOutpoints,
		Amount:           uint64(f.loopIn.SelectedAmount),
		HtlcClientPubKey: f.loopIn.ClientPubkey.SerializeCompressed(),
		SwapInvoice:      f.loopIn.SwapInvoice,
		ProtocolVersion: swapserverrpc.StaticAddressProtocolVersion(
			f.loopIn.ProtocolVersion,
		),
		UserAgent:              loop.UserAgent(f.loopIn.Initiator),
		PaymentTimeoutSeconds:  f.loopIn.PaymentTimeoutSeconds,
		Fast:                   f.loopIn.Fast,
		DepositToClientPubkeys: depositDescriptors,
		ChangeOutput:           changeOutput,
	}
	if f.loopIn.LastHop != nil {
		loopInReq.LastHop = f.loopIn.LastHop
	}

	loopInResp, err := f.cfg.Server.ServerStaticAddressLoopIn(
		ctx, loopInReq,
	)
	if err != nil {
		err = fmt.Errorf("unable to initiate the loop-in with the "+
			"server: %w", err)

		return returnError(err)
	}

	// Pushing empty sigs signals the server that we abandoned the swap
	// attempt.
	pushEmptySigs := func() {
		_, pushErr := f.cfg.Server.PushStaticAddressHtlcSigs(
			ctx, &swapserverrpc.PushStaticAddressHtlcSigsRequest{
				SwapHash: f.loopIn.SwapHash[:],
			},
		)
		if pushErr != nil {
			log.Warnf("unable to push htlc tx sigs to server: %v",
				pushErr)
		}
	}

	// Signing info messages are optional on the wire, but all three are
	// required before we can negotiate the HTLC transactions.
	if loopInResp == nil || loopInResp.StandardHtlcInfo == nil ||
		loopInResp.HighFeeHtlcInfo == nil ||
		loopInResp.ExtremeFeeHtlcInfo == nil {

		pushEmptySigs()

		return returnError(errors.New("server response is missing " +
			"htlc signing info"))
	}

	// Each fee tier must provide one nonce per deposit before signing can
	// index the server's nonce lists.
	for _, tier := range []struct {
		name string
		info *swapserverrpc.ServerHtlcSigningInfo
	}{
		{"standard", loopInResp.StandardHtlcInfo},
		{"high fee", loopInResp.HighFeeHtlcInfo},
		{"extreme fee", loopInResp.ExtremeFeeHtlcInfo},
	} {
		if len(tier.info.Nonces) != len(f.loopIn.Deposits) {
			pushEmptySigs()

			return returnError(fmt.Errorf("invalid %s htlc nonce "+
				"count: got %d, want %d", tier.name,
				len(tier.info.Nonces), len(f.loopIn.Deposits)))
		}
	}

	serverPubkey, err := btcec.ParsePubKey(loopInResp.HtlcServerPubKey)
	if err != nil {
		pushEmptySigs()
		err = fmt.Errorf("unable to parse server pubkey: %w", err)

		return returnError(err)
	}
	f.loopIn.ServerPubkey = serverPubkey

	// Validate if the response parameters are outside our allowed range
	// preventing us from continuing with a swap.
	err = f.cfg.ValidateLoopInContract(
		int32(f.loopIn.InitiationHeight), loopInResp.HtlcExpiry,
	)
	if err != nil {
		pushEmptySigs()
		err = fmt.Errorf("server response parameters are outside "+
			"our allowed range: %w", err)

		return returnError(err)
	}

	expiryErr := validateDepositHtlcExpiry(
		f.loopIn.Deposits, loopInResp.HtlcExpiry,
		f.loopIn.InitiationHeight,
	)
	if expiryErr != nil {
		pushEmptySigs()
		return returnError(expiryErr)
	}

	f.loopIn.HtlcCltvExpiry = loopInResp.HtlcExpiry
	f.htlcServerNonces, err = toNonces(loopInResp.StandardHtlcInfo.Nonces)
	if err != nil {
		pushEmptySigs()
		err = fmt.Errorf("unable to convert server nonces: %w", err)

		return returnError(err)
	}
	f.htlcServerNoncesHighFee, err = toNonces(
		loopInResp.HighFeeHtlcInfo.Nonces,
	)
	if err != nil {
		pushEmptySigs()

		return returnError(err)
	}
	f.htlcServerNoncesExtremelyHighFee, err = toNonces(
		loopInResp.ExtremeFeeHtlcInfo.Nonces,
	)
	if err != nil {
		pushEmptySigs()

		return returnError(err)
	}

	// We need to defend against the server setting high fees for the htlc
	// tx since we might have to sweep the timeout path. We maximally allow
	// a configured percentage of the swap value to be spent on fees.
	amt := float64(swapAmount)
	maxHtlcTxFee := btcutil.Amount(amt *
		f.cfg.MaxStaticAddrHtlcFeePercentage)

	maxHtlcTxBackupFee := btcutil.Amount(amt *
		f.cfg.MaxStaticAddrHtlcBackupFeePercentage)

	htlcWeight := f.loopIn.htlcWeight(hasChange)
	feeRate := chainfee.SatPerKWeight(loopInResp.StandardHtlcInfo.FeeRate)
	fee := feeRate.FeeForWeight(htlcWeight)
	highFeeRate := chainfee.SatPerKWeight(loopInResp.HighFeeHtlcInfo.FeeRate)
	highFee := highFeeRate.FeeForWeight(htlcWeight)
	extremelyHighFeeRate := chainfee.SatPerKWeight(
		loopInResp.ExtremeFeeHtlcInfo.FeeRate,
	)
	extremelyHighFee := extremelyHighFeeRate.FeeForWeight(htlcWeight)

	f.Debugf("htlc fee validation: "+
		"deposit_count=%d, total_deposit=%v, "+
		"swap_amount=%v, change_amount=%v, has_change=%v, "+
		"htlc_weight=%v, standard_fee_rate=%v, standard_fee=%v, "+
		"high_fee_rate=%v, high_fee=%v, extreme_fee_rate=%v, "+
		"extreme_fee=%v, max_fee=%v, max_backup_fee=%v",
		len(f.loopIn.Deposits), totalDepositAmount, swapAmount,
		changeAmount, hasChange, htlcWeight, feeRate, fee, highFeeRate,
		highFee, extremelyHighFeeRate, extremelyHighFee, maxHtlcTxFee,
		maxHtlcTxBackupFee)

	if fee > maxHtlcTxFee {
		// Abort the swap by pushing empty sigs to the server.
		pushEmptySigs()

		f.Errorf("server standard htlc tx fee is higher than the "+
			"configured allowed maximum: %v > %v "+
			"(fee_rate=%v, weight=%v)",
			fee, maxHtlcTxFee, feeRate, htlcWeight)

		return returnError(ErrFeeTooHigh)
	}
	f.loopIn.HtlcTxFeeRate = feeRate

	if highFee > maxHtlcTxBackupFee {
		// Abort the swap by pushing empty sigs to the server.
		pushEmptySigs()

		f.Errorf("server high-fee htlc backup tx fee is higher "+
			"than the configured allowed maximum: %v > %v "+
			"(fee_rate=%v, weight=%v)",
			highFee, maxHtlcTxBackupFee, highFeeRate, htlcWeight)

		return returnError(ErrFeeTooHigh)
	}
	f.loopIn.HtlcTxHighFeeRate = highFeeRate

	if extremelyHighFee > maxHtlcTxBackupFee {
		// Abort the swap by pushing empty sigs to the server.
		pushEmptySigs()

		f.Errorf("server extreme-fee htlc backup tx fee is "+
			"higher than the configured allowed maximum: %v > %v "+
			"(fee_rate=%v, weight=%v)",
			extremelyHighFee, maxHtlcTxBackupFee,
			extremelyHighFeeRate, htlcWeight)

		return returnError(ErrFeeTooHigh)
	}
	f.loopIn.HtlcTxExtremelyHighFeeRate = extremelyHighFeeRate

	// Derive the sweep address for the htlc timeout sweep tx.
	sweepAddress, err := f.cfg.WalletKit.NextAddr(
		ctx, lnwallet.DefaultAccountName,
		walletrpc.AddressType_TAPROOT_PUBKEY, false,
	)
	if err != nil {
		pushEmptySigs()
		err = fmt.Errorf("unable to derive htlc timeout sweep "+
			"address: %w", err)

		return returnError(err)
	}
	f.loopIn.HtlcTimeoutSweepAddress = sweepAddress

	// Retain unconfirmed funding ancestry before releasing any signatures.
	// lnd can forget the original after replacement, so its absence alone
	// cannot later establish that the signed HTLC can never confirm.
	fundingTxs, fundingErr := fundingTransactions(
		ctx, f.cfg.LndClient, f.loopIn.Deposits,
	)
	if fundingErr != nil {
		pushEmptySigs()
		return returnError(fundingErr)
	}
	f.loopIn.FundingTxs = fundingTxs

	// Only persist and import change after the server response and local
	// checks succeed. Rejected attempts consume a key but create no change
	// address row or wallet watch. Activation and swap persistence must both
	// complete before the next state can release any spend signatures.
	if hasChange {
		err := f.cfg.AddressManager.ActivateChangeAddress(
			ctx, f.loopIn.ChangeAddressParams,
		)
		if err != nil {
			pushEmptySigs()
			return returnError(fmt.Errorf("unable to activate static "+
				"address change output: %w", err))
		}
	}

	// Once the htlc tx is initiated, we store the loop-in in the database.
	err = f.cfg.Store.CreateLoopIn(ctx, f.loopIn)
	if err != nil {
		pushEmptySigs()
		err = fmt.Errorf("unable to store loop-in in db: %w", err)

		return returnError(err)
	}

	// Once the swap is stored, restart/recovery code owns invoice lifecycle.
	invoiceNeedsCleanup = false

	err = f.sendUpdate(ctx)
	if err != nil {
		f.Errorf("Error sending loop-in update: %v", err)
	}

	event = OnHtlcInitiated

	return event
}

// cancelSwapInvoice cancels the current swap invoice using a detached,
// timeout-limited context. Callers that must not proceed while the invoice may
// still be payable can use the returned error to retry.
func (f *FSM) cancelSwapInvoice() error {
	// The swap hash is set before the deposits are locked, so only the
	// stored invoice shows that one was added.
	if f.loopIn.SwapInvoice == "" {
		return nil
	}

	cleanupCtx, cancel := context.WithTimeout(
		context.Background(), defaultInvoiceCleanupTimeout,
	)
	defer cancel()

	err := f.cfg.InvoicesClient.CancelInvoice(cleanupCtx, f.loopIn.SwapHash)
	return err
}

// isInvoiceAlreadySettledError reports whether err shows that lnd refused to
// cancel an invoice because it released the preimage, either for a settled
// invoice or for one whose payment is still pending. gRPC transports lnd's
// error as an Unknown status with the error text.
func isInvoiceAlreadySettledError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, invoices.ErrInvoiceAlreadySettled) {
		return true
	}

	rpcStatus, ok := status.FromError(err)

	return ok && rpcStatus.Code() == codes.Unknown &&
		rpcStatus.Message() == invoices.ErrInvoiceAlreadySettled.Error()
}

// handleInvoiceUpdate applies the monitor state's invoice-update semantics and
// reports whether the update produced a terminal event.
func (f *FSM) handleInvoiceUpdate(update lndclient.InvoiceUpdate) (
	fsm.EventType, bool) {

	switch update.State {
	case invoices.ContractOpen:
		return fsm.NoOp, false

	case invoices.ContractAccepted:
		return fsm.NoOp, false

	// lnd released the preimage, but the payment can still fail. Keep
	// the deposits locked and wait for the final invoice state.
	case invoices.ContractPendingSettle:
		f.Infof("swap invoice preimage released, waiting for the " +
			"payment to settle")

		return fsm.NoOp, false

	case invoices.ContractSettled:
		f.Debugf("received off-chain payment update %v", update.State)
		return OnPaymentReceived, true

	case invoices.ContractCanceled:
		// If the invoice was canceled we only log here since we still need
		// to monitor until the htlc timed out.
		if update.PreimageReleased {
			f.logReleasedInvoiceCanceled()
			return fsm.NoOp, false
		}

		log.Warnf("invoice for swap hash %v canceled", f.loopIn.SwapHash)
		return fsm.NoOp, false

	default:
		// An unknown state is not evidence that the invoice can no longer
		// settle. Keep monitoring rather than leaving the deposits available
		// for reuse.
		f.Warnf("unexpected invoice state %v for swap hash %v",
			update.State, f.loopIn.SwapHash)

		return fsm.NoOp, false
	}
}

// logReleasedInvoiceCanceled logs that lnd canceled the swap invoice after it
// had released its preimage. The payment failed, for example because the
// server reclaimed its htlc on chain, but the server may have learned the
// preimage. With the signed htlc tx, it can then claim the deposits through the
// htlc's success path although the swap invoice wasn't paid.
func (f *FSM) logReleasedInvoiceCanceled() {
	f.Errorf("swap invoice canceled after its preimage was released. " +
		"The server may claim the htlc with the preimage although " +
		"the payment failed")
}

// selectedDepositConfirmationHeights returns the confirmation heights of the
// given deposits for the original deposit outpoints selected by a loop-in.
func selectedDepositConfirmationHeights(selected []string,
	deposits []*deposit.Deposit) map[string]int64 {

	confirmations := make(map[string]int64, len(deposits))
	outpoints := make(map[string]struct{}, len(selected))
	for _, outpoint := range selected {
		outpoints[outpoint] = struct{}{}
	}

	for _, d := range deposits {
		if d == nil {
			continue
		}

		outpoint := d.OutPoint.String()
		confirmationHeight := d.GetConfirmationHeight()

		if _, ok := outpoints[outpoint]; !ok {
			continue
		}

		confirmations[outpoint] = confirmationHeight
	}

	return confirmations
}

// freshDepositConfirmationHeights reloads the loop-in's selected deposits from
// the deposit manager/store and returns their current confirmation heights,
// so recovery does not rely on stale confirmation data.
//
// The reloaded deposits are only read. The loop-in keeps its own deposit
// objects, which are the ones the deposit state machines update; replacing
// them with store copies would make every later state check read copies that
// never change.
func (f *FSM) freshDepositConfirmationHeights(ctx context.Context) (
	map[string]int64, error) {

	if f.cfg.DepositManager == nil || len(f.loopIn.DepositOutpoints) == 0 {
		return selectedDepositConfirmationHeights(
			f.loopIn.DepositOutpoints, f.loopIn.Deposits,
		), nil
	}

	err := f.cfg.DepositManager.EnsureDepositsFresh(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to refresh deposit wallet view: "+
			"%w", err)
	}

	const ignoreUnknownOutpoints = false
	deposits, err := f.cfg.DepositManager.DepositsForOutpoints(
		ctx, f.loopIn.DepositOutpoints, ignoreUnknownOutpoints,
	)
	if err != nil {
		return nil, err
	}

	if len(deposits) != len(f.loopIn.DepositOutpoints) {
		return nil, fmt.Errorf("expected %d selected deposits, got %d",
			len(f.loopIn.DepositOutpoints), len(deposits))
	}

	return selectedDepositConfirmationHeights(
		f.loopIn.DepositOutpoints, deposits,
	), nil
}

// legacyMinConfsReached returns true once every original deposit is confirmed
// and the youngest original deposit has reached the legacy confirmation target.
func legacyMinConfsReached(outpoints []string,
	confirmationHeights map[string]int64, currentHeight int32) bool {

	if currentHeight <= 0 || len(outpoints) == 0 {
		return false
	}

	youngestConfirmation := int64(0)
	for _, outpoint := range outpoints {
		confirmationHeight, ok := confirmationHeights[outpoint]
		if !ok || confirmationHeight <= 0 {
			return false
		}

		if confirmationHeight > youngestConfirmation {
			youngestConfirmation = confirmationHeight
		}
	}

	return int64(currentHeight) >= youngestConfirmation+deposit.MinConfs-1
}

// shouldStartLegacyConfirmationFallback reports whether the local MinConfs
// payment deadline fallback should be armed at the current block height.
//
// The primary path starts the deadline from a server risk-accepted notification.
// This fallback preserves the legacy client-side MinConfs behavior when no risk
// decision has been observed locally: once every original deposit reaches
// MinConfs, the client treats that as enough confirmation-risk clearance to
// start the payment window. The selected deposits' confirmation heights are
// refreshed first so recovered swaps do not depend on stale confirmation
// data.
func (f *FSM) shouldStartLegacyConfirmationFallback(ctx context.Context,
	currentHeight int32) bool {

	depositConfirmationHeights, err := f.freshDepositConfirmationHeights(
		ctx,
	)
	if err != nil {
		f.Warnf("unable to refresh selected deposits for legacy "+
			"confirmation fallback: %v", err)

		return false
	}

	return legacyMinConfsReached(
		f.loopIn.DepositOutpoints, depositConfirmationHeights,
		currentHeight,
	)
}

// depositOutpoints parses the original selected deposit outpoints.
func (f *FSM) depositOutpoints() ([]wire.OutPoint, error) {
	outpoints := make([]wire.OutPoint, len(f.loopIn.DepositOutpoints))
	for i, outpointStr := range f.loopIn.DepositOutpoints {
		outpoint, err := wire.NewOutPointFromString(outpointStr)
		if err != nil {
			return nil, fmt.Errorf("invalid deposit outpoint "+
				"%q: %w", outpointStr, err)
		}

		outpoints[i] = *outpoint
	}

	return outpoints, nil
}

// htlcTxInputs returns the deposit outpoints the htlc tx spends. That is the
// outpoint snapshot the htlc tx was signed for. The deposit rows of a
// recovered swap can differ from it. Swaps without a snapshot, or with one
// that can't be parsed, use the rows.
func (f *FSM) htlcTxInputs() []wire.OutPoint {
	if len(f.loopIn.DepositOutpoints) > 0 {
		outpoints, err := f.depositOutpoints()
		if err == nil {
			return outpoints
		}

		f.Warnf("using the deposit rows as the htlc tx inputs: %v",
			err)
	}

	return f.loopIn.Outpoints()
}

// watchedDeposit returns the first deposit outpoint the htlc tx spends for
// which the swap still has a deposit with static address parameters, and the
// pkScript of that deposit. Every htlc tx variant spends all of the signed
// outpoints, so the spend of any one of them finds the htlc tx.
func (f *FSM) watchedDeposit() (*wire.OutPoint, []byte, error) {
	for _, outpoint := range f.htlcTxInputs() {
		for _, d := range f.loopIn.Deposits {
			if d == nil || d.AddressParams == nil ||
				d.OutPoint != outpoint {

				continue
			}

			return &outpoint, d.AddressParams.PkScript, nil
		}
	}

	return nil, nil, errors.New("no deposit with static address " +
		"parameters to watch")
}

// originalDepositOutpointUnavailable reports whether an original selected
// deposit outpoint is missing from lnd's wallet transactions or spent by one
// of them. This is lnd's wallet view, not the chain's UTXO set, and it doesn't
// say what spent or removed the outpoint.
func (f *FSM) originalDepositOutpointUnavailable(ctx context.Context) (
	bool, error) {

	if f.cfg.TxOutChecker == nil || len(f.loopIn.DepositOutpoints) == 0 {
		return false, nil
	}

	outpoints, err := f.depositOutpoints()
	if err != nil {
		return false, err
	}

	txOuts, err := f.cfg.TxOutChecker.GetTxOuts(ctx, outpoints)
	if err != nil {
		return false, fmt.Errorf("unable to get txouts: %w", err)
	}

	for _, outpoint := range outpoints {
		if txOuts[outpoint] == nil {
			return true, nil
		}
	}

	return false, nil
}

// htlcTxSpentDeposits reports whether lnd's wallet lists a transaction that
// spends an original selected deposit and pays to the swap's htlc. Only the
// htlc tx does both, so a deposit that is gone for another reason, for example
// because its funding transaction was replaced, doesn't count, unless lnd
// still lists an htlc tx that spent it.
func (f *FSM) htlcTxSpentDeposits(ctx context.Context,
	htlcPkScript []byte) (bool, error) {

	if f.cfg.TxOutChecker == nil || len(f.loopIn.DepositOutpoints) == 0 {
		return false, nil
	}

	outpoints, err := f.depositOutpoints()
	if err != nil {
		return false, err
	}

	spent, err := f.cfg.TxOutChecker.SpentByTxPayingTo(
		ctx, outpoints, htlcPkScript,
		htlcTxSearchStartHeight(f.loopIn.InitiationHeight),
	)
	if err != nil {
		return false, fmt.Errorf("unable to look up deposit "+
			"spender: %w", err)
	}

	return spent, nil
}

// htlcTxReorgLookback is how many blocks below the swap's initiation height
// the htlc tx lookup starts. The htlc tx can only be created after the swap
// starts, but after a reorg it can confirm in a block below the height the
// client saw at initiation.
const htlcTxReorgLookback = 144

// htlcTxSearchStartHeight returns the lowest block height at which the swap's
// htlc tx is looked up, clamped to zero. Swaps without an initiation height
// search the whole wallet history.
func htlcTxSearchStartHeight(initiationHeight uint32) int32 {
	if initiationHeight <= htlcTxReorgLookback {
		return 0
	}

	return int32(initiationHeight - htlcTxReorgLookback)
}

// SignHtlcTxAction is called if the htlc was initialized and the server
// provided the necessary information to construct the htlc tx. We sign the htlc
// tx and send the signatures to the server.
func (f *FSM) SignHtlcTxAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	var err error

	// handleError fails the swap for an error before the signatures are
	// pushed. If the error comes from a shutdown, the swap is left in
	// SignHtlcTx with its invoice open instead. Failing it would cancel
	// the invoice while the new state can no longer be stored. The swap
	// would then recover into MonitorInvoiceAndHtlcTx with a canceled
	// invoice, which never starts the payment deadline, and hold its
	// deposits until the htlc expiry.
	handleError := func(err error) fsm.EventType {
		if ctx.Err() != nil {
			f.Warnf("stopping before the htlc tx was signed: %v",
				err)

			return fsm.NoOp
		}

		return f.HandleError(err)
	}

	outpointUnavailable, err := f.originalDepositOutpointUnavailable(ctx)
	if err != nil {
		return handleError(err)
	}
	if outpointUnavailable {
		err = errors.New("original deposit outpoint no longer available")
		f.Warnf("%v, canceling swap invoice", err)
		if cancelErr := f.cancelSwapInvoice(); cancelErr != nil {
			f.Warnf("unable to cancel invoice for swap %v: %v",
				f.loopIn.SwapHash, cancelErr)
		}

		return f.HandleError(err)
	}

	err = f.checkDepositsAvailable(ctx)
	if err != nil {
		return handleError(err)
	}

	// Create a musig2 session for each deposit and different htlc tx fee
	// rates.
	createSession := staticutil.CreateMusig2Sessions
	htlcSessions, clientHtlcNonces, err := createSession(
		ctx, f.cfg.Signer, f.loopIn.Deposits,
	)
	if err != nil {
		err = fmt.Errorf("unable to create musig2 sessions: %w", err)

		return handleError(err)
	}
	defer f.cleanUpSessions(ctx, htlcSessions)

	htlcSessionsHighFee, highFeeNonces, err := createSession(
		ctx, f.cfg.Signer, f.loopIn.Deposits,
	)
	if err != nil {
		return handleError(err)
	}
	defer f.cleanUpSessions(ctx, htlcSessionsHighFee)

	htlcSessionsExtremelyHighFee, extremelyHighNonces, err := createSession(
		ctx, f.cfg.Signer, f.loopIn.Deposits,
	)
	if err != nil {
		err = fmt.Errorf("unable to convert nonces: %w", err)
		return handleError(err)
	}
	defer f.cleanUpSessions(ctx, htlcSessionsExtremelyHighFee)

	// Create the htlc txns for different fee rates.
	htlcTx, err := f.loopIn.createHtlcTx(
		f.cfg.ChainParams, f.loopIn.HtlcTxFeeRate,
		f.cfg.MaxStaticAddrHtlcFeePercentage,
	)
	if err != nil {
		return handleError(err)
	}
	htlcTxHighFee, err := f.loopIn.createHtlcTx(
		f.cfg.ChainParams, f.loopIn.HtlcTxHighFeeRate,
		f.cfg.MaxStaticAddrHtlcBackupFeePercentage,
	)
	if err != nil {
		return handleError(err)
	}
	htlcTxExtremelyHighFee, err := f.loopIn.createHtlcTx(
		f.cfg.ChainParams, f.loopIn.HtlcTxExtremelyHighFeeRate,
		f.cfg.MaxStaticAddrHtlcBackupFeePercentage,
	)
	if err != nil {
		err = fmt.Errorf("unable to create the htlc tx: %w", err)
		return handleError(err)
	}

	// Next we'll get our htlc tx signatures for different fee rates.
	htlcSigs, err := f.loopIn.signMusig2Tx(
		ctx, htlcTx, f.cfg.Signer, htlcSessions, f.htlcServerNonces,
	)
	if err != nil {
		err = fmt.Errorf("unable to sign htlc tx: %w", err)
		return handleError(err)
	}

	htlcSigsHighFee, err := f.loopIn.signMusig2Tx(
		ctx, htlcTxHighFee, f.cfg.Signer, htlcSessionsHighFee,
		f.htlcServerNoncesHighFee,
	)
	if err != nil {
		return handleError(err)
	}
	htlcSigsExtremelyHighFee, err := f.loopIn.signMusig2Tx(
		ctx, htlcTxExtremelyHighFee, f.cfg.Signer,
		htlcSessionsExtremelyHighFee, f.htlcServerNoncesExtremelyHighFee,
	)
	if err != nil {
		return handleError(err)
	}

	// Push htlc tx sigs to server.
	pushHtlcReq := &swapserverrpc.PushStaticAddressHtlcSigsRequest{
		SwapHash: f.loopIn.SwapHash[:],
		StandardHtlcInfo: &swapserverrpc.ClientHtlcSigningInfo{
			Nonces: clientHtlcNonces,
			Sigs:   htlcSigs,
		},
		HighFeeHtlcInfo: &swapserverrpc.ClientHtlcSigningInfo{
			Nonces: highFeeNonces,
			Sigs:   htlcSigsHighFee,
		},
		ExtremeFeeHtlcInfo: &swapserverrpc.ClientHtlcSigningInfo{
			Nonces: extremelyHighNonces,
			Sigs:   htlcSigsExtremelyHighFee,
		},
	}
	_, err = f.cfg.Server.PushStaticAddressHtlcSigs(ctx, pushHtlcReq)
	if err != nil {
		// An error doesn't mean that the server didn't get our
		// signatures, so it may still publish the htlc tx. Keep the
		// deposits and monitor the htlc as after a successful push.
		f.Warnf("unable to push htlc tx sigs to server: %v, "+
			"monitoring the htlc tx", err)
	}

	// Note:
	// From here on we need to monitor for the htlc tx hitting the chain
	// until the invoice is settled because the server can now publish the
	// htlc tx without paying the invoice. In this case we need to wait till
	// the htlc times out and then sweep it back to us.
	return OnHtlcTxSigned
}

// checkDepositsAvailable verifies that all loop-in deposits are still available
// before the client signs the HTLC transaction.
func (f *FSM) checkDepositsAvailable(ctx context.Context) error {
	outpoints, err := f.validateSigningDepositOutpoints()
	if err != nil {
		return err
	}

	if f.cfg.TxOutChecker == nil {
		return nil
	}

	txOuts, err := f.cfg.TxOutChecker.GetTxOuts(ctx, outpoints)
	if err != nil {
		return fmt.Errorf("unable to check deposits: %w", err)
	}

	for _, outpoint := range outpoints {
		if txOuts[outpoint] == nil {
			return fmt.Errorf("deposit %v is no longer available",
				outpoint)
		}
	}

	return nil
}

// validateSigningDepositOutpoints verifies that the current deposit rows match
// the server-side outpoint snapshot before signing the HTLC transaction.
func (f *FSM) validateSigningDepositOutpoints() ([]wire.OutPoint, error) {
	currentOutpoints := f.loopIn.Outpoints()
	if len(f.loopIn.DepositOutpoints) == 0 {
		return currentOutpoints, nil
	}

	if len(f.loopIn.DepositOutpoints) != len(currentOutpoints) {
		return nil, fmt.Errorf("deposit outpoint snapshot has %d "+
			"outpoints, current deposits have %d",
			len(f.loopIn.DepositOutpoints), len(currentOutpoints))
	}

	snapshotOutpoints := make(
		[]wire.OutPoint, len(f.loopIn.DepositOutpoints),
	)
	for i, snapshot := range f.loopIn.DepositOutpoints {
		outpoint, err := wire.NewOutPointFromString(snapshot)
		if err != nil {
			return nil, fmt.Errorf("unable to parse deposit "+
				"outpoint snapshot %q: %w", snapshot, err)
		}

		snapshotOutpoints[i] = *outpoint
		if *outpoint != currentOutpoints[i] {
			return nil, fmt.Errorf("deposit outpoint snapshot "+
				"mismatch at index %d: snapshot %v, "+
				"current %v", i, outpoint, currentOutpoints[i])
		}
	}

	return snapshotOutpoints, nil
}

// cleanUpSessions releases allocated memory of the musig2 sessions.
func (f *FSM) cleanUpSessions(ctx context.Context,
	sessions []*input.MuSig2SessionInfo) {

	for _, s := range sessions {
		err := f.cfg.Signer.MuSig2Cleanup(
			context.WithoutCancel(ctx), s.SessionID,
		)
		if err != nil {
			f.Warnf("unable to cleanup musig2 session: %v", err)
		}
	}
}

// MonitorInvoiceAndHtlcTxAction is called after the htlc tx has been signed by
// us. The server from here on has the ability to publish the htlc tx. If the
// server publishes the htlc tx without paying the invoice, we have to monitor
// for the timeout path and sweep the funds back to us. If, while waiting for
// the htlc timeout, our invoice gets paid, the swap is considered successful,
// and we can stop monitoring the htlc confirmation and continue to sign the
// sweepless sweep.
func (f *FSM) MonitorInvoiceAndHtlcTxAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	retryMonitor := func(err error) fsm.EventType {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		f.Errorf("monitoring failed: %v, retrying", err)

		invoice, lookupErr := f.cfg.LndClient.LookupInvoice(
			ctx, f.loopIn.SwapHash,
		)
		if lookupErr == nil && invoice.State == invoices.ContractSettled {
			return OnPaymentReceived
		}

		select {
		case <-time.After(monitorRetryDelay):
			return OnRecover

		case <-ctx.Done():
			return fsm.NoOp
		}
	}

	// Subscribe to the state of the swap invoice. If upon restart recovery,
	// we land here and observe that the invoice is already canceled, the
	// payment timeout was hit or the swap was failing when loopd stopped,
	// and the timeout of the htlc was not reached yet.
	// So we want to wait until the htlc timeout path opens up so that we
	// could sweep the funds back to us if the server published it without
	// paying the invoice.
	subscribeCtx, cancelInvoiceSubscription := context.WithCancel(ctx)
	defer cancelInvoiceSubscription()

	invoiceUpdateChan, invoiceErrChan, err :=
		f.cfg.InvoicesClient.SubscribeSingleInvoice(
			subscribeCtx, f.loopIn.SwapHash,
		)
	if err != nil {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		err = fmt.Errorf("unable to subscribe to swap "+
			"invoice: %w", err)

		return retryMonitor(err)
	}

	htlc, err := f.loopIn.getHtlc(f.cfg.ChainParams)
	if err != nil {
		err = fmt.Errorf("unable to get htlc: %w", err)

		return retryMonitor(err)
	}

	// Subscribe to htlc tx confirmation.
	reorgChan := make(chan struct{}, 1)

	// htlcTxid is set once the htlc tx is known from the spend of the
	// deposits. The confirmation is then registered for that tx only.
	var htlcTxid *chainhash.Hash

	// registerHtlcConf registers for the HTLC transaction confirmation using
	// the current reorg channel.
	registerHtlcConf := func() (chan *chainntnfs.TxConfirmation, chan error,
		error) {

		return f.cfg.ChainNotifier.RegisterConfirmationsNtfn(
			ctx, htlcTxid, htlc.PkScript, defaultConfTarget,
			int32(f.loopIn.InitiationHeight),
			lndclient.WithReOrgChan(reorgChan),
		)
	}

	htlcConfChan, htlcErrConfChan, err := registerHtlcConf()
	if err != nil {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		err = fmt.Errorf("unable to monitor htlc tx confirmation: %w",
			err)

		return retryMonitor(err)
	}

	// registerDepositSpend registers for the spend of a deposit the htlc
	// tx spends. It is used to find the htlc tx after a confirmation of a
	// tx that pays to the htlc but isn't the htlc tx. The spend watch
	// reports its own reorgs, because lnd before v0.21 sends no reorg for
	// a confirmation it didn't report yet. Each registration has its own
	// reorg channel, so a replaced registration can't report a reorg a
	// second time.
	var (
		depositSpendChan      chan *chainntnfs.SpendDetail
		depositSpendErrChan   chan error
		depositSpendReorgChan chan struct{}
	)
	registerDepositSpend := func() error {
		outpoint, pkScript, err := f.watchedDeposit()
		if err != nil {
			return err
		}

		depositSpendReorgChan = make(chan struct{}, 1)
		depositSpendChan, depositSpendErrChan, err =
			f.cfg.ChainNotifier.RegisterSpendNtfn(
				ctx, outpoint, pkScript,
				int32(f.loopIn.InitiationHeight),
				lndclient.WithReOrgChan(depositSpendReorgChan),
			)

		return err
	}

	// Subscribe to new blocks.
	registerBlocks := f.cfg.ChainNotifier.RegisterBlockEpochNtfn
	blockChan, blockChanErr, err := registerBlocks(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		err = fmt.Errorf("unable to subscribe to new blocks: %w", err)

		return retryMonitor(err)
	}

	// The watcher keeps notification normalization and timestamp restoration
	// outside of the swap-state handling below.
	riskWatcher := newConfirmationRiskWatcher(
		f.cfg, f.loopIn.SwapHash, f.Warnf,
	)
	riskUpdateChan, cancelRiskNotificationSubscriptions :=
		riskWatcher.subscribe(ctx)
	defer cancelRiskNotificationSubscriptions()

	// Look up the current invoice state after registering subscriptions so
	// recovery can resume the payment deadline from the latest known state.
	invoice, err := f.cfg.LndClient.LookupInvoice(ctx, f.loopIn.SwapHash)
	if err != nil {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		// A failed lookup leaves the invoice state unknown. The active
		// subscription can still provide an authoritative update, so keep
		// monitoring and, most importantly, keep the deposits locked.
		f.Warnf("unable to look up invoice by swap hash: %v", err)
		invoice = &lndclient.Invoice{}
	}

	// A settled invoice always takes precedence over a recovered risk
	// rejection or an elapsed payment deadline.
	if invoice.State == invoices.ContractSettled {
		return OnPaymentReceived
	}

	invoiceCanceledForNonPayment := invoice.State == invoices.ContractCanceled
	htlcConfirmed := false
	if invoiceCanceledForNonPayment {
		if invoice.PreimageReleased {
			f.logReleasedInvoiceCanceled()
		}

		// If the invoice was canceled previously we end our
		// subscription to invoice updates.
		cancelInvoiceSubscription()
	}

	// Create the swap payment timeout timer after the server confirms
	// confirmation risk was accepted. If a server does not support risk
	// notifications, fall back after the legacy deposit confirmation depth.
	var (
		deadlineChan    <-chan time.Time
		deadlineTimer   *time.Timer
		deadlineStarted bool
	)
	// Stop the payment deadline timer when leaving the monitor action.
	defer func() {
		if deadlineTimer != nil {
			deadlineTimer.Stop()
		}
	}()

	// Deposit transitions update the manager's canonical objects. Recovery
	// can retain store copies when only some original deposits remain active.
	depositInState := func(d *deposit.Deposit, state fsm.StateType) bool {
		if d == nil {
			return false
		}
		if f.cfg.DepositManager != nil {
			active, ok := f.cfg.DepositManager.
				AllStringOutpointsActiveDeposits(
					[]string{d.OutPoint.String()}, fsm.EmptyState,
				)
			if ok && len(active) == 1 && active[0] != nil {
				d = active[0]
			}
		}
		return d.IsInState(state)
	}

	// depositsInState reports whether all selected deposits are currently
	// in the requested state.
	depositsInState := func(state fsm.StateType) bool {
		if len(f.loopIn.Deposits) == 0 {
			return false
		}

		for _, d := range f.loopIn.Deposits {
			if !depositInState(d, state) {
				return false
			}
		}

		return true
	}

	// A timeout lock can survive a restart before the confirmation is
	// replayed. Ignore locks now owned by another swap, and do not infer
	// confirmation from an ambiguous ownership mapping.
	for _, d := range f.loopIn.Deposits {
		if !depositInState(d, deposit.SweepHtlcTimeout) {
			continue
		}
		if f.cfg.DepositManager == nil {
			continue
		}
		owner, known := f.cfg.DepositManager.GetLoopInClaim(d.OutPoint)
		if known && owner == f.loopIn.SwapHash {
			htlcConfirmed = true
			break
		}
	}

	// startPaymentDeadline arms the server payment timeout from the decision
	// time when one is available.
	startPaymentDeadline := func(reason string, startedAt time.Time) {
		if deadlineStarted || invoice.State == invoices.ContractCanceled {
			return
		}

		timeout := f.loopIn.PaymentTimeoutDuration()
		if !startedAt.IsZero() {
			timeout -= time.Since(startedAt)
			if timeout < 0 {
				timeout = 0
			}
		}

		f.Infof("starting payment deadline after %s", reason)
		deadlineTimer = time.NewTimer(timeout)
		deadlineChan = deadlineTimer.C
		deadlineStarted = true
	}

	depositsLockedForHtlcTimeout := depositsInState(
		deposit.SweepHtlcTimeout,
	)

	// mapDepositsToSwap maps the swap's deposits to the swap, in memory
	// and in the store. It is only called once they are locked for its
	// htlc timeout sweep, so that a deposit another swap completed with
	// stays with that swap.
	mapDepositsToSwap := func(reason string) error {
		depositsToSwap := make(
			map[deposit.ID]lntypes.Hash, len(f.loopIn.Deposits),
		)
		claimed := make(
			[]*deposit.Deposit, 0, len(f.loopIn.Deposits),
		)
		for _, d := range f.loopIn.Deposits {
			if d != nil {
				depositsToSwap[d.ID] = f.loopIn.SwapHash
				claimed = append(claimed, d)
			}
		}

		// Another swap may have locked the deposits in the meantime.
		// Make this swap their in-memory owner too, so that the other
		// swap isn't taken for the owner of this htlc timeout sweep.
		err := f.cfg.DepositManager.ClaimHtlcTimeoutDeposits(
			ctx, claimed, f.loopIn.SwapHash,
		)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return fmt.Errorf("unable to claim deposits for the "+
				"swap after %s: %w", reason, err)
		}

		err = f.cfg.Store.BatchMapDepositsToSwapHashes(
			ctx, depositsToSwap,
		)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return fmt.Errorf("unable to map deposits to the swap "+
				"after %s: %w", reason, err)
		}

		return nil
	}

	// signedOutpoints are the deposits the swap signed its htlc tx for.
	signedOutpoints, err := f.loopIn.signedOutpoints()
	if err != nil {
		f.Warnf("unable to determine the deposits of the htlc tx: %v",
			err)
	}

	// htlcSpendsDeposits is set if the confirmed tx spends exactly the
	// swap's signed deposits. The confirmation is registered by script, so
	// any tx paying to the htlc script confirms it.
	htlcSpendsDeposits := false

	// addSpentDeposits replaces the swap's deposits with all its signed
	// deposits, in signed order, if some are missing after a restart. The
	// htlc timeout sweep only accepts an htlc tx that spends exactly the
	// swap's deposits. If any is no longer active, none are added.
	addSpentDeposits := func(signed []wire.OutPoint) {
		have := make(map[wire.OutPoint]struct{}, len(f.loopIn.Deposits))
		for _, d := range f.loopIn.Deposits {
			if d != nil {
				have[d.OutPoint] = struct{}{}
			}
		}

		var missing []string
		signedStrings := make([]string, 0, len(signed))
		for _, op := range signed {
			signedStrings = append(signedStrings, op.String())
			if _, ok := have[op]; !ok {
				missing = append(missing, op.String())
			}
		}
		if len(missing) == 0 {
			return
		}

		// Use the deposit manager's own deposits, which the deposit
		// state machines update, not copies from the store, in signed
		// order.
		deposits, ok := f.cfg.DepositManager.
			AllStringOutpointsActiveDeposits(
				signedStrings, fsm.EmptyState,
			)
		if !ok {
			f.Errorf("htlc tx spent deposits %v that aren't all "+
				"active, not adding %v to the swap", signedStrings,
				missing)

			return
		}

		f.Infof("htlc tx spent deposits %v that are missing from the "+
			"swap, adding them", missing)

		f.loopIn.Deposits = deposits

		// The added deposits may not be locked for the htlc timeout
		// sweep yet.
		depositsLockedForHtlcTimeout = false
	}

	// findConfirmedHtlcSpend looks up the confirmed htlc tx in lnd's
	// wallet. The swap can get to its htlc timeout sweep without a
	// confirmation from this run, for example if loopd restarts after the
	// htlc expired. It returns an error if the wallet lookup fails, so
	// that the deposits aren't swept before they are mapped.
	findConfirmedHtlcSpend := func() error {
		if htlcSpendsDeposits || len(signedOutpoints) == 0 ||
			f.cfg.TxOutChecker == nil {

			return nil
		}

		tx, err := f.cfg.TxOutChecker.ConfirmedSpendingTx(
			ctx, signedOutpoints[0],
			htlcTxSearchStartHeight(f.loopIn.InitiationHeight),
		)
		if err != nil {
			return fmt.Errorf("unable to look up the spend of "+
				"deposit %v in the wallet: %w",
				signedOutpoints[0], err)
		}
		if tx == nil || !paysTo(tx, htlc.PkScript) ||
			!spendsExactly(tx, signedOutpoints) {

			return nil
		}

		f.Infof("confirmed htlc tx %v found in the wallet", tx.TxHash())

		htlcSpendsDeposits = true
		addSpentDeposits(signedOutpoints)

		return nil
	}

	// mapDepositsIfSpent maps the deposits to the swap only if its own htlc
	// tx spent them.
	mapDepositsIfSpent := func(reason string) error {
		if !htlcSpendsDeposits {
			f.Warnf("no confirmed htlc tx is known to spend the " +
				"deposits of the swap, not mapping them to " +
				"the swap")

			return nil
		}

		return mapDepositsToSwap(reason)
	}

	// transitionDepositsToHtlcTimeout locks deposits into timeout sweeping once
	// the HTLC is confirmed and the invoice cannot be paid.
	transitionDepositsToHtlcTimeout := func(reason string) error {
		err := findConfirmedHtlcSpend()
		if err != nil {
			return err
		}

		if depositsLockedForHtlcTimeout ||
			depositsInState(deposit.SweepHtlcTimeout) {

			// Map them again, in case loopd stopped between locking
			// and mapping them.
			err = mapDepositsIfSpent(reason)
			if err != nil {
				return err
			}

			depositsLockedForHtlcTimeout = true
			return nil
		}

		depositsToTransition := make(
			[]*deposit.Deposit, 0, len(f.loopIn.Deposits),
		)
		for _, d := range f.loopIn.Deposits {
			if d == nil {
				return fmt.Errorf("nil deposit in swap %v",
					f.loopIn.SwapHash)
			}

			if depositInState(d, deposit.SweepHtlcTimeout) {
				continue
			}

			depositsToTransition = append(depositsToTransition, d)
		}

		transitionErr := f.cfg.DepositManager.TransitionDeposits(
			ctx, depositsToTransition,
			deposit.OnSweepingHtlcTimeout,
			deposit.SweepHtlcTimeout,
		)
		if transitionErr != nil {
			// WaitForState can report cancellation after the deposit FSMs
			// already reached the target state. Do not turn that shutdown
			// error into success: the monitor must return NoOp and remain
			// recoverable instead of advancing the loop-in FSM.
			if ctx.Err() != nil {
				return ctx.Err()
			}

			// The transition can return an error after every deposit
			// already reached the target state. Treat that as
			// success, but never advance with a partial transition.
			if !depositsInState(deposit.SweepHtlcTimeout) {
				return fmt.Errorf("unable to transition deposits "+
					"to the htlc timeout sweeping state after "+
					"%s: %w", reason, transitionErr)
			}
		}
		if !depositsInState(deposit.SweepHtlcTimeout) {
			return fmt.Errorf("not all deposits reached the htlc timeout "+
				"sweeping state after %s", reason)
		}

		err = mapDepositsIfSpent(reason)
		if err != nil {
			return err
		}

		depositsLockedForHtlcTimeout = true

		return nil
	}

	// startLegacyFallback starts the payment deadline once the old local
	// minimum-confirmation rule has been satisfied.
	startLegacyFallback := func(reason string, currentHeight int32) {
		if deadlineStarted || invoice.State == invoices.ContractCanceled ||
			f.loopIn.ConfirmationRiskDecision !=
				ConfirmationRiskDecisionNone {

			return
		}

		if f.shouldStartLegacyConfirmationFallback(ctx, currentHeight) {
			decisionTime, ok := riskWatcher.durableDecisionTime(
				ctx, ConfirmationRiskDecisionAccepted,
			)
			if !ok {
				return
			}

			f.loopIn.ConfirmationRiskDecision =
				ConfirmationRiskDecisionAccepted
			f.loopIn.ConfirmationRiskDecisionTime = decisionTime
			startPaymentDeadline(reason, decisionTime)
		}
	}

	// cancelInvoice only marks the invoice canceled after lnd acknowledges
	// the request or the lookup/subscription already observed that state.
	// Failures recover the monitor state without releasing deposits. It
	// returns the event to recover with, whether the invoice is canceled,
	// and whether its payment is pending. If lnd released the preimage, it
	// refuses to cancel the invoice, and the payment can still settle. The
	// monitor then keeps the deposits locked and waits for the final
	// invoice state.
	cancelInvoice := func(reason string) (fsm.EventType, bool, bool) {
		if invoice.State == invoices.ContractPendingSettle {
			f.Infof("%s, but the swap invoice preimage was "+
				"released, waiting for the payment to settle",
				reason)

			return fsm.NoOp, false, true
		}

		if invoice.State != invoices.ContractCanceled {
			f.Errorf("%s, canceling invoice", reason)
			err := f.cancelSwapInvoice()
			switch {
			case err == nil:

			// The invoice subscription reports whether the
			// payment settles or fails.
			case isInvoiceAlreadySettledError(err):
				f.Infof("swap invoice preimage already " +
					"released, waiting for the payment " +
					"to settle")
				invoice.State = invoices.ContractPendingSettle

				return fsm.NoOp, false, true

			default:
				return retryMonitor(err), false, false
			}
		}

		cancelInvoiceSubscription()
		invoice.State = invoices.ContractCanceled
		invoiceCanceledForNonPayment = true

		return fsm.NoOp, true, false
	}

	// All HTLC variants spend every original. One positively unspent original
	// therefore rules out a historical HTLC confirmation, even when another
	// deposit's funding was replaced. A confirmed non-HTLC spend is positive
	// conflict proof too; absent wallet history alone never is.
	canReleaseDeposits := func(reason string) bool {
		if f.cfg.TxOutChecker == nil ||
			len(f.loopIn.DepositOutpoints) == 0 {

			f.Warnf("cannot release deposits after %s without an "+
				"original-outpoint availability check", reason)
			return false
		}

		outpoints := make([]wire.OutPoint, len(f.loopIn.DepositOutpoints))
		for i, encoded := range f.loopIn.DepositOutpoints {
			outpoint, err := wire.NewOutPointFromString(encoded)
			if err != nil {
				f.Warnf("cannot parse original deposit after %s: %v",
					reason, err)
				return false
			}
			outpoints[i] = *outpoint
		}

		var (
			outputs  map[wire.OutPoint]*wire.TxOut
			conflict bool
			err      error
		)
		if checker, ok := f.cfg.TxOutChecker.(depositSpendChecker); ok {
			outputs, conflict, err = checker.CheckDepositSpend(
				ctx, outpoints, htlc.PkScript, f.loopIn.FundingTxs,
			)
		} else {
			outputs, err = f.cfg.TxOutChecker.GetTxOuts(ctx, outpoints)
		}
		if err != nil {
			f.Warnf("cannot determine deposit availability after "+
				"%s: %v", reason, err)
			return false
		}

		releaseAllowed := conflict
		for _, outpoint := range outpoints {
			releaseAllowed = releaseAllowed || outputs[outpoint] != nil
		}
		if !releaseAllowed {
			return false
		}

		// A disconnected HTLC can disappear from wallet history while its
		// signatures remain valid. Keep its timeout monitor unless a different
		// swap is positively known to own that deposit's timeout recovery.
		for _, d := range f.loopIn.Deposits {
			if !depositInState(d, deposit.SweepHtlcTimeout) {
				continue
			}
			if f.cfg.DepositManager == nil {
				return false
			}
			owner, known := f.cfg.DepositManager.GetLoopInClaim(d.OutPoint)
			if !known || owner == f.loopIn.SwapHash {
				return false
			}
		}
		return true
	}

	// Cancellation may precede a temporary wallet failure or delayed conflict
	// confirmation. Retry on blocks rather than abandoning release when the
	// one-shot payment timer has fired. Stop retrying once this owner released
	// its claims; timeout still rechecks positive chain evidence separately.
	depositsReleased := false
	releaseDeposits := func() error {
		if depositsReleased {
			return nil
		}
		if err := f.unlockDeposits(ctx); err != nil {
			return err
		}
		depositsReleased = true
		return nil
	}

	// handleRiskRejected only releases ownership once the invoice cannot
	// settle and the original deposits are still available. Otherwise keep
	// the current monitor alive so a historical HTLC confirmation can arrive.
	handleRiskRejected := func(reason string,
		decisionTime time.Time) (fsm.EventType, bool) {

		f.loopIn.ConfirmationRiskDecision =
			ConfirmationRiskDecisionRejected
		f.loopIn.ConfirmationRiskDecisionTime = decisionTime

		if deadlineTimer != nil {
			deadlineTimer.Stop()
		}
		deadlineChan = nil

		event, canceled, pending := cancelInvoice(
			"server rejected confirmation risk wait after " + reason,
		)
		if pending {
			return fsm.NoOp, false
		}
		if !canceled {
			return event, true
		}

		if htlcConfirmed {
			err := transitionDepositsToHtlcTimeout("risk rejection")
			if err != nil {
				return retryMonitor(err), true
			}
			return fsm.NoOp, false
		}
		spent, err := f.htlcTxSpentDeposits(ctx, htlc.PkScript)
		if err != nil {
			// Keep the existing subscriptions alive. Replaying a stored
			// rejection on every retry can otherwise prevent a delayed
			// HTLC confirmation from ever being processed.
			f.Warnf("cannot determine HTLC spender after risk rejection: %v", err)
			return fsm.NoOp, false
		}
		if spent {
			return fsm.NoOp, false
		}
		if !canReleaseDeposits("risk rejection") {
			return fsm.NoOp, false
		}

		return f.HandleError(fmt.Errorf(
			"server rejected confirmation risk wait after %s", reason,
		)), true
	}

	switch f.loopIn.ConfirmationRiskDecision {
	case ConfirmationRiskDecisionAccepted:
		startPaymentDeadline(
			"recovered risk accepted notification",
			f.loopIn.ConfirmationRiskDecisionTime,
		)

	case ConfirmationRiskDecisionRejected:
		decisionTime := riskWatcher.decisionTime(
			ctx, ConfirmationRiskDecisionRejected,
		)

		event, done := handleRiskRejected(
			"recovered risk rejection", decisionTime,
		)
		if done {
			return event
		}
	}

	info, err := f.cfg.LndClient.GetInfo(ctx)
	if err != nil {
		f.Warnf("unable to query current height for legacy confirmation "+
			"fallback: %v", err)
	} else {
		startLegacyFallback(
			"legacy confirmation fallback", int32(info.BlockHeight),
		)
	}

	for {
		select {
		case conf := <-htlcConfChan:
			// Anyone who knows the htlc script can confirm a tx
			// that pays to it. Only the htlc tx we signed also
			// spends the deposits.
			if conf == nil || !f.isHtlcTx(conf.Tx, htlc.PkScript) {
				switch {
				case conf == nil || conf.Tx == nil:
					f.Warnf("ignoring htlc confirmation " +
						"without a tx")

				default:
					f.Warnf("ignoring confirmation of "+
						"tx %v at height %d that "+
						"pays to the htlc but isn't "+
						"the htlc tx",
						conf.Tx.TxHash(),
						conf.BlockHeight)
				}

				// lnd reports a script match only once, so
				// find the htlc tx from the deposit spend.
				htlcConfChan = nil
				err = registerDepositSpend()
				if err != nil {
					if ctx.Err() != nil {
						return fsm.NoOp
					}

					err = fmt.Errorf("unable to watch "+
						"deposit spend: %w", err)

					return retryMonitor(err)
				}

				continue
			}

			f.Infof("htlc tx confirmed")

			htlcConfirmed = true
			htlcSpendsDeposits = conf != nil &&
				spendsExactly(conf.Tx, signedOutpoints)
			if htlcSpendsDeposits {
				addSpentDeposits(signedOutpoints)
			}
			if invoiceCanceledForNonPayment {
				err = transitionDepositsToHtlcTimeout(
					"htlc confirmation after invoice cancellation",
				)
				if err != nil {
					return retryMonitor(err)
				}
			}

		case err = <-htlcErrConfChan:
			if ctx.Err() != nil {
				return fsm.NoOp
			}

			f.Errorf("htlc tx conf chan error, re-registering: "+
				"%v", err)

			// A previous confirmation may no longer be valid if the
			// subscription failed, so reset and wait for a fresh one.
			htlcConfirmed = false
			htlcSpendsDeposits = false

			// Re-register for htlc confirmation.
			htlcConfChan, htlcErrConfChan, err = registerHtlcConf()
			if err != nil {
				if ctx.Err() != nil {
					return fsm.NoOp
				}

				err = fmt.Errorf("unable to re-register for "+
					"htlc tx confirmation: %w", err)

				return retryMonitor(err)
			}

		case <-reorgChan:
			// A reorg happened. We invalidate a previous htlc
			// confirmation and re-register for the next
			// confirmation. The htlc tx found from the deposit
			// spend may have been reorged out too, so its txid
			// is dropped.
			htlcConfirmed = false
			htlcTxid = nil
			htlcSpendsDeposits = false

			htlcConfChan, htlcErrConfChan, err = registerHtlcConf()
			if err != nil {
				if ctx.Err() != nil {
					return fsm.NoOp
				}

				err = fmt.Errorf("unable to monitor htlc tx "+
					"confirmation: %v", err)

				return retryMonitor(err)
			}

		case spend := <-depositSpendChan:
			depositSpendChan = nil
			if spend == nil ||
				!f.isHtlcTx(spend.SpendingTx, htlc.PkScript) {

				switch {
				case spend == nil || spend.SpendingTx == nil:
					f.Warnf("ignoring deposit spend " +
						"without a tx")

				default:
					f.Warnf("deposit spent by tx %v at "+
						"height %d that isn't the "+
						"htlc tx",
						spend.SpendingTx.TxHash(),
						spend.SpendingHeight)
				}

				continue
			}

			// The htlc tx spent the deposits, so register its
			// confirmation by txid.
			txid := spend.SpendingTx.TxHash()
			htlcTxid = &txid
			f.Infof("htlc tx %v spent the deposits at height %d, "+
				"waiting for its confirmation", txid,
				spend.SpendingHeight)

			htlcConfChan, htlcErrConfChan, err = registerHtlcConf()
			if err != nil {
				if ctx.Err() != nil {
					return fsm.NoOp
				}

				err = fmt.Errorf("unable to monitor htlc tx "+
					"confirmation: %w", err)

				return retryMonitor(err)
			}

		case err = <-depositSpendErrChan:
			if ctx.Err() != nil {
				return fsm.NoOp
			}

			return retryMonitor(fmt.Errorf("deposit spend "+
				"subscription error: %w", err))

		case <-depositSpendReorgChan:
			// The tx that spent the deposit was reorged out. Drop
			// the htlc tx found from it and watch the spend again,
			// the deposits can be spent by another signed fee
			// variant of the htlc tx with a different txid.
			f.Infof("deposit spend reorged out, watching the " +
				"deposit spend again")

			htlcConfirmed = false
			htlcSpendsDeposits = false
			htlcTxid = nil

			err = registerDepositSpend()
			if err != nil {
				if ctx.Err() != nil {
					return fsm.NoOp
				}

				err = fmt.Errorf("unable to watch deposit "+
					"spend: %w", err)

				return retryMonitor(err)
			}

		case <-deadlineChan:
			deadlineChan = nil

			// If the server didn't pay the invoice on time, we cancel
			// it and keep monitoring the htlc tx. Confirmed HTLC
			// deposits remain locked for timeout sweeping.
			event, canceled, pending := cancelInvoice(
				"timeout waiting for invoice to be paid",
			)
			if pending {
				continue
			}
			if !canceled {
				return event
			}
			if htlcConfirmed {
				err = transitionDepositsToHtlcTimeout(
					"payment deadline",
				)
				if err != nil {
					return retryMonitor(err)
				}

				continue
			}

			if !canReleaseDeposits("payment deadline") {
				continue
			}

			err = releaseDeposits()
			if err != nil {
				return retryMonitor(fmt.Errorf("unable to unlock deposits "+
					"after payment deadline: %w", err))
			}

		case riskUpdate, ok := <-riskUpdateChan:
			if !ok {
				riskUpdateChan = nil
				continue
			}

			// Rejection is final for the canceled invoice. A delayed
			// acceptance must not undo it while conflict proof is pending.
			if f.loopIn.ConfirmationRiskDecision ==
				ConfirmationRiskDecisionRejected &&
				riskUpdate.decision == ConfirmationRiskDecisionAccepted {

				continue
			}
			decisionTime := riskWatcher.decisionTime(
				ctx, riskUpdate.decision,
			)
			f.loopIn.ConfirmationRiskDecision = riskUpdate.decision
			f.loopIn.ConfirmationRiskDecisionTime = decisionTime

			switch riskUpdate.decision {
			case ConfirmationRiskDecisionAccepted:
				startPaymentDeadline(
					riskUpdate.reason,
					f.loopIn.ConfirmationRiskDecisionTime,
				)

			case ConfirmationRiskDecisionRejected:
				event, done := handleRiskRejected(
					riskUpdate.reason, decisionTime,
				)
				if done {
					return event
				}
			}

		case currentHeight := <-blockChan:
			startLegacyFallback(
				"legacy confirmation fallback", currentHeight,
			)

			riskRejected := f.loopIn.ConfirmationRiskDecision ==
				ConfirmationRiskDecisionRejected
			releaseChecked := invoiceCanceledForNonPayment &&
				!htlcConfirmed && (riskRejected || !depositsReleased ||
				f.loopIn.isHtlcTimedOut(currentHeight-1))
			releaseAllowed := releaseChecked &&
				canReleaseDeposits("canceled invoice")
			if releaseAllowed && riskRejected {
				return f.HandleError(errors.New(
					"server rejected confirmation risk wait",
				))
			}
			if releaseAllowed && !depositsReleased {
				if err := releaseDeposits(); err != nil {
					return retryMonitor(err)
				}
			}

			// If the htlc is confirmed but blockChan fires before
			// htlcConfChan, we would wrongfully assume that the
			// htlc tx was not confirmed which would lead to
			// returning OnSwapTimedOut in the code below. This in
			// turn would prevent us from sweeping the htlc timeout
			// path back to us.
			// Hence, we delay the timeout check here by one block
			// to ensure that htlcConfChan fires first.
			if !f.loopIn.isHtlcTimedOut(currentHeight - 1) {
				// If the htlc hasn't timed out yet, we continue
				// monitoring the htlc confirmation and the
				// invoice settlement.
				continue
			}

			f.Infof("htlc timed out at block height %v",
				currentHeight)
			event, canceled, pending := cancelInvoice(
				"htlc timed out",
			)
			if pending {
				continue
			}
			if !canceled {
				return event
			}

			if !htlcConfirmed {
				if !releaseChecked {
					releaseAllowed = canReleaseDeposits("htlc timeout")
				}
				if !releaseAllowed {
					continue
				}

				f.Infof("swap timed out, htlc not confirmed")

				// Release only with a positively unspent original or a
				// confirmed non-HTLC conflict. Missing history or a
				// delayed confirmation cannot establish an unfunded swap
				// just because its CLTV has passed.
				err = releaseDeposits()
				if err != nil {
					return retryMonitor(fmt.Errorf("unable to unlock "+
						"deposits after htlc timeout: %w", err))
				}

				return OnSwapTimedOut
			}

			// If the htlc has confirmed and the timeout path has
			// opened up we sweep the funds back to us.
			err = transitionDepositsToHtlcTimeout("htlc timeout")
			if err != nil {
				return retryMonitor(err)
			}

			return OnSweepHtlcTimeout

		case err = <-blockChanErr:
			if ctx.Err() != nil {
				return fsm.NoOp
			}

			f.Errorf("block subscription error: %v", err)

			return retryMonitor(err)

		case update, ok := <-invoiceUpdateChan:
			if !ok {
				if !invoiceCanceledForNonPayment {
					return retryMonitor(errors.New(
						"invoice update subscription closed",
					))
				}

				invoiceUpdateChan = nil
				continue
			}

			if event, done := f.handleInvoiceUpdate(update); done {
				return event
			}

			invoice.State = update.State
			if update.State == invoices.ContractCanceled {
				invoiceCanceledForNonPayment = true
			}

		case err, ok := <-invoiceErrChan:
			if !ok {
				if !invoiceCanceledForNonPayment {
					return retryMonitor(errors.New(
						"invoice error subscription closed",
					))
				}

				invoiceErrChan = nil
				continue
			}

			if ctx.Err() != nil {
				return fsm.NoOp
			}

			return retryMonitor(fmt.Errorf(
				"invoice subscription error: %w", err,
			))

		case <-ctx.Done():
			return fsm.NoOp
		}
	}
}

// isHtlcTx reports whether tx spends exactly the deposits the htlc tx was
// signed for and pays to the htlc pkScript. Anyone who knows the htlc script
// can create a tx that pays to it, but only the htlc tx we signed also spends
// the deposits.
func (f *FSM) isHtlcTx(tx *wire.MsgTx, htlcPkScript []byte) bool {
	outpoints := f.htlcTxInputs()
	if tx == nil || len(outpoints) == 0 ||
		len(tx.TxIn) != len(outpoints) {

		return false
	}

	deposits := make(map[wire.OutPoint]struct{}, len(outpoints))
	for _, outpoint := range outpoints {
		deposits[outpoint] = struct{}{}
	}

	for _, txIn := range tx.TxIn {
		if _, ok := deposits[txIn.PreviousOutPoint]; !ok {
			return false
		}

		delete(deposits, txIn.PreviousOutPoint)
	}

	return paysTo(tx, htlcPkScript)
}

// errHtlcClaimedWithPreimage is returned if the htlc output was spent through
// the htlc's success path while the client waited to sweep its timeout path.
var errHtlcClaimedWithPreimage = errors.New("htlc claimed with the swap " +
	"preimage")

// htlcTimeoutSweepRetryDelay is the delay between retries when looking up the
// htlc tx or creating or publishing the htlc timeout sweep transaction fails.
const htlcTimeoutSweepRetryDelay = time.Hour

// defaultHtlcClaimWatchRetryDelay is the default delay before the watch for a
// claim of the htlc output with the swap preimage is registered again after it
// failed.
const defaultHtlcClaimWatchRetryDelay = time.Minute

// defaultHtlcTxLookupTimeout is the default maximum time to wait for lnd to
// report a spend when looking up the htlc tx to sweep, or the tx that already
// spent the htlc output. The wait ends as soon as a confirmed spend is
// reported, which is right away when the spend is already confirmed. After the
// timeout, lnd's wallet is checked for a confirmed spend that lnd didn't
// report.
const defaultHtlcTxLookupTimeout = 30 * time.Minute

// SweepHtlcTimeoutAction is called if the server published the htlc tx without
// paying the invoice. We wait for the timeout path to open up and sweep the
// funds back to us.
func (f *FSM) SweepHtlcTimeoutAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	for {
		err := f.createAndPublishHtlcTimeoutSweepTx(ctx)
		if err == nil {
			return OnHtlcTimeoutSweepPublished
		}

		// Keep the current state on shutdown so recovery resumes the
		// sweep after restart.
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		// The server claimed the htlc, so there is nothing left to
		// sweep.
		if errors.Is(err, errHtlcClaimedWithPreimage) {
			return f.finishClaimedHtlc(ctx, err)
		}

		f.LastActionError = err
		f.Errorf("unable to create and publish htlc timeout sweep "+
			"tx: %v, retrying in %v", err, htlcTimeoutSweepRetryDelay)

		select {
		// The context is cancelled when the server is shutting
		// down. Keep the current state so recovery resumes
		// broadcasting attempts after restart.
		case <-ctx.Done():
			return fsm.NoOp

		case <-time.After(htlcTimeoutSweepRetryDelay):
		}
	}
}

// MonitorHtlcTimeoutSweepAction is called after the htlc timeout sweep tx has
// been published. We monitor the confirmation of the htlc timeout sweep tx and
// finalize the deposits once swept.
func (f *FSM) MonitorHtlcTimeoutSweepAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	f.Infof("monitoring htlc timeout sweep tx %v",
		f.loopIn.HtlcTimeoutSweepTxHash)

	timeoutSweepPkScript, err := txscript.PayToAddrScript(
		f.loopIn.HtlcTimeoutSweepAddress,
	)
	if err != nil {
		err = fmt.Errorf("unable to convert timeout sweep address to "+
			"pkscript: %w", err)

		return f.HandleError(err)
	}

	htlcTimeoutTxidChan, errChan, err :=
		f.cfg.ChainNotifier.RegisterConfirmationsNtfn(
			ctx, f.loopIn.HtlcTimeoutSweepTxHash,
			timeoutSweepPkScript, defaultConfTarget,
			int32(f.loopIn.InitiationHeight),
		)

	if err != nil {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		err = fmt.Errorf("unable to register to the htlc timeout "+
			"sweep tx: %w", err)

		return f.HandleError(err)
	}

	// If lnd released the preimage before the payment failed, the server
	// may claim the htlc before the sweep confirms. The sweep then never
	// confirms, so watch for such a claim as well.
	claimCtx, cancelClaimWatch := context.WithCancel(ctx)
	defer cancelClaimWatch()
	claimChan := f.watchHtlcClaim(claimCtx)

	for {
		select {
		case err := <-errChan:
			if ctx.Err() != nil {
				return fsm.NoOp
			}

			return f.HandleError(err)

		case err := <-claimChan:
			return f.finishClaimedHtlc(ctx, err)

		case conf := <-htlcTimeoutTxidChan:
			err = f.cfg.DepositManager.TransitionDeposits(
				ctx, f.loopIn.Deposits,
				deposit.OnHtlcTimeoutSwept,
				deposit.HtlcTimeoutSwept,
			)
			if err != nil {
				err = fmt.Errorf("unable to transition the "+
					"deposits to the htlc timeout swept "+
					"state: %w", err)

				return f.HandleError(err)
			}

			f.Infof("htlc timeout sweep tx got %d confirmations "+
				"at block %d", defaultConfTarget,
				conf.BlockHeight-defaultConfTarget+1)

			return OnHtlcTimeoutSwept

		case <-ctx.Done():
			return fsm.NoOp
		}
	}
}

// PaymentReceivedAction is called if the invoice was settled. We finalize the
// deposits by transitioning them to the LoopedIn state.
func (f *FSM) PaymentReceivedAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	// Unlock the deposits and transition them to the LoopedIn state.
	err := f.cfg.DepositManager.TransitionDeposits(
		ctx, f.loopIn.Deposits, deposit.OnLoopedIn, deposit.LoopedIn,
	)
	if err != nil {
		err = fmt.Errorf("payment received, but unable to transition "+
			"deposits into the final state: %w", err)

		return f.HandleError(err)
	}

	return OnSucceeded
}

// UnlockDepositsAction is called if the loop-in failed and its deposits should
// be available in a future loop-in request.
func (f *FSM) UnlockDepositsAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	if err := f.cancelSwapInvoice(); err != nil {
		f.Warnf("unable to cancel invoice for swap %v: %v",
			f.loopIn.SwapHash, err)
	}

	err := f.unlockDeposits(ctx)
	if err != nil {
		return f.HandleError(err)
	}

	return fsm.OnError
}

// unlockDeposits releases the deposits still looping in for this swap.
func (f *FSM) unlockDeposits(ctx context.Context) error {
	err := f.cfg.DepositManager.ReleaseDepositsForSwap(
		ctx, f.loopIn.Deposits, f.loopIn.SwapHash,
	)
	if err != nil {
		return fmt.Errorf("unable to unlock deposits: %w", err)
	}

	return nil
}

// createAndPublishHtlcTimeoutSweepTx creates and publishes the htlc timeout
// sweep transaction.
func (f *FSM) createAndPublishHtlcTimeoutSweepTx(ctx context.Context) error {
	// Look up the htlc tx first. This can take a while, so the fee rate
	// and the block height are only fetched once it is known.
	htlcTx, err := f.fetchHtlcTx(ctx)
	if err != nil {
		return err
	}

	// Get a fee rate.
	feeRate, err := f.cfg.WalletKit.EstimateFeeRate(ctx, defaultConfTarget)
	if err != nil {
		return err
	}

	getInfo, err := f.cfg.LndClient.GetInfo(ctx)
	if err != nil {
		return err
	}

	// Create htlc timeout transaction.
	timeoutTx, err := f.loopIn.createHtlcSweepTx(
		ctx, f.cfg.Signer, htlcTx, f.loopIn.HtlcTimeoutSweepAddress,
		feeRate, f.cfg.ChainParams, getInfo.BlockHeight,
	)
	if err != nil {
		return fmt.Errorf("unable to create htlc timeout sweep tx: %w",
			err)
	}

	// Broadcast htlc timeout transaction.
	txLabel := fmt.Sprintf(
		"htlc-timeout-sweep-%v", f.loopIn.SwapHash,
	)

	err = f.cfg.WalletKit.PublishTransaction(ctx, timeoutTx, txLabel)
	if err != nil {
		e := err.Error()
		if !strings.Contains(e, "output already spent") ||
			strings.Contains(e, chain.ErrInsufficientFee.Error()) {

			f.Errorf("%v: %v", txLabel, err)
			f.LastActionError = err
			return err
		}

		// lnd also reports missing inputs and mempool conflicts this
		// way. With the invoice canceled, usually only our sweeps can
		// spend the htlc output, so monitor the confirmed spender.
		htlcOutpoint := timeoutTx.TxIn[0].PreviousOutPoint
		spendingTx, spendErr := f.htlcSpendingTx(ctx, htlcOutpoint)
		if spendErr != nil {
			return fmt.Errorf("%v: %w, and no confirmed spend of the "+
				"htlc output was found: %w", txLabel, err, spendErr)
		}

		// If lnd released the preimage before the payment failed, the
		// server may have claimed the htlc through its success path.
		// No sweep of ours can follow, so report that as final.
		hash := spendingTx.TxHash()
		if f.isHtlcSuccessSpend(spendingTx, htlcOutpoint) {
			return fmt.Errorf("%v: %w in tx %v", txLabel,
				errHtlcClaimedWithPreimage, hash)
		}

		// The monitor only sees txs paying the sweep address.
		paysSweepAddr, _ := input.FindScriptOutputIndex(
			spendingTx, timeoutTx.TxOut[0].PkScript,
		)
		if !paysSweepAddr {
			return fmt.Errorf("%v: htlc output spent by tx %v, which "+
				"doesn't pay the sweep address", txLabel, hash)
		}

		f.Infof("htlc output already spent by sweep tx %v", hash)
		f.loopIn.HtlcTimeoutSweepTxHash = &hash

		return nil
	}

	f.Debugf("published htlc timeout sweep with txid: %v",
		timeoutTx.TxHash())

	hash := timeoutTx.TxHash()
	f.loopIn.HtlcTimeoutSweepTxHash = &hash

	return nil
}

// isHtlcSuccessSpend reports whether tx spends the htlc output through the
// htlc's success path, which reveals the swap preimage in the witness.
func (f *FSM) isHtlcSuccessSpend(tx *wire.MsgTx,
	htlcOutpoint wire.OutPoint) bool {

	for _, txIn := range tx.TxIn {
		if txIn.PreviousOutPoint != htlcOutpoint {
			continue
		}

		for _, item := range txIn.Witness {
			if len(item) == lntypes.PreimageSize &&
				sha256.Sum256(item) == f.loopIn.SwapHash {

				return true
			}
		}
	}

	return false
}

// watchHtlcClaim watches the htlc output until ctx ends, and sends an error on
// the returned channel if the htlc output is spent through the htlc's success
// path. Other spends are left to the caller. If the htlc output can't be
// watched, a warning is logged and the watch is registered again after a
// delay: without it, a claim would leave the caller waiting for a sweep that
// can no longer confirm.
func (f *FSM) watchHtlcClaim(ctx context.Context) <-chan error {
	claimChan := make(chan error, 1)

	retryDelay := f.cfg.HtlcClaimWatchRetryDelay
	if retryDelay == 0 {
		retryDelay = defaultHtlcClaimWatchRetryDelay
	}

	go func() {
		for {
			err := f.waitForHtlcClaim(ctx, claimChan)
			if err == nil || ctx.Err() != nil {
				return
			}

			f.Warnf("unable to watch the htlc output for a claim "+
				"with the swap preimage, retrying in %v: %v",
				retryDelay, err)

			select {
			case <-ctx.Done():
				return

			case <-time.After(retryDelay):
			}
		}
	}()

	return claimChan
}

// waitForHtlcClaim waits for the spend of the htlc output, and sends an error
// on claimChan if the spend reveals the swap preimage.
func (f *FSM) waitForHtlcClaim(ctx context.Context,
	claimChan chan<- error) error {

	htlcTx, err := f.fetchHtlcTx(ctx)
	if err != nil {
		return err
	}

	htlc, err := f.loopIn.getHtlc(f.cfg.ChainParams)
	if err != nil {
		return err
	}

	htlcOutpoint, _, err := f.loopIn.htlcOutput(htlcTx, htlc.PkScript)
	if err != nil {
		return err
	}

	spendChan, errChan, err := f.cfg.ChainNotifier.RegisterSpendNtfn(
		ctx, &htlcOutpoint, htlc.PkScript,
		int32(f.loopIn.InitiationHeight),
	)
	if err != nil {
		return err
	}

	select {
	case spend := <-spendChan:
		if spend == nil || spend.SpendingTx == nil ||
			!f.isHtlcSuccessSpend(spend.SpendingTx, htlcOutpoint) {

			return nil
		}

		claimChan <- fmt.Errorf("%w in tx %v",
			errHtlcClaimedWithPreimage, spend.SpendingTx.TxHash())

		return nil

	case err := <-errChan:
		return err

	case <-ctx.Done():
		return nil
	}
}

// finishClaimedHtlc ends a swap whose htlc the server claimed with the swap
// preimage although the swap invoice was canceled. The deposits are spent to
// the server as for a paid swap, so they move to the final looped-in state,
// and the swap fails.
func (f *FSM) finishClaimedHtlc(ctx context.Context,
	claimErr error) fsm.EventType {

	f.Errorf("the server claimed the htlc with the swap preimage "+
		"although the swap invoice was canceled: %v", claimErr)

	err := f.cfg.DepositManager.TransitionDeposits(
		ctx, f.loopIn.Deposits, deposit.OnLoopedIn, deposit.LoopedIn,
	)
	if err != nil {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		return f.HandleError(fmt.Errorf("%w, and unable to transition "+
			"the deposits to the looped in state: %w", claimErr,
			err))
	}

	f.LastActionError = claimErr

	return fsm.OnError
}

// htlcSpendingTx waits for the spend of the given htlc output and returns the
// spending tx.
func (f *FSM) htlcSpendingTx(ctx context.Context,
	htlcOutpoint wire.OutPoint) (*wire.MsgTx, error) {

	htlc, err := f.loopIn.getHtlc(f.cfg.ChainParams)
	if err != nil {
		return nil, err
	}

	return f.waitForSpend(
		ctx, htlcOutpoint, htlc.PkScript, "htlc output", "sweep tx",
	)
}

// fetchHtlcTx waits for the spend of the swap's first deposit and returns the
// spending htlc tx. The server may publish any of the htlc tx variants the
// client co-signed, and only the standard fee rate is persisted, so the htlc
// tx that is swept is taken from the chain instead of being rebuilt.
func (f *FSM) fetchHtlcTx(ctx context.Context) (*wire.MsgTx, error) {
	if len(f.loopIn.Deposits) == 0 {
		return nil, errors.New("loop-in has no deposits")
	}

	first := f.loopIn.Deposits[0]
	if first == nil || first.AddressParams == nil {
		return nil, errors.New("deposit has no static address parameters")
	}
	return f.waitForSpend(
		ctx, first.OutPoint, first.AddressParams.PkScript, "deposit",
		"htlc tx",
	)
}

// waitForSpend returns the confirmed tx that spends the outpoint. If lnd
// doesn't report the spend within the htlc tx lookup timeout, lnd's wallet is
// checked before giving up. The labels are for logs and errors.
func (f *FSM) waitForSpend(ctx context.Context, outpoint wire.OutPoint,
	pkScript []byte, description, spender string) (*wire.MsgTx, error) {

	lookupTimeout := f.cfg.HtlcTxLookupTimeout
	if lookupTimeout == 0 {
		lookupTimeout = defaultHtlcTxLookupTimeout
	}

	spendCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()

	spendChan, errChan, err := f.cfg.ChainNotifier.RegisterSpendNtfn(
		spendCtx, &outpoint, pkScript, int32(f.loopIn.InitiationHeight),
	)
	if err != nil {
		return nil, fmt.Errorf("unable to register for the spend of "+
			"%s %v: %w", description, outpoint, err)
	}

	f.Infof("waiting for the %s that spends %s %v, height hint %v",
		spender, description, outpoint, f.loopIn.InitiationHeight)

	select {
	case spend := <-spendChan:
		if spend == nil || spend.SpendingTx == nil {
			return nil, fmt.Errorf("spend of %s %v has no spending "+
				"tx", description, outpoint)
		}

		f.Infof("%s %v spent by %s %v", description, outpoint, spender,
			spend.SpendingTx.TxHash())

		return spend.SpendingTx, nil

	case err := <-errChan:
		return nil, fmt.Errorf("unable to watch the spend of %s %v: %w",
			description, outpoint, err)

	case <-spendCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// If lnd's historical spend scan fails, lnd neither reports
		// the error nor starts a new scan when we register again, so a
		// past spend is only found after lnd restarts. See
		// lightningnetwork/lnd#11234. Check lnd's wallet instead.
		tx := f.walletSpendingTx(ctx, outpoint, description)
		if tx != nil {
			f.Infof("%s %v spent by %s %v, found in the wallet",
				description, outpoint, spender, tx.TxHash())

			return tx, nil
		}

		return nil, fmt.Errorf("%s %v was not spent within %v",
			description, outpoint, lookupTimeout)
	}
}

// walletSpendingTx returns a confirmed tx from lnd's wallet that spends the
// outpoint, or nil if the wallet lists none or the lookup fails.
func (f *FSM) walletSpendingTx(ctx context.Context, outpoint wire.OutPoint,
	description string) *wire.MsgTx {

	if f.cfg.TxOutChecker == nil {
		return nil
	}

	tx, err := f.cfg.TxOutChecker.ConfirmedSpendingTx(
		ctx, outpoint,
		htlcTxSearchStartHeight(f.loopIn.InitiationHeight),
	)
	if err != nil {
		f.Warnf("unable to look up the spend of %s %v in the "+
			"wallet: %v", description, outpoint, err)

		return nil
	}

	return tx
}

// toNonces converts a byte slice to a 66 byte slice.
func toNonces(nonces [][]byte) ([][musig2.PubNonceSize]byte, error) {
	res := make([][musig2.PubNonceSize]byte, 0, len(nonces))
	for _, n := range nonces {
		nonce, err := byteSliceTo66ByteSlice(n)
		if err != nil {
			return nil, err
		}

		res = append(res, nonce)
	}

	return res, nil
}

// byteSliceTo66ByteSlice converts a byte slice to a 66 byte slice.
func byteSliceTo66ByteSlice(b []byte) ([musig2.PubNonceSize]byte, error) {
	if len(b) != musig2.PubNonceSize {
		return [musig2.PubNonceSize]byte{},
			fmt.Errorf("invalid byte slice length")
	}

	var res [musig2.PubNonceSize]byte
	copy(res[:], b)

	return res, nil
}
