package instantout

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/instantout/reservation"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
)

const (
	// Define route independent max routing fees. We have currently no way
	// to get a reliable estimate of the routing fees. Best we can do is
	// the minimum routing fees, which is not very indicative.
	maxRoutingFeeBase = btcutil.Amount(10)

	maxRoutingFeeRate = int64(20000)

	// urgentConfTarget is the target number of blocks for the htlc to be
	// confirmed quickly.
	urgentConfTarget = int32(3)

	// normalConfTarget is the target number of blocks for the sweepless
	// sweep to be confirmed.
	normalConfTarget = int32(6)

	// defaultMaxParts is the default maximum number of parts for the swap.
	defaultMaxParts = uint32(5)

	// defaultSendpaymentTimeout is the default timeout for the swap invoice.
	defaultSendpaymentTimeout = time.Minute * 5

	// defaultPollPaymentTime is the default time to poll the server for the
	// payment status.
	defaultPollPaymentTime = time.Second * 15

	// htlcExpiryDelta is the delta in blocks we require between the htlc
	// expiry and reservation expiry.
	htlcExpiryDelta = int32(40)

	// htlcRecoverySafetyDelta leaves one urgent confirmation target for
	// the HTLC and another for its preimage sweep after recovery.
	htlcRecoverySafetyDelta = 2 * urgentConfTarget

	// htlcMinRecoveryBlocks is the number of blocks the htlc and its
	// preimage sweep need at least: the htlc confirms in the next block
	// and the sweep, which has a one block relative timelock, in the one
	// after. With fewer blocks left before the htlc expiry, the server
	// could take the htlc through the timeout path first.
	htlcMinRecoveryBlocks = int32(2)
)

// InitInstantOutCtx contains the context for the InitInstantOutAction.
type InitInstantOutCtx struct {
	cltvExpiry      int32
	reservations    []reservation.ID
	initationHeight int32
	outgoingChanSet loopdb.ChannelSet
	protocolVersion ProtocolVersion
	sweepAddress    btcaddr.Address
	maxSwapFee      btcutil.Amount
}

// RecoverInstantOutCtx marks an action as being resumed after restart.
type RecoverInstantOutCtx struct{}

// InitInstantOutAction is the first action that is executed when the instant
// out FSM is started. It will send the instant out request to the server.
func (f *FSM) InitInstantOutAction(ctx context.Context,
	eventCtx fsm.EventContext) fsm.EventType {

	initCtx, ok := eventCtx.(*InitInstantOutCtx)
	if !ok {
		return f.HandleError(fsm.ErrInvalidContextType)
	}

	if len(initCtx.reservations) == 0 {
		return f.HandleError(fmt.Errorf("no reservations provided"))
	}

	var (
		reservationAmt btcutil.Amount
		reservationIds = make([][]byte, 0, len(initCtx.reservations))
		reservations   = make(
			[]*reservation.Reservation, 0, len(initCtx.reservations),
		)
	)

	// The requested amount needs to be full reservation amounts.
	for _, reservationId := range initCtx.reservations {
		resId := reservationId
		res, err := f.cfg.ReservationManager.GetReservation(ctx, resId)
		if err != nil {
			return f.HandleError(err)
		}

		// Check if the reservation is locked.
		if res.State == reservation.Locked {
			return f.HandleError(fmt.Errorf("reservation %v is "+
				"locked", reservationId))
		}

		reservationAmt += res.Value
		reservationIds = append(reservationIds, resId[:])
		reservations = append(reservations, res)

		// Check that the reservation expiry is larger than the cltv
		// expiry of the swap, with an additional delta to allow for
		// preimage reveal.
		if int32(res.Expiry) < initCtx.cltvExpiry+htlcExpiryDelta {
			return f.HandleError(fmt.Errorf("reservation %x has "+
				"expiry %v which is less than the swap expiry %v",
				resId, res.Expiry, initCtx.cltvExpiry+htlcExpiryDelta))
		}
	}

	// Create the preimage for the swap.
	var preimage lntypes.Preimage
	if _, err := rand.Read(preimage[:]); err != nil {
		return f.HandleError(err)
	}

	// Create the keys for the swap.
	keyRes, err := f.cfg.Wallet.DeriveNextKey(ctx, KeyFamily)
	if err != nil {
		return f.HandleError(err)
	}

	swapHash := preimage.Hash()

	// Create a high fee rate so that the htlc will be confirmed quickly.
	feeRate, err := f.cfg.Wallet.EstimateFeeRate(ctx, urgentConfTarget)
	if err != nil {
		f.Infof("error estimating fee rate: %v", err)
		return f.HandleError(err)
	}

	// The request may succeed server-side even if the response doesn't
	// reach the client. Arm best-effort cleanup before sending it so the
	// server can release any reservations it locked for this swap.
	cancelServerSwapOnError := true
	defer func() {
		if cancelServerSwapOnError {
			f.cancelServerSwap(ctx, swapHash)
		}
	}()

	// Send the instantout request to the server.
	instantOutResponse, err := f.cfg.InstantOutClient.RequestInstantLoopOut(
		ctx,
		&swapserverrpc.InstantLoopOutRequest{
			ReceiverKey:     keyRes.PubKey.SerializeCompressed(),
			SwapHash:        swapHash[:],
			Expiry:          initCtx.cltvExpiry,
			HtlcFeeRate:     uint64(feeRate),
			ReservationIds:  reservationIds,
			ProtocolVersion: CurrentRpcProtocolVersion(),
		},
	)
	if err != nil {
		return f.HandleError(err)
	}

	// Decode the invoice to check if the hash is valid.
	payReq, err := f.cfg.LndClient.DecodePaymentRequest(
		ctx, instantOutResponse.SwapInvoice,
	)
	if err != nil {
		return f.HandleError(err)
	}

	if swapHash != payReq.Hash {
		return f.HandleError(fmt.Errorf("invalid swap invoice hash: "+
			"expected %x got %x", preimage.Hash(), payReq.Hash))
	}
	if err := validateInstantOutInvoiceAmount(
		payReq.Value, reservationAmt, initCtx.maxSwapFee,
	); err != nil {
		return f.HandleError(err)
	}
	serverPubkey, err := btcec.ParsePubKey(instantOutResponse.SenderKey)
	if err != nil {
		return f.HandleError(err)
	}

	// Create the address that we'll send the funds to.
	sweepAddress := initCtx.sweepAddress
	if sweepAddress == nil {
		sweepAddress, err = f.cfg.Wallet.NextAddr(
			ctx, lnwallet.DefaultAccountName,
			walletrpc.AddressType_TAPROOT_PUBKEY, false,
		)
		if err != nil {
			return f.HandleError(err)
		}
	}

	// Now we can create the instant out.
	instantOut := &InstantOut{
		SwapHash:         swapHash,
		swapPreimage:     preimage,
		protocolVersion:  ProtocolVersionFullReservation,
		initiationHeight: initCtx.initationHeight,
		outgoingChanSet:  initCtx.outgoingChanSet,
		CltvExpiry:       initCtx.cltvExpiry,
		clientPubkey:     keyRes.PubKey,
		serverPubkey:     serverPubkey,
		Value:            reservationAmt,
		MaxSwapFee:       initCtx.maxSwapFee,
		htlcFeeRate:      feeRate,
		swapInvoice:      instantOutResponse.SwapInvoice,
		Reservations:     reservations,
		keyLocator:       keyRes.KeyLocator,
		sweepAddress:     sweepAddress,
	}

	err = f.cfg.Store.CreateInstantLoopOut(ctx, instantOut)
	if err != nil {
		return f.HandleError(err)
	}

	f.InstantOut = instantOut
	cancelServerSwapOnError = false

	return OnInit
}

// validateInstantOutInvoiceAmount verifies that the server invoice doesn't
// charge more than the client-approved swap fee. Sub-satoshi fees are rounded
// up so the cap cannot be bypassed with millisatoshi precision.
func validateInstantOutInvoiceAmount(invoiceAmount lnwire.MilliSatoshi,
	swapAmount, maxSwapFee btcutil.Amount) error {

	if maxSwapFee < 0 {
		return fmt.Errorf("maximum swap fee must not be negative")
	}

	swapAmountMsat := lnwire.NewMSatFromSatoshis(swapAmount)
	if invoiceAmount <= swapAmountMsat {
		return nil
	}

	swapFeeMsat := invoiceAmount - swapAmountMsat
	if swapFeeMsat > math.MaxInt64 {
		return fmt.Errorf("instant out swap fee exceeds supported range")
	}

	swapFeeSat := btcutil.Amount((int64(swapFeeMsat)-1)/1000 + 1)
	if swapFeeSat > maxSwapFee {
		return fmt.Errorf("instant out swap fee %d exceeds maximum %d",
			swapFeeSat, maxSwapFee)
	}

	return nil
}

// PollPaymentAcceptedAction locks the reservations, sends the payment to the
// server and polls the server for the payment status.
func (f *FSM) PollPaymentAcceptedAction(ctx context.Context,
	_ fsm.EventContext) fsm.EventType {

	// Now that we're doing the swap, we first lock the reservations
	// so that they can't be used for other swaps.
	for _, reservation := range f.InstantOut.Reservations {
		err := f.cfg.ReservationManager.LockReservation(
			ctx, reservation.ID,
		)
		if err != nil {
			return f.handleErrorAndUnlockReservations(ctx, err)
		}
	}

	// Now we send the payment to the server.
	payChan, paymentErrChan, err := f.cfg.RouterClient.SendPayment(
		ctx,
		lndclient.SendPaymentRequest{
			Invoice:  f.InstantOut.swapInvoice,
			Timeout:  defaultSendpaymentTimeout,
			MaxParts: defaultMaxParts,
			MaxFee:   getMaxRoutingFee(f.InstantOut.Value),
		},
	)
	if err != nil {
		f.Errorf("error sending payment: %v", err)
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	// We'll continuously poll the server for the payment status.
	pollPaymentTries := 0

	// We want to poll quickly the first time.
	timer := time.NewTimer(time.Second)
	for {
		select {
		case payRes := <-payChan:
			f.Debugf("payment result: %v", payRes)
			if payRes.State == lnrpc.Payment_FAILED {
				return f.handleErrorAndUnlockReservations(
					ctx, fmt.Errorf("payment failed: %v",
						payRes.FailureReason),
				)
			}
		case err := <-paymentErrChan:
			f.Errorf("error sending payment: %v", err)
			return f.handleErrorAndUnlockReservations(ctx, err)

		case <-ctx.Done():
			return f.handleErrorAndUnlockReservations(ctx, nil)

		case <-timer.C:
			res, err := f.cfg.InstantOutClient.PollPaymentAccepted(
				ctx,
				&swapserverrpc.PollPaymentAcceptedRequest{
					SwapHash: f.InstantOut.SwapHash[:],
				},
			)
			if err != nil {
				pollPaymentTries++
				if pollPaymentTries > 20 {
					return f.handleErrorAndUnlockReservations(ctx, err)
				}
			}
			if res != nil && res.Accepted {
				return OnPaymentAccepted
			}
			timer.Reset(defaultPollPaymentTime)
		}
	}
}

// BuildHTLCAction creates the htlc transaction, exchanges nonces with
// the server and sends the htlc signatures to the server.
func (f *FSM) BuildHTLCAction(ctx context.Context,
	eventCtx fsm.EventContext) fsm.EventType {

	htlcSessions, htlcClientNonces, err := f.InstantOut.createMusig2Session(
		ctx, f.cfg.Signer,
	)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	f.htlcMusig2Sessions = htlcSessions
	defer func() {
		err := cleanupMuSig2Sessions(
			ctx, f.cfg.Signer, f.htlcMusig2Sessions,
		)
		if err != nil {
			f.Errorf("unable to clean up HTLC MuSig2 sessions: %v", err)
		}
		f.htlcMusig2Sessions = nil
	}()

	// Send the server the client nonces.
	htlcInitRes, err := f.cfg.InstantOutClient.InitHtlcSig(
		ctx,
		&swapserverrpc.InitHtlcSigRequest{
			SwapHash:         f.InstantOut.SwapHash[:],
			HtlcClientNonces: htlcClientNonces,
		},
	)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	if len(htlcInitRes.HtlcServerNonces) != len(f.InstantOut.Reservations) {
		return f.handleErrorAndUnlockReservations(
			ctx, errors.New("invalid number of server nonces"),
		)
	}

	htlcServerNonces, err := toNonces(htlcInitRes.HtlcServerNonces)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	minRelayFee, err := f.cfg.Wallet.MinRelayFee(ctx)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	// Now that our nonces are set, we can create and sign the htlc
	// transaction.
	htlcTx, err := f.InstantOut.createHtlcTransaction(
		f.cfg.Network, minRelayFee,
	)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	// Next we'll get our sweep tx signatures.
	htlcSigs, err := f.InstantOut.signMusig2Tx(
		ctx, f.cfg.Signer, htlcTx, f.htlcMusig2Sessions,
		htlcServerNonces,
	)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	// Send the server the htlc signatures.
	htlcRes, err := f.cfg.InstantOutClient.PushHtlcSig(
		ctx,
		&swapserverrpc.PushHtlcSigRequest{
			SwapHash:   f.InstantOut.SwapHash[:],
			ClientSigs: htlcSigs,
		},
	)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	// We can now finalize the htlc transaction.
	htlcTx, err = f.InstantOut.finalizeMusig2Transaction(
		ctx, f.cfg.Signer, f.htlcMusig2Sessions, htlcTx,
		htlcRes.ServerSigs,
	)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	f.InstantOut.finalizedHtlcTx = htlcTx

	return OnHtlcSigReceived
}

// PushPreimageAction pushes the preimage to the server. It also creates the
// sweepless sweep transaction and sends the signatures to the server. Finally,
// it publishes the sweepless sweep transaction. If any of the steps after
// pushing the preimage fail, the htlc timeout transaction will be published.
func (f *FSM) PushPreimageAction(ctx context.Context,
	eventCtx fsm.EventContext) fsm.EventType {

	// A recovered swap may have been offline long enough that the server's
	// reservation timeout is now close. Fall back to the already finalized
	// HTLC instead of revealing the preimage without enough time to publish
	// that safety transaction.
	if _, ok := eventCtx.(*RecoverInstantOutCtx); ok {
		info, err := f.cfg.LndClient.GetInfo(ctx)
		if err != nil {
			f.LastActionError = fmt.Errorf(
				"unable to get recovery chain height: %w", err,
			)

			return OnErrorPublishHtlc
		}

		currentHeight := int64(info.BlockHeight)
		minHtlcExpiry := currentHeight +
			int64(htlcRecoverySafetyDelta)
		if int64(f.InstantOut.CltvExpiry) < minHtlcExpiry {
			f.LastActionError = fmt.Errorf("instant out HTLC expires at "+
				"height %d, before recovery safety height %d",
				f.InstantOut.CltvExpiry, minHtlcExpiry)

			return OnErrorPublishHtlc
		}

		minReservationExpiry := currentHeight +
			int64(htlcExpiryDelta)
		for _, res := range f.InstantOut.Reservations {
			if int64(res.Expiry) >= minReservationExpiry {
				continue
			}

			f.LastActionError = fmt.Errorf("reservation %x expires at "+
				"height %d, before recovery safety height %d",
				res.ID, res.Expiry, minReservationExpiry)

			return OnErrorPublishHtlc
		}
	}

	// First we'll create the musig2 context.
	coopSessions, coopClientNonces, err := f.InstantOut.createMusig2Session(
		ctx, f.cfg.Signer,
	)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	f.sweeplessSweepSessions = coopSessions
	defer func() {
		err := cleanupMuSig2Sessions(
			ctx, f.cfg.Signer, f.sweeplessSweepSessions,
		)
		if err != nil {
			f.Errorf("unable to clean up sweep MuSig2 sessions: %v", err)
		}
		f.sweeplessSweepSessions = nil
	}()

	// Get the feerate for the coop sweep.
	feeRate, err := f.cfg.Wallet.EstimateFeeRate(ctx, normalConfTarget)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	minRelayFee, err := f.cfg.Wallet.MinRelayFee(ctx)
	if err != nil {
		return f.handleErrorAndUnlockReservations(ctx, err)
	}

	pushPreImageRes, err := f.cfg.InstantOutClient.PushPreimage(
		ctx,
		&swapserverrpc.PushPreimageRequest{
			Preimage:        f.InstantOut.swapPreimage[:],
			ClientNonces:    coopClientNonces,
			ClientSweepAddr: f.InstantOut.sweepAddress.String(),
			MusigTxFeeRate:  uint64(feeRate),
		},
	)
	// Now that we have revealed the preimage, if any following step fail,
	// we'll need to publish the htlc tx.
	if err != nil {
		f.LastActionError = err
		return OnErrorPublishHtlc
	}

	// Now that we have the sweepless sweep signatures we can build and
	// publish the sweepless sweep transaction.
	sweepTx, err := f.InstantOut.createSweeplessSweepTx(
		feeRate, minRelayFee,
	)
	if err != nil {
		f.LastActionError = err
		return OnErrorPublishHtlc
	}

	coopServerNonces, err := toNonces(pushPreImageRes.ServerNonces)
	if err != nil {
		f.LastActionError = err
		return OnErrorPublishHtlc
	}

	// Next we'll get our sweep tx signatures.
	_, err = f.InstantOut.signMusig2Tx(
		ctx, f.cfg.Signer, sweepTx, f.sweeplessSweepSessions,
		coopServerNonces,
	)
	if err != nil {
		f.LastActionError = err
		return OnErrorPublishHtlc
	}

	// Now we'll finalize the sweepless sweep transaction.
	sweepTx, err = f.InstantOut.finalizeMusig2Transaction(
		ctx, f.cfg.Signer, f.sweeplessSweepSessions, sweepTx,
		pushPreImageRes.Musig2SweepSigs,
	)
	if err != nil {
		f.LastActionError = err
		return OnErrorPublishHtlc
	}

	txLabel := fmt.Sprintf("sweepless-sweep-%v",
		f.InstantOut.swapPreimage.Hash())

	// Publish the sweepless sweep transaction.
	err = f.cfg.Wallet.PublishTransaction(ctx, sweepTx, txLabel)
	if err != nil {
		f.LastActionError = err
		return OnErrorPublishHtlc
	}

	f.InstantOut.FinalizedSweeplessSweepTx = sweepTx
	txHash := f.InstantOut.FinalizedSweeplessSweepTx.TxHash()

	f.InstantOut.SweepTxHash = &txHash

	return OnSweeplessSweepPublished
}

// sweepWaitRetryDelay is how long the sweepless sweep wait waits before it
// registers its notifications again after a notifier error.
var sweepWaitRetryDelay = time.Minute

// WaitForSweeplessSweepConfirmedAction waits for the sweepless sweep
// transaction to be confirmed. It also watches the reservation outpoints, as
// the server can spend them with the htlc transaction instead. On every block
// it publishes the sweep again, or the htlc transaction while the sweep is
// too late to confirm before the htlc expires but the htlc can still be swept
// in time. After an error it waits sweepWaitRetryDelay and registers its
// notifications again.
func (f *FSM) WaitForSweeplessSweepConfirmedAction(ctx context.Context,
	eventCtx fsm.EventContext) fsm.EventType {

	// Cancel the notifications once this action returns.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// handleErr retries the wait after an error, so that this action
	// never returns fsm.OnError. It must not fall back to PublishHtlc,
	// which publishes the htlc tx even when the htlc is about to expire or
	// already expired, and the server could then take it through the
	// timeout path. On shutdown we stay in this state instead, so that the
	// wait resumes after a restart.
	handleErr := func(err error) fsm.EventType {
		if ctx.Err() != nil {
			return fsm.NoOp
		}

		f.LastActionError = err
		f.Errorf("sweepless sweep wait failed, retrying in %v: %v",
			sweepWaitRetryDelay, err)

		select {
		case <-time.After(sweepWaitRetryDelay):
			return OnRecover

		case <-ctx.Done():
			return fsm.NoOp
		}
	}

	pkscript, err := txscript.PayToAddrScript(f.InstantOut.sweepAddress)
	if err != nil {
		return handleErr(err)
	}

	confChan, confErrChan, err := f.cfg.ChainNotifier.
		RegisterConfirmationsNtfn(
			ctx, f.InstantOut.SweepTxHash, pkscript,
			1, f.InstantOut.initiationHeight,
		)
	if err != nil {
		return handleErr(err)
	}

	spendChan, spendErrChan, err := f.watchReservationSpends(ctx)
	if err != nil {
		return handleErr(err)
	}

	// lnd sends the current block right after the registration, so we
	// also publish when we enter this state.
	blockChan, blockErrChan, err := f.cfg.ChainNotifier.
		RegisterBlockEpochNtfn(ctx)
	if err != nil {
		return handleErr(err)
	}

	for {
		select {
		case height := <-blockChan:
			f.publishSweepOrHtlc(ctx, height)

		case err := <-blockErrChan:
			return handleErr(fmt.Errorf("block epoch: %w", err))

		case err := <-confErrChan:
			return handleErr(fmt.Errorf("sweepless sweep "+
				"confirmation: %w", err))

		case err := <-spendErrChan:
			return handleErr(fmt.Errorf("reservation spend: %w",
				err))

		case spend := <-spendChan:
			if spend == nil || spend.SpendingTx == nil {
				return handleErr(errors.New("invalid " +
					"reservation spend"))
			}

			return f.handleReservationSpend(spend, pkscript)

		case <-ctx.Done():
			return fsm.NoOp

		case conf := <-confChan:
			f.InstantOut.
				sweepConfirmationHeight = conf.BlockHeight

			return OnSweeplessSweepConfirmed
		}
	}
}

// publishSweepOrHtlc publishes the sweepless sweep again, in case it dropped
// out of the mempool. Once the height is too close to the htlc expiry, it
// publishes the htlc transaction instead. That leaves time to sweep the htlc
// with the preimage before the server can take it through the timeout path.
// Once fewer than htlcMinRecoveryBlocks are left, the htlc and its sweep
// can no longer both confirm before that, so it publishes the sweepless
// sweep again: it stays valid until the reservations expire. The
// reservation spend decides how the swap goes on, so publish errors are
// only logged.
func (f *FSM) publishSweepOrHtlc(ctx context.Context, height int32) {
	hash := f.InstantOut.swapPreimage.Hash()
	tx := f.InstantOut.FinalizedSweeplessSweepTx
	label := fmt.Sprintf("sweepless-sweep-%v", hash)

	err := f.checkHtlcRecoveryHeight(height)
	blocksLeft := int64(f.InstantOut.CltvExpiry) - int64(height)
	htlcTooLate := blocksLeft < int64(htlcMinRecoveryBlocks)
	if err != nil && !htlcTooLate {
		f.Errorf("sweepless sweep not confirmed in time, publishing "+
			"htlc tx: %v", err)

		tx = f.InstantOut.finalizedHtlcTx
		label = fmt.Sprintf("htlc-%v", hash)
	}

	if tx == nil {
		return
	}

	err = f.cfg.Wallet.PublishTransaction(ctx, tx, label)
	if err != nil {
		f.Errorf("unable to publish %v: %v", label, err)
	}
}

// checkHtlcRecoveryHeight returns an error if, at the given height, the htlc
// or a reservation expires too soon to still confirm the htlc and its
// preimage sweep. These are the checks PushPreimageAction runs on recovery,
// except that the htlc check also trips when exactly htlcRecoverySafetyDelta
// blocks are left: the server can spend the htlc through its timeout path
// in the block after the expiry height, so the htlc and its sweep must both
// confirm by the expiry height. The reservation check is defensive: init
// only accepts reservations that expire at least htlcExpiryDelta blocks
// after the htlc, so it only trips once the htlc has expired.
func (f *FSM) checkHtlcRecoveryHeight(height int32) error {
	minHtlcExpiry := int64(height) + int64(htlcRecoverySafetyDelta)
	if int64(f.InstantOut.CltvExpiry) <= minHtlcExpiry {
		return fmt.Errorf("htlc expires at height %d, before safety "+
			"height %d", f.InstantOut.CltvExpiry, minHtlcExpiry)
	}

	minReservationExpiry := int64(height) + int64(htlcExpiryDelta)
	for _, res := range f.InstantOut.Reservations {
		if int64(res.Expiry) >= minReservationExpiry {
			continue
		}

		return fmt.Errorf("reservation %x expires at height %d, "+
			"before safety height %d", res.ID, res.Expiry,
			minReservationExpiry)
	}

	return nil
}

// watchReservationSpends registers a spend notification for each reservation
// outpoint. It returns a channel that delivers the confirmed spends and one
// that delivers the notifier errors of all reservations.
func (f *FSM) watchReservationSpends(ctx context.Context) (
	chan *chainntnfs.SpendDetail, chan error, error) {

	numRes := len(f.InstantOut.Reservations)
	spendChan := make(chan *chainntnfs.SpendDetail, numRes)
	errChan := make(chan error, numRes)

	for _, res := range f.InstantOut.Reservations {
		pkScript, err := res.GetPkScript()
		if err != nil {
			return nil, nil, err
		}

		resSpendChan, resErrChan, err := f.cfg.ChainNotifier.
			RegisterSpendNtfn(
				ctx, res.Outpoint, pkScript,
				res.InitiationHeight,
			)
		if err != nil {
			return nil, nil, err
		}

		// Each goroutine sends at most once into the buffered
		// channels, so it never blocks.
		go func() {
			select {
			case spend := <-resSpendChan:
				spendChan <- spend

			case err := <-resErrChan:
				errChan <- err

			case <-ctx.Done():
			}
		}()
	}

	return spendChan, errChan, nil
}

// handleReservationSpend returns the event for a confirmed spend of a
// reservation outpoint. The spend and its spending tx must not be nil.
func (f *FSM) handleReservationSpend(spend *chainntnfs.SpendDetail,
	sweepPkScript []byte) fsm.EventType {

	spendTx := spend.SpendingTx
	spendTxHash := spendTx.TxHash()

	// Our sweepless sweep spends the reservation through the key path,
	// which needs our signature, and pays to our sweep address. Don't rely
	// on SweepTxHash alone, a restart in PushPreimage may have published a
	// second sweep with another hash. Don't rely on the address alone
	// either: after the reservation expiry, the server can spend it
	// through the expiry leaf and add an output to our address.
	keyPath := false
	if int(spend.SpenderInputIndex) < len(spendTx.TxIn) {
		witness := spendTx.TxIn[spend.SpenderInputIndex].Witness
		keyPath = len(witness) == 1
	}

	for _, txOut := range spendTx.TxOut {
		if !keyPath || !bytes.Equal(txOut.PkScript, sweepPkScript) {
			continue
		}

		f.InstantOut.SweepTxHash = &spendTxHash
		f.InstantOut.sweepConfirmationHeight = uint32(
			spend.SpendingHeight,
		)

		return OnSweeplessSweepConfirmed
	}

	// The server can publish the htlc transaction it holds our
	// signatures for. As we revealed the preimage, sweep the htlc.
	htlcTx := f.InstantOut.finalizedHtlcTx
	if htlcTx != nil && spendTxHash == htlcTx.TxHash() {
		f.Infof("htlc tx %v spent the reservations, sweeping htlc",
			spendTxHash)

		return OnHtlcPublished
	}

	// Neither our sweep nor the htlc can confirm anymore, so publishing
	// the htlc is of no use.
	f.LastActionError = fmt.Errorf("reservation outpoint %v spent by "+
		"unknown tx %v", spend.SpentOutPoint, spendTxHash)
	f.Errorf("%v", f.LastActionError)

	return OnUnknownSpend
}

// PublishHtlcAction publishes the htlc transaction and the htlc sweep
// transaction.
func (f *FSM) PublishHtlcAction(ctx context.Context,
	eventCtx fsm.EventContext) fsm.EventType {

	// Publish the htlc transaction.
	label := fmt.Sprintf("htlc-%v", f.InstantOut.swapPreimage.Hash())
	err := f.cfg.Wallet.PublishTransaction(
		ctx, f.InstantOut.finalizedHtlcTx, label,
	)
	if err != nil {
		return f.HandleError(err)
	}

	txHash := f.InstantOut.finalizedHtlcTx.TxHash()
	f.Debugf("published htlc tx: %v", txHash)

	// We'll now wait for the htlc to be confirmed.
	confChan, confErrChan, err := f.cfg.ChainNotifier.
		RegisterConfirmationsNtfn(
			ctx, &txHash,
			f.InstantOut.finalizedHtlcTx.TxOut[0].PkScript,
			1, f.InstantOut.initiationHeight,
		)
	if err != nil {
		return f.HandleError(err)
	}
	for {
		select {
		case spendErr := <-confErrChan:
			return f.HandleError(spendErr)

		case <-confChan:
			return OnHtlcPublished
		}
	}
}

// PublishHtlcSweepAction publishes the htlc sweep transaction.
func (f *FSM) PublishHtlcSweepAction(ctx context.Context,
	eventCtx fsm.EventContext) fsm.EventType {

	// Create a feerate that will confirm the htlc quickly.
	feeRate, err := f.cfg.Wallet.EstimateFeeRate(ctx, urgentConfTarget)
	if err != nil {
		return f.HandleError(err)
	}

	getInfo, err := f.cfg.LndClient.GetInfo(ctx)
	if err != nil {
		return f.HandleError(err)
	}

	// We can immediately publish the htlc sweep transaction.
	htlcSweepTx, err := f.InstantOut.generateHtlcSweepTx(
		ctx, f.cfg.Signer, feeRate, f.cfg.Network, getInfo.BlockHeight,
	)
	if err != nil {
		return f.HandleError(err)
	}

	label := fmt.Sprintf("htlc-sweep-%v", f.InstantOut.swapPreimage.Hash())

	err = f.cfg.Wallet.PublishTransaction(ctx, htlcSweepTx, label)
	if err != nil {
		log.Errorf("error publishing htlc sweep tx: %v", err)
		return f.HandleError(err)
	}

	sweepTxHash := htlcSweepTx.TxHash()

	f.InstantOut.SweepTxHash = &sweepTxHash

	return OnHtlcSweepPublished
}

// WaitForHtlcSweepConfirmedAction waits for the htlc sweep transaction to be
// confirmed.
func (f *FSM) WaitForHtlcSweepConfirmedAction(ctx context.Context,
	eventCtx fsm.EventContext) fsm.EventType {

	sweepPkScript, err := txscript.PayToAddrScript(
		f.InstantOut.sweepAddress,
	)
	if err != nil {
		return f.HandleError(err)
	}

	confChan, confErrChan, err := f.cfg.ChainNotifier.RegisterConfirmationsNtfn(
		ctx, f.InstantOut.SweepTxHash, sweepPkScript,
		1, f.InstantOut.initiationHeight,
	)
	if err != nil {
		return f.HandleError(err)
	}

	f.Debugf("waiting for htlc sweep tx %v to be confirmed",
		f.InstantOut.SweepTxHash)

	for {
		select {
		case spendErr := <-confErrChan:
			return f.HandleError(spendErr)

		case conf := <-confChan:
			f.InstantOut.
				sweepConfirmationHeight = conf.BlockHeight

			return OnHtlcSwept
		}
	}
}

// handleErrorAndUnlockReservations handles an error and unlocks the
// reservations.
func (f *FSM) handleErrorAndUnlockReservations(ctx context.Context,
	actionErr error) fsm.EventType {
	// We might get here from a canceled context, we create a new context
	// with a timeout to unlock the reservations.
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), time.Second*30,
	)
	defer cancel()

	// Unlock the reservations.
	var unlockErr error
	for _, reservation := range f.InstantOut.Reservations {
		err := f.cfg.ReservationManager.UnlockReservation(
			cleanupCtx, reservation.ID,
		)
		if err != nil {
			f.Errorf("error unlocking reservation: %v", err)
			unlockErr = errors.Join(unlockErr, err)
		}
	}

	// We're also sending the server a cancel message so that it can
	// release the reservations.
	f.cancelServerSwap(ctx, f.InstantOut.SwapHash)

	// Preserve the action failure when cleanup also fails. If cleanup was
	// the only failure, report it to the state machine.
	if actionErr != nil {
		return f.HandleError(actionErr)
	}

	return f.HandleError(unlockErr)
}

// cancelServerSwap makes a best-effort request for the server to release the
// resources held for a swap. It runs asynchronously so that cleanup cannot
// delay the FSM's failure path. The server timeout remains the fallback if the
// request cannot be delivered.
func (f *FSM) cancelServerSwap(ctx context.Context, swapHash lntypes.Hash) {
	go func() {
		cancelCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), time.Second*30,
		)
		defer cancel()
		_, cancelErr := f.cfg.InstantOutClient.CancelInstantSwap(
			cancelCtx, &swapserverrpc.CancelInstantSwapRequest{
				SwapHash: swapHash[:],
			},
		)
		if cancelErr != nil {
			// We'll log the error but not return it as we want to return the
			// original error.
			f.Debugf("error sending cancel message: %v", cancelErr)
		}
	}()
}

func getMaxRoutingFee(amt btcutil.Amount) btcutil.Amount {
	return swap.CalcFee(amt, maxRoutingFeeBase, maxRoutingFeeRate)
}
