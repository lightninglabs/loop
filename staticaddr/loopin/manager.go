package loopin

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/staticutil"
	"github.com/lightninglabs/loop/staticaddr/version"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/routing/route"
)

const (
	// SwapNotFinishedMsg is the message that is sent to the server if a
	// swap is not considered finished yet.
	SwapNotFinishedMsg = "swap not finished yet"

	// maxConcurrentSweepRequests is a generous protocol-sized worker limit
	// that accommodates the server's fee variants without allowing an
	// unbounded number of signing flows to consume client resources.
	maxConcurrentSweepRequests = 128
)

var (
	dustLimit = lnwallet.DustLimitForSize(input.P2TRSize)

	// ErrFastRequiresChange is returned when fast publication would have
	// no change output to accelerate.
	ErrFastRequiresChange = errors.New("--fast requires a change output")
)

// Config contains the services required for the loop-in manager.
type Config struct {
	// Server is the client that is used to communicate with the static
	// address server.
	Server swapserverrpc.StaticAddressServerClient

	// AddressManager gives the withdrawal manager access to static address
	// parameters.
	AddressManager AddressManager

	// DepositManager gives the withdrawal manager access to the deposits
	// enabling it to create and manage loop-ins.
	DepositManager DepositManager

	// LndClient is used to add invoices and select hop hints.
	LndClient lndclient.LightningClient

	// TxOutChecker checks the selected deposits against lnd's wallet
	// transactions. It is used before the client gives the server HTLC
	// signatures, after a risk rejection to find out whether the htlc tx
	// spent the deposits, and by the htlc timeout sweep when lnd doesn't
	// report a spend.
	TxOutChecker TxOutChecker

	// InvoicesClient is used to subscribe to invoice settlements and
	// cancel invoices.
	InvoicesClient lndclient.InvoicesClient

	// QuoteGetter is used to get loop-in quotes.
	QuoteGetter QuoteGetter

	// NodePubkey is used to get a loop-in quote.
	NodePubkey route.Vertex

	// WalletKit is the wallet client that is used to derive new keys from
	// lnd's wallet.
	WalletKit lndclient.WalletKitClient

	// ChainParams is the chain configuration(mainnet, testnet...) this
	// manager uses.
	ChainParams *chaincfg.Params

	// ChainNotifier is the chain notifier that is used to listen for new
	// blocks.
	ChainNotifier lndclient.ChainNotifierClient

	// Clock times the retry delay of confirmation watches. The default
	// clock is used if it is nil.
	Clock clock.Clock

	// Signer is the signer client that is used to sign transactions.
	Signer lndclient.SignerClient

	// Store is the database store that is used to store static address
	// loop-in related records.
	Store StaticAddressLoopInStore

	// NotificationManager is the manager that handles the notification
	// subscriptions.
	NotificationManager NotificationManager

	// ValidateLoopInContract validates the contract parameters against our
	// request.
	ValidateLoopInContract ValidateLoopInContract

	// SendUpdate publishes a loop-in status update after it is persisted.
	SendUpdate func(context.Context, *StaticAddressLoopIn) error

	// MaxStaticAddrHtlcFeePercentage is the percentage of the swap amount
	// that we allow the server to charge for the htlc transaction.
	// Although highly unlikely, this is a defense against the server
	// publishing the htlc without paying the swap invoice, forcing us to
	// sweep the timeout path.
	MaxStaticAddrHtlcFeePercentage float64

	// MaxStaticAddrHtlcBackupFeePercentage is the percentage of the swap
	// amount that we allow the server to charge for the htlc backup
	// transactions. This is a defense against the server publishing the
	// htlc backup without paying the swap invoice, forcing us to sweep the
	// timeout path. This value is elevated compared to
	// MaxStaticAddrHtlcFeePercentage since it serves the server as backup
	// transaction in case of fee spikes.
	MaxStaticAddrHtlcBackupFeePercentage float64

	// HtlcTxLookupTimeout is the maximum time to wait for lnd to report a
	// confirmed spend when looking up the htlc tx to sweep, or the tx that
	// already spent the htlc output. After it, lnd's wallet is checked. If
	// the wallet lists no spend either, the sweep attempt fails so that it
	// is retried and reported like any other failure. Zero means
	// defaultHtlcTxLookupTimeout.
	HtlcTxLookupTimeout time.Duration

	// HtlcClaimWatchRetryDelay is the delay before the watch for a claim of
	// the htlc output with the swap preimage, which runs while the htlc
	// timeout sweep waits for confirmation, is registered again after it
	// failed. Zero means defaultHtlcClaimWatchRetryDelay.
	HtlcClaimWatchRetryDelay time.Duration
}

// newSwapRequest is used to send a loop-in request to the manager main loop.
type newSwapRequest struct {
	loopInRequest *loop.StaticAddressLoopInRequest
	respChan      chan *newSwapResponse
}

// newSwapResponse is used to return the loop-in swap and error to the server.
type newSwapResponse struct {
	loopIn *StaticAddressLoopIn
	err    error
}

// Manager manages the address state machines.
type Manager struct {
	cfg *Config

	// newLoopInChan receives swap requests from the server and initiates
	// loop-in swaps.
	newLoopInChan chan *newSwapRequest

	// exitChan signals that the manager has exited.
	exitChan chan struct{}

	// currentHeight stores the currently best known block height.
	currentHeight atomic.Uint32

	// sweepRequestConcurrency is the number of sweepless request workers.
	sweepRequestConcurrency int
}

// NewManager creates a new deposit withdrawal manager.
func NewManager(cfg *Config, currentHeight uint32) (*Manager, error) {
	if currentHeight == 0 {
		return nil, fmt.Errorf("invalid current height %d",
			currentHeight)
	}

	m := &Manager{
		cfg:                     cfg,
		newLoopInChan:           make(chan *newSwapRequest),
		exitChan:                make(chan struct{}),
		sweepRequestConcurrency: maxConcurrentSweepRequests,
	}
	m.currentHeight.Store(currentHeight)

	return m, nil
}

// Run runs the static address loop-in manager.
func (m *Manager) Run(ctx context.Context, initChan chan struct{}) error {
	defer close(m.exitChan)

	registerBlockNtfn := m.cfg.ChainNotifier.RegisterBlockEpochNtfn
	newBlockChan, newBlockErrChan, err := registerBlockNtfn(ctx)
	if err != nil {
		log.Errorf("unable to register for block notifications: %v",
			err)

		return err
	}

	// Upon start of the loop-in manager we reinstate all previous loop-ins
	// that are not yet completed.
	err = m.recoverLoopIns(ctx)
	if err != nil {
		log.Errorf("unable to recover loop-ins: %v", err)

		return err
	}

	// Register for notifications of loop-in sweep requests.
	sweepReqs := m.cfg.NotificationManager.
		SubscribeStaticLoopInSweepRequests(ctx)

	// A fixed worker pool gives the notification stream bounded
	// backpressure while still processing the server's fee variants
	// concurrently.
	sweepCtx, cancelSweepHandlers := context.WithCancel(ctx)
	var sweepHandlers sync.WaitGroup
	sweepRequestsClosed := make(chan struct{})
	var sweepRequestsCloseOnce sync.Once
	for range m.sweepRequestConcurrency {
		sweepHandlers.Go(func() {
			m.runSweepRequestWorker(
				sweepCtx, sweepReqs, sweepRequestsClosed,
				&sweepRequestsCloseOnce,
			)
		})
	}
	defer func() {
		cancelSweepHandlers()
		sweepHandlers.Wait()
	}()

	// Communicate to the caller that the address manager has completed its
	// initialization.
	close(initChan)

	var loopIn *StaticAddressLoopIn
	for {
		select {
		case height := <-newBlockChan:
			m.currentHeight.Store(uint32(height))

		case err = <-newBlockErrChan:
			return err

		case request := <-m.newLoopInChan:
			loopIn, err = m.initiateLoopIn(
				ctx, request.loopInRequest,
			)
			if err != nil {
				log.Errorf("Error initiating loop-in swap: %v",
					err)
			}

			// We forward the initialized loop-in and error to
			// DeliverLoopInRequest.
			resp := &newSwapResponse{
				loopIn: loopIn,
				err:    err,
			}
			select {
			case request.respChan <- resp:

			case <-ctx.Done():
				return ctx.Err()
			}

		case <-sweepRequestsClosed:
			// The channel has been closed, we'll stop the loop-in
			// manager.
			log.Debugf("Stopping loop-in manager " +
				"(ntfnChan closed)")

			return fmt.Errorf("ntfnChan closed")

		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// runSweepRequestWorker processes notifications until the subscription or
// manager context closes.
func (m *Manager) runSweepRequestWorker(ctx context.Context,
	sweepReqs <-chan *swapserverrpc.ServerStaticLoopInSweepNotification,
	sweepRequestsClosed chan struct{}, closeOnce *sync.Once) {

	for {
		select {
		case sweepReq, ok := <-sweepReqs:
			if !ok {
				closeOnce.Do(func() {
					close(sweepRequestsClosed)
				})

				return
			}

			err := m.handleLoopInSweepReq(ctx, sweepReq)
			if err != nil {
				log.Errorf("Error handling loop-in sweep "+
					"request: %v", err)
			}

		case <-ctx.Done():
			return
		}
	}
}

// notifyNotFinished notifies the server that a swap is not finished by
// sending the defined error message.
func (m *Manager) notifyNotFinished(ctx context.Context, swapHash lntypes.Hash,
	txId chainhash.Hash) error {

	_, err := m.cfg.Server.PushStaticAddressSweeplessSigs(
		ctx, &swapserverrpc.PushStaticAddressSweeplessSigsRequest{
			SwapHash:     swapHash[:],
			Txid:         txId[:],
			ErrorMessage: SwapNotFinishedMsg,
		})

	return err
}

// handleLoopInSweepReq handles a loop-in sweep request from the server.
// It first checks if the requested loop-in is finished as expected and if
// yes will send signature to the server for the provided psbt.
func (m *Manager) handleLoopInSweepReq(ctx context.Context,
	req *swapserverrpc.ServerStaticLoopInSweepNotification) error {

	if req == nil {
		return errors.New("sweep request is nil")
	}

	swapHash, err := lntypes.MakeHash(req.SwapHash)
	if err != nil {
		return err
	}

	reader := bytes.NewReader(req.SweepTxPsbt)
	sweepPacket, err := psbt.NewFromRawBytes(reader, false)
	if err != nil {
		return err
	}
	if sweepPacket.UnsignedTx == nil {
		return errors.New("sweep PSBT has no unsigned transaction")
	}

	sweepTx := sweepPacket.UnsignedTx

	// Fetch the loop-in from the store.
	loopIn, err := m.cfg.Store.GetLoopInByHash(ctx, swapHash)
	if err != nil {
		return err
	}

	ignoreUnknownOutpoints := false
	deposits, err := m.cfg.DepositManager.DepositsForOutpoints(
		ctx, loopIn.DepositOutpoints, ignoreUnknownOutpoints,
	)
	if err != nil {
		return err
	}

	// If the loop-in is not in the Succeeded state we return an
	// error.
	if !loopIn.IsInState(Succeeded) {
		// We'll notify the server that we don't consider the swap
		// finished yet, so it can retry later.
		_ = m.notifyNotFinished(ctx, swapHash, sweepTx.TxHash())
		return fmt.Errorf("loop-in %v not in Succeeded state",
			swapHash)
	}

	// A legacy mapping may omit this swap from the input-based lookup below.
	// Validate its original deposits even when no rows still map to it.
	if loopIn.SelectedAmount > 0 {
		if err := validateChangeDepositSnapshot(loopIn); err != nil {
			return fmt.Errorf("cannot verify change for swap %x: %w",
				swapHash[:], err)
		}
	}

	// If the user selected an amount that is less than the total deposit
	// amount we'll check that the server sends us the correct change amount
	// back to our static address.
	err = m.checkChange(ctx, sweepTx)
	if err != nil {
		return err
	}

	// Check if all the deposits requested are part of the loop-in and
	// find them in the requested sweep.
	depositToIdxMap, err := mapDepositsToIndices(req, loopIn, sweepTx)
	if err != nil {
		return err
	}

	prevoutMap, err := validateSweepPrevouts(sweepTx, req.PrevoutInfo)
	if err != nil {
		return err
	}

	// The server supplies prevouts for the full batch, but deposit values
	// and scripts signed by this client must match local wallet state.
	err = validateSigningPrevouts(
		req.DepositToNonces, deposits, prevoutMap,
	)
	if err != nil {
		return err
	}

	prevOutputFetcher := txscript.NewMultiPrevOutFetcher(
		prevoutMap,
	)

	sigHashes := txscript.NewTxSigHashes(
		sweepPacket.UnsignedTx, prevOutputFetcher,
	)

	// We'll now sign for every deposit that is part of the loop-in.
	responseMap := make(
		map[string]*swapserverrpc.ClientSweeplessSigningInfo,
		len(req.DepositToNonces),
	)
	depositMap := make(map[string]*deposit.Deposit, len(deposits))
	for _, d := range deposits {
		depositMap[d.String()] = d
	}

	for depositOutpoint, nonce := range req.DepositToNonces {
		d, ok := depositMap[depositOutpoint]
		if !ok {
			return fmt.Errorf("deposit %v not found in loop-in",
				depositOutpoint)
		}

		taprootSigHash, err := txscript.CalcTaprootSignatureHash(
			sigHashes, txscript.SigHashDefault,
			sweepPacket.UnsignedTx,
			depositToIdxMap[depositOutpoint], prevOutputFetcher,
		)
		if err != nil {
			return err
		}

		var sigHash [32]byte

		serverNonce, err := byteSliceTo66ByteSlice(nonce)
		if err != nil {
			return fmt.Errorf("invalid server nonce for "+
				"deposit %v: %w", depositOutpoint, err)
		}

		musig2Session, err := staticutil.CreateMusig2Session(
			ctx, m.cfg.Signer, d,
		)
		if err != nil {
			return err
		}
		// We'll clean up the session if we don't get to signing.
		defer func() {
			err = m.cfg.Signer.MuSig2Cleanup(
				context.WithoutCancel(ctx),
				musig2Session.SessionID,
			)
			if err != nil {
				log.Errorf("Error cleaning up musig2 session: "+
					" %v", err)
			}
		}()

		haveAllNonces, err := m.cfg.Signer.MuSig2RegisterNonces(
			ctx, musig2Session.SessionID,
			[][musig2.PubNonceSize]byte{serverNonce},
		)
		if err != nil {
			return err
		}

		if !haveAllNonces {
			return fmt.Errorf("expected all nonces to be " +
				"registered")
		}

		copy(sigHash[:], taprootSigHash)

		// Since our MuSig2 session has all nonces, we can now create
		// the local partial signature by signing the sig hash.
		sig, err := m.cfg.Signer.MuSig2Sign(
			ctx, musig2Session.SessionID, sigHash, false,
		)
		if err != nil {
			return err
		}

		signingInfo := &swapserverrpc.ClientSweeplessSigningInfo{
			Nonce: musig2Session.PublicNonce[:],
			Sig:   sig,
		}
		responseMap[depositOutpoint] = signingInfo
	}

	txHash := sweepTx.TxHash()

	_, err = m.cfg.Server.PushStaticAddressSweeplessSigs(
		ctx, &swapserverrpc.PushStaticAddressSweeplessSigsRequest{
			SwapHash:    loopIn.SwapHash[:],
			Txid:        txHash[:],
			SigningInfo: responseMap,
		},
	)
	return err
}

// validateSweepPrevouts verifies that the prevout list is an exact, unique
// mapping for every unsigned transaction input.
func validateSweepPrevouts(sweepTx *wire.MsgTx,
	prevoutInfo []*swapserverrpc.PrevoutInfo) (
	map[wire.OutPoint]*wire.TxOut, error) {

	if len(sweepTx.TxIn) != len(prevoutInfo) {
		return nil, fmt.Errorf("expected %v prevouts, got %v",
			len(sweepTx.TxIn), len(prevoutInfo))
	}

	prevoutMap := make(map[wire.OutPoint]*wire.TxOut, len(prevoutInfo))
	for i, prevout := range prevoutInfo {
		if prevout == nil {
			return nil, fmt.Errorf("prevout %v is nil", i)
		}
		if prevout.Value > math.MaxInt64 {
			return nil, fmt.Errorf(
				"prevout %v value overflows int64", i,
			)
		}

		txID, err := chainhash.NewHash(prevout.TxidBytes)
		if err != nil {
			return nil, fmt.Errorf("invalid prevout %v txid: %w", i,
				err)
		}

		outpoint := wire.OutPoint{
			Hash:  *txID,
			Index: prevout.OutputIndex,
		}
		if _, ok := prevoutMap[outpoint]; ok {
			return nil, fmt.Errorf("duplicate prevout %v", outpoint)
		}

		prevoutMap[outpoint] = &wire.TxOut{
			Value:    int64(prevout.Value),
			PkScript: bytes.Clone(prevout.PkScript),
		}
	}

	transactionInputs := make(map[wire.OutPoint]struct{}, len(sweepTx.TxIn))
	for _, txIn := range sweepTx.TxIn {
		outpoint := txIn.PreviousOutPoint
		if _, ok := transactionInputs[outpoint]; ok {
			return nil, fmt.Errorf("duplicate transaction input %v",
				outpoint)
		}
		transactionInputs[outpoint] = struct{}{}

		if _, ok := prevoutMap[outpoint]; !ok {
			return nil, fmt.Errorf(
				"missing prevout for transaction input %v",
				outpoint,
			)
		}
	}

	return prevoutMap, nil
}

// validateSigningPrevouts verifies locally known values and scripts for each
// deposit the server asks this client to sign.
func validateSigningPrevouts(depositToNonces map[string][]byte,
	deposits []*deposit.Deposit,
	prevoutMap map[wire.OutPoint]*wire.TxOut) error {

	depositsByOutpoint := make(map[string]*deposit.Deposit, len(deposits))
	for _, currentDeposit := range deposits {
		if currentDeposit == nil {
			return errors.New("deposit lookup returned nil deposit")
		}

		depositsByOutpoint[currentDeposit.OutPoint.String()] =
			currentDeposit
	}

	for depositOutpoint := range depositToNonces {
		currentDeposit, ok := depositsByOutpoint[depositOutpoint]
		if !ok {
			return fmt.Errorf(
				"no local deposit for signing outpoint %v",
				depositOutpoint,
			)
		}

		prevout, ok := prevoutMap[currentDeposit.OutPoint]
		if !ok {
			return fmt.Errorf("missing signing prevout %v",
				currentDeposit.OutPoint)
		}
		if prevout.Value != int64(currentDeposit.Value) {
			return fmt.Errorf("signing prevout %v value mismatch",
				currentDeposit.OutPoint)
		}
		if currentDeposit.AddressParams == nil {
			return fmt.Errorf("missing static address parameters for "+
				"signing prevout %v", currentDeposit.OutPoint)
		}
		if !bytes.Equal(
			prevout.PkScript, currentDeposit.AddressParams.PkScript,
		) {

			return fmt.Errorf("signing prevout %v script mismatch",
				currentDeposit.OutPoint)
		}
	}

	return nil
}

// checkChange ensures that the server sends us the correct change amount back
// to our static addresses. The server consolidates change by output script, so
// we mirror that behavior when calculating the expected outputs for a batch.
func (m *Manager) checkChange(ctx context.Context,
	sweepTx *wire.MsgTx) error {

	prevOuts := make([]string, len(sweepTx.TxIn))
	for i, in := range sweepTx.TxIn {
		prevOuts[i] = in.PreviousOutPoint.String()
	}

	ignoreUnknownOutpoints := true
	deposits, err := m.cfg.DepositManager.DepositsForOutpoints(
		ctx, prevOuts, ignoreUnknownOutpoints,
	)
	if err != nil {
		return err
	}

	depositIDs := make([]deposit.ID, len(deposits))
	for i, d := range deposits {
		depositIDs[i] = d.ID
	}

	swapHashes, err := m.cfg.Store.SwapHashesForDepositIDs(ctx, depositIDs)
	if err != nil {
		return err
	}

	expectedChanges := make(map[string]*wire.TxOut)
	for swapHash := range swapHashes {
		loopIn, err := m.cfg.Store.GetLoopInByHash(ctx, swapHash)
		if err != nil {
			return err
		}

		// Deposit ownership can change after a retry. Never calculate a
		// partial swap's change from an incomplete historical join.
		if loopIn.SelectedAmount > 0 {
			if err := validateChangeDepositSnapshot(loopIn); err != nil {
				return fmt.Errorf("cannot verify change for swap %x: %w",
					swapHash[:], err)
			}
		}

		changeAmt := loopIn.ExpectedChangeAmount()
		if changeAmt == 0 {
			continue
		}

		if loopIn.ChangeAddressParams == nil {
			return fmt.Errorf("missing change address for swap %x",
				swapHash[:])
		}

		log.Debugf("expected change output to static address, "+
			"swap_hash=%x, selected_amount=%v, "+
			"expected_change_amount=%v", swapHash[:],
			loopIn.SelectedAmount, changeAmt)

		pkScript := loopIn.ChangeAddressParams.PkScript
		scriptKey := string(pkScript)
		expectedChange, ok := expectedChanges[scriptKey]
		if ok {
			expectedChange.Value += int64(changeAmt)
			continue
		}

		expectedChanges[scriptKey] = &wire.TxOut{
			Value:    int64(changeAmt),
			PkScript: bytes.Clone(pkScript),
		}
	}

	if len(expectedChanges) == 0 {
		return nil
	}

	for _, expected := range expectedChanges {
		var found bool
		for _, out := range sweepTx.TxOut {
			if out.Value == expected.Value &&
				bytes.Equal(out.PkScript, expected.PkScript) {

				found = true
				break
			}
		}

		if found {
			continue
		}

		return fmt.Errorf("couldn't find expected change of %v "+
			"satoshis sent to static address", expected.Value)
	}

	return nil
}

// validateChangeDepositSnapshot requires every original input before its value
// contributes to the expected change. Store-loaded deposits follow snapshot order.
func validateChangeDepositSnapshot(loopIn *StaticAddressLoopIn) error {
	if len(loopIn.DepositOutpoints) == 0 ||
		len(loopIn.Deposits) != len(loopIn.DepositOutpoints) {

		return fmt.Errorf("incomplete deposit snapshot: have %d of %d deposits",
			len(loopIn.Deposits), len(loopIn.DepositOutpoints))
	}

	seen := make(map[wire.OutPoint]struct{}, len(loopIn.DepositOutpoints))
	for i, encoded := range loopIn.DepositOutpoints {
		outpoint, err := wire.NewOutPointFromString(encoded)
		if err != nil {
			return fmt.Errorf("invalid deposit snapshot outpoint %q: %w",
				encoded, err)
		}
		if _, ok := seen[*outpoint]; ok {
			return fmt.Errorf("duplicate deposit snapshot outpoint %v", outpoint)
		}
		seen[*outpoint] = struct{}{}

		d := loopIn.Deposits[i]
		if d == nil || d.OutPoint != *outpoint {
			return fmt.Errorf("deposit snapshot mismatch at input %d", i)
		}
	}

	return nil
}

// recover stars a loop-in state machine for each non-final loop-in to pick up
// work where it was left off before the restart.
func (m *Manager) recoverLoopIns(ctx context.Context) error {
	log.Infof("Recovering static address loop-ins...")

	// Reconcile locks before starting recovered FSMs or admitting new swaps.
	// Initialization persists the deposit lock before it creates a swap, so
	// a crash can leave LoopingIn deposits with no recoverable owner.
	pendingLoopIns, err := m.cfg.Store.GetStaticAddressLoopInSwapsByStates(
		ctx, PendingStates,
	)
	if err != nil {
		return err
	}
	if err := m.reconcileLoopInDeposits(ctx, pendingLoopIns); err != nil {
		return err
	}

	for _, loopIn := range pendingLoopIns {
		log.Debugf("Recovering loopIn %x", loopIn.SwapHash[:])

		// Retrieve all deposits regardless of deposit state. If all
		// deposits are active in the in-mem map of the deposits manager,
		// use those active instances. Otherwise, keep the store's
		// swap_hash/deposit-id reconstruction and continue recovery.
		activeDeposits, allActive := m.activeDepositsForLoopIn(loopIn)
		if !allActive {
			log.Errorf("one or more deposits are not active")
		} else {
			loopIn.Deposits = activeDeposits
		}

		// Create a state machine for a given loop-in.
		recovery := true
		fsm, err := NewFSM(ctx, loopIn, m.cfg, recovery)
		if err != nil {
			return err
		}

		// Send the OnRecover event to the state machine.
		go func() {
			err := fsm.SendEvent(ctx, OnRecover, nil)
			if err != nil {
				log.Errorf("Error sending OnRecover "+
					"event: %v", err)
			}
		}()
	}

	return nil
}

// reconcileLoopInDeposits repairs initialization and final-state persistence
// gaps. A legacy keep-first migration can map a reused deposit to an older
// released swap, including one still monitoring its canceled invoice. Consult
// newer live swap snapshots before accepting the mapped owner;
// arbitrary completed historical snapshots must not reclaim reused deposits.
func (m *Manager) reconcileLoopInDeposits(ctx context.Context,
	loopIns []*StaticAddressLoopIn) error {

	deposits, err := m.cfg.DepositManager.GetActiveDepositsInState(
		deposit.LoopingIn,
	)
	if err != nil {
		return err
	}
	active := make(map[wire.OutPoint]*deposit.Deposit, len(deposits))
	for _, d := range deposits {
		active[d.OutPoint] = d
	}
	owners := make(map[lntypes.Hash]*StaticAddressLoopIn)
	claims := make(map[wire.OutPoint]map[lntypes.Hash]LoopInClaim)
	indexClaims := func(swaps []LoopInClaim) error {
		for _, claim := range swaps {
			for _, encoded := range claim.DepositOutpoints {
				outpoint, err := wire.NewOutPointFromString(encoded)
				if err != nil {
					return fmt.Errorf("invalid recovery outpoint for "+
						"swap %v: %w", claim.SwapHash, err)
				}
				d, ok := active[*outpoint]
				if !ok {
					continue
				}

				// Every pending claimant needs all known original inputs
				// to reconstruct its HTLC, even if ownership is ambiguous.
				// Supplying metadata does not grant release authority.
				recovered := owners[claim.SwapHash]
				contains := func(current *deposit.Deposit) bool {
					return current.OutPoint == d.OutPoint
				}
				if recovered != nil && !slices.ContainsFunc(
					recovered.Deposits, contains,
				) {

					recovered.Deposits = append(recovered.Deposits, d)
					recovered.Deposits = orderDepositsBySnapshot(
						recovered.Deposits, recovered.DepositOutpoints,
					)
				}
				if claims[*outpoint] == nil {
					claims[*outpoint] = make(map[lntypes.Hash]LoopInClaim)
				}
				claims[*outpoint][claim.SwapHash] = claim
			}
		}
		return nil
	}
	pendingClaims := make([]LoopInClaim, 0, len(loopIns))
	for _, swap := range loopIns {
		owners[swap.SwapHash] = swap
		pendingClaims = append(pendingClaims, LoopInClaim{
			ID: swap.ID, SwapHash: swap.SwapHash, State: swap.GetState(),
			DepositOutpoints: swap.DepositOutpoints,
		})
	}
	if err := indexClaims(pendingClaims); err != nil {
		return err
	}
	isPaid := func(state fsm.StateType) bool {
		return state == Succeeded || state == SucceededTransitioningFailed ||
			state == PaymentReceived
	}

	// A keep-first legacy mapping may name a released swap that still
	// monitors its canceled invoice. Load mapped owners once, and bound the
	// compact paid-claim lookup by the oldest owner that might be stale.
	checkPaidClaims := false
	afterID := int32(math.MaxInt32)
	for _, d := range deposits {
		var owner *StaticAddressLoopIn
		if d.SwapHash != nil {
			var cached bool
			owner, cached = owners[*d.SwapHash]
			if !cached {
				owner, err = m.cfg.Store.GetLoopInByHash(ctx, *d.SwapHash)
				if err != nil && !errors.Is(err, sql.ErrNoRows) &&
					!errors.Is(err, ErrLoopInNotFound) {

					return fmt.Errorf("unable to recover deposit owner: %w", err)
				}
				owners[*d.SwapHash] = owner
			}
		}
		if owner != nil && isPaid(owner.GetState()) {
			continue
		}
		checkPaidClaims = true
		if owner == nil {
			afterID = 0
		} else {
			afterID = min(afterID, owner.ID)
		}
	}
	if checkPaidClaims {
		paidClaims, err := m.cfg.Store.GetPaidStaticAddressLoopInClaims(
			ctx, afterID,
		)
		if err != nil {
			return err
		}
		if err := indexClaims(paidClaims); err != nil {
			return err
		}
	}

	for _, d := range deposits {
		if !d.IsInState(deposit.LoopingIn) {
			continue
		}
		event, target := fsm.OnError, deposit.Deposited
		var owner *StaticAddressLoopIn
		if d.SwapHash != nil {
			owner = owners[*d.SwapHash]
		}
		var ownerState fsm.StateType
		var ownerHash lntypes.Hash
		if owner != nil {
			ownerState, ownerHash = owner.GetState(), owner.SwapHash
		}

		// A paid owner is irreversible. Otherwise, a newer live claim can
		// supersede a stale legacy mapping, even if the old swap remains
		// pending. Older snapshots cannot reclaim a modern retry's deposit.
		if !isPaid(ownerState) {
			var candidates []LoopInClaim
			for _, candidate := range claims[d.OutPoint] {
				if owner != nil && candidate.ID <= owner.ID {
					continue
				}
				candidates = append(candidates, candidate)
			}
			if len(candidates) > 1 {
				m.cfg.DepositManager.ClearLoopInClaim(d.OutPoint)
				candidateHashes := make([]string, len(candidates))
				for i, candidate := range candidates {
					candidateHashes[i] = candidate.SwapHash.String()
				}
				slices.Sort(candidateHashes)
				log.Warnf("Ambiguous live owners for loop-in deposit "+
					"%v; claimant swaps=%v; keeping it locked",
					d.OutPoint, candidateHashes)
				continue
			}
			if len(candidates) == 1 {
				ownerState, ownerHash = candidates[0].State,
					candidates[0].SwapHash
			}
		}
		if ownerState != fsm.EmptyState {
			switch ownerState {
			case Succeeded, SucceededTransitioningFailed, PaymentReceived:
				event, target = deposit.OnLoopedIn, deposit.LoopedIn
			default:
				if slices.Contains(PendingStates, ownerState) {
					if err := m.cfg.DepositManager.RestoreLoopInClaim(
						ctx, []*deposit.Deposit{d}, ownerHash,
					); err != nil {
						return err
					}

					continue
				}
			}
		}
		log.Infof("Reconciling recovered loop-in deposit %v to %v",
			d.OutPoint, target)
		if err := m.cfg.DepositManager.TransitionDeposits(
			ctx, []*deposit.Deposit{d}, event, target,
		); err != nil {
			return fmt.Errorf("unable to reconcile deposit %v: %w",
				d.OutPoint, err)
		}
	}
	return nil
}

// DeliverLoopInRequest forwards a loop-in request from the server to the
// manager run loop to initiate a new loop-in swap.
func (m *Manager) DeliverLoopInRequest(ctx context.Context,
	req *loop.StaticAddressLoopInRequest) (*StaticAddressLoopIn, error) {

	request := &newSwapRequest{
		loopInRequest: req,
		// The response channel is buffered so that the manager's run
		// loop can always deliver its response, even if this caller
		// stopped waiting because its context was canceled.
		respChan: make(chan *newSwapResponse, 1),
	}

	// Send the new loop-in request to the manager run loop.
	select {
	case m.newLoopInChan <- request:

	case <-m.exitChan:
		return nil, fmt.Errorf("loop-in manager has been canceled")

	case <-ctx.Done():
		return nil, fmt.Errorf("context canceled while initiating " +
			"a loop-in swap")
	}

	// Wait for the response from the manager run loop.
	select {
	case resp := <-request.respChan:
		return resp.loopIn, resp.err

	case <-m.exitChan:
		return nil, fmt.Errorf("loop-in manager has been canceled")

	case <-ctx.Done():
		return nil, fmt.Errorf("context canceled while waiting for " +
			"loop-in swap response")
	}
}

// initiateLoopIn initiates a loop-in swap. It passes the request to the server
// along with all relevant loop-in information.
func (m *Manager) initiateLoopIn(ctx context.Context,
	req *loop.StaticAddressLoopInRequest) (*StaticAddressLoopIn, error) {

	var (
		err               error
		selectedOutpoints = req.DepositOutpoints
		selectedDeposits  []*deposit.Deposit
	)

	err = m.cfg.DepositManager.EnsureDepositsFresh(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to refresh deposits: %w", err)
	}

	// Determine which deposits to use for the loop-in swap. If none are
	// selected by the client, we will coin-select them based on the amount.
	switch {
	case len(selectedOutpoints) == 0 && req.SelectedAmount == 0:
		return nil, fmt.Errorf("neither deposit outpoints nor amount " +
			"provided")

	case len(selectedOutpoints) > 0:
		// Retrieve all deposits referenced by the outpoints and ensure
		// that they are in state Deposited.
		var active bool
		selectedDeposits, active = m.cfg.DepositManager.
			AllStringOutpointsActiveDeposits(
				selectedOutpoints, deposit.Deposited,
			)
		if !active {
			return nil, fmt.Errorf("one or more deposits are not in "+
				"state %s", deposit.Deposited)
		}

		// The server rejects deposits whose static-address timeout is
		// too close to the HTLC timeout. Automatic selection already
		// filters those deposits, so manual outpoint selection must
		// enforce the same rule before quoting and initiating a swap.
		err = ValidateDepositsSwappable(
			selectedDeposits, m.currentHeight.Load(),
		)
		if err != nil {
			return nil, err
		}

	case len(selectedOutpoints) == 0:
		// If an amount was provided, we'll coin-select deposits to
		// cover for the amount.
		allDeposits, err := m.cfg.DepositManager.
			GetActiveDepositsInState(deposit.Deposited)
		if err != nil {
			return nil, fmt.Errorf("unable to retrieve all "+
				"deposits: %w", err)
		}

		selectedDeposits, err = SelectDeposits(
			req.SelectedAmount, allDeposits, m.currentHeight.Load(),
		)
		if err != nil {
			return nil, fmt.Errorf("unable to select deposits: %w",
				err)
		}

		selectedOutpoints = make([]string, 0, len(selectedDeposits))
		for _, deposit := range selectedDeposits {
			selectedOutpoints = append(selectedOutpoints,
				deposit.String())
		}
	}

	// Calculate the total deposit amount and check if the selected amount
	// would leave a dust output.
	swapAmount, err := DepositSwapAmount(
		selectedDeposits, req.SelectedAmount, req.Fast,
	)
	if err != nil {
		return nil, err
	}

	// Private and route hints are mutually exclusive as setting private
	// means we retrieve our own route hints from the connected node.
	if len(req.RouteHints) != 0 && req.Private {
		return nil, fmt.Errorf("private and route hints are mutually " +
			"exclusive")
	}

	// If private is set, we generate route hints.
	if req.Private {
		// If last_hop is set, we'll only add channels with peers set to
		// the last_hop parameter.
		includeNodes := make(map[route.Vertex]struct{})
		if req.LastHop != nil {
			includeNodes[*req.LastHop] = struct{}{}
		}

		// Because the Private flag is set, we'll generate our own set
		// of hop hints.
		req.RouteHints, err = loop.SelectHopHints(
			ctx, m.cfg.LndClient, swapAmount,
			loop.DefaultMaxHopHints, includeNodes,
		)
		if err != nil {
			return nil, fmt.Errorf("unable to generate hop "+
				"hints: %w", err)
		}
	}

	// Request the current server loop in terms and use these to calculate
	// the swap fee that we should subtract from the swap amount in the
	// payment request that we send to the server. We pass nil as optional
	// route hints as hop hint selection when generating invoices with
	// private channels is an LND side black box feature. Advanced users
	// will quote directly anyway, and there they are able to add specific
	// route hints.
	// The quote call will also request a probe from the server to ensure
	// feasibility of a loop-in for the selected.
	numDeposits := uint32(len(selectedDeposits))
	quote, err := m.cfg.QuoteGetter.GetLoopInQuote(
		ctx, swapAmount, m.cfg.NodePubkey, req.LastHop, req.RouteHints,
		req.Initiator, numDeposits, req.Fast,
	)
	if err != nil {
		return nil, fmt.Errorf("unable to get loop in quote: %w", err)
	}

	// If the previously accepted quote fee is lower than what is quoted, we
	// abort the swap.
	if quote.SwapFee > req.MaxSwapFee {
		log.Warnf("Swap fee %v exceeding maximum of %v",
			quote.SwapFee, req.MaxSwapFee)

		return nil, loop.ErrSwapFeeTooHigh
	}

	paymentTimeoutSeconds := uint32(DefaultPaymentTimeoutSeconds)
	if req.PaymentTimeoutSeconds != 0 {
		paymentTimeoutSeconds = req.PaymentTimeoutSeconds
	}

	swap := &StaticAddressLoopIn{
		ProtocolVersion: version.AddressProtocolVersion(
			version.CurrentRPCProtocolVersion(),
		),
		SelectedAmount: req.SelectedAmount,
		// Copy into a nil slice so the swap owns a stable snapshot
		// instead of aliasing the caller's selectedOutpoints slice.
		DepositOutpoints: append(
			[]string(nil), selectedOutpoints...,
		),
		Deposits:              selectedDeposits,
		Label:                 req.Label,
		Initiator:             req.Initiator,
		InitiationTime:        time.Now(),
		RouteHints:            req.RouteHints,
		QuotedSwapFee:         quote.SwapFee,
		MaxSwapFee:            req.MaxSwapFee,
		PaymentTimeoutSeconds: paymentTimeoutSeconds,
		Fast:                  req.Fast,
	}
	if req.LastHop != nil {
		swap.LastHop = req.LastHop[:]
	}

	swap.InitiationHeight = m.currentHeight.Load()

	return m.startLoopInFsm(ctx, swap)
}

// startLoopInFsm initiates a loop-in state machine based on the user-provided
// swap information, sends that info to the server and waits for the server to
// return htlc signature information. It then creates the loop-in object in the
// database.
func (m *Manager) startLoopInFsm(ctx context.Context,
	loopIn *StaticAddressLoopIn) (*StaticAddressLoopIn, error) {

	// Create a state machine for a given deposit.
	recovery := false
	loopInFsm, err := NewFSM(ctx, loopIn, m.cfg, recovery)
	if err != nil {
		return nil, err
	}

	// Send the start event to the state machine.
	go func() {
		err := loopInFsm.SendEvent(ctx, OnInitHtlc, nil)
		if err != nil {
			log.Errorf("Error sending OnInitHtlc event: %v", err)
		}
	}()

	// If an error occurs before SignHtlcTx is reached we consider the swap
	// failed and abort early.
	err = loopInFsm.DefaultObserver.WaitForState(
		ctx, time.Minute, SignHtlcTx,
		fsm.WithAbortEarlyOnErrorOption(),
	)
	if err != nil {
		return nil, err
	}

	return loopIn, nil
}

// GetAllSwaps returns all static address loop-in swaps from the database store.
func (m *Manager) GetAllSwaps(ctx context.Context) ([]*StaticAddressLoopIn,
	error) {

	return m.cfg.Store.GetStaticAddressLoopInSwapsByStates(
		ctx, AllStates,
	)
}

// activeDepositsForLoopIn returns the active deposit instances for a loop-in
// using the current deposit outpoints reconstructed by the store. The stored
// deposit outpoint snapshots remain the original swap inputs and are not the
// source of truth for current deposit rows.
func (m *Manager) activeDepositsForLoopIn(loopIn *StaticAddressLoopIn) (
	[]*deposit.Deposit, bool) {

	outpoints := loopIn.DepositOutpoints
	if len(loopIn.Deposits) > 0 {
		outpoints = make([]string, 0, len(loopIn.Deposits))
		for _, d := range loopIn.Deposits {
			outpoints = append(outpoints, d.OutPoint.String())
		}
	}

	return m.cfg.DepositManager.AllStringOutpointsActiveDeposits(
		outpoints, fsm.EmptyState,
	)
}

// SelectDeposits sorts deposits by confirmation status first, then by amount in
// descending order, then by blocks-until-expiry in ascending order. It then
// selects the deposits that are needed to cover the amount requested without
// leaving a dust change. It returns an error if the sum of deposits minus dust
// is less than the requested amount.
func SelectDeposits(targetAmount btcutil.Amount,
	unfilteredDeposits []*deposit.Deposit, blockHeight uint32) (
	[]*deposit.Deposit, error) {

	// Filter out deposits that are too close to expiry to be swapped.
	var deposits []*deposit.Deposit
	for _, d := range unfilteredDeposits {
		confirmationHeight := d.GetConfirmationHeight()
		if d.AddressParams == nil {
			return nil, fmt.Errorf("missing static address parameters "+
				"for deposit %s", d.OutPoint.String())
		}

		if !IsSwappable(
			uint32(confirmationHeight), blockHeight,
			d.AddressParams.Expiry,
		) {

			log.Debugf("Skipping deposit %s as it expires before "+
				"the htlc", d.OutPoint.String())

			continue
		}

		deposits = append(deposits, d)
	}

	// Sort confirmed deposits ahead of unconfirmed ones so auto-selection
	// prefers deposits the server can accept immediately. Within each group
	// we prefer larger deposits, then earlier expiries.
	sort.Slice(deposits, func(i, j int) bool {
		iConfirmationHeight := deposits[i].GetConfirmationHeight()
		jConfirmationHeight := deposits[j].GetConfirmationHeight()
		iConfirmed := iConfirmationHeight > 0
		jConfirmed := jConfirmationHeight > 0
		if iConfirmed != jConfirmed {
			return iConfirmed
		}

		if deposits[i].Value == deposits[j].Value {
			iExp := blocksUntilDepositExpiry(
				uint32(iConfirmationHeight), blockHeight,
				deposits[i].AddressParams.Expiry,
			)
			jExp := blocksUntilDepositExpiry(
				uint32(jConfirmationHeight), blockHeight,
				deposits[j].AddressParams.Expiry,
			)

			return iExp < jExp
		}
		return deposits[i].Value > deposits[j].Value
	})

	// Select the deposits that are needed to cover the swap amount without
	// leaving a dust change.
	var selectedDeposits []*deposit.Deposit
	var selectedAmount btcutil.Amount
	for _, deposit := range deposits {
		selectedDeposits = append(selectedDeposits, deposit)
		selectedAmount += deposit.Value
		if selectedAmount == targetAmount {
			return selectedDeposits, nil
		}
		if selectedAmount > targetAmount {
			if selectedAmount-targetAmount >= dustLimit {
				return selectedDeposits, nil
			}
		}
	}

	return nil, fmt.Errorf("not enough deposits to cover "+
		"requested amount or prevent dust change, have %d but need %d",
		selectedAmount, targetAmount)
}

// IsSwappable checks if a deposit is swappable. It returns true if the deposit
// is not expired and the htlc is not too close to expiry.
func IsSwappable(confirmationHeight, blockHeight, csvExpiry uint32) bool {
	if confirmationHeight == 0 {
		return true
	}

	// The deposit expiry height is the confirmation height plus the csv
	// expiry.
	return blocksUntilDepositExpiry(
		confirmationHeight, blockHeight, csvExpiry,
	) >= DefaultLoopInOnChainCltvDelta+DepositHtlcDelta
}

// ValidateDepositsSwappable verifies that selected deposits still have enough
// timeout runway to back a static-address loop-in HTLC.
func ValidateDepositsSwappable(deposits []*deposit.Deposit,
	blockHeight uint32) error {

	for _, d := range deposits {
		if d.AddressParams == nil {
			return fmt.Errorf("missing static address parameters for "+
				"deposit %s", d.OutPoint.String())
		}

		confirmationHeight := d.GetConfirmationHeight()
		if confirmationHeight <= 0 {
			continue
		}

		swappable := IsSwappable(
			uint32(confirmationHeight), blockHeight,
			d.AddressParams.Expiry,
		)
		if !swappable {
			return fmt.Errorf("deposit %s expires before htlc",
				d.OutPoint)
		}
	}

	return nil
}

// blocksUntilDepositExpiry returns the remaining number of blocks until a
// deposit expires. Unconfirmed deposits return MaxUint32 because their CSV has
// not started yet.
func blocksUntilDepositExpiry(confirmationHeight, blockHeight,
	csvExpiry uint32) uint32 {

	if confirmationHeight == 0 {
		return math.MaxUint32
	}

	depositExpiryHeight := confirmationHeight + csvExpiry
	if depositExpiryHeight <= blockHeight {
		return 0
	}

	return depositExpiryHeight - blockHeight
}

// DepositSwapAmount validates the selected deposits and amount for a new swap.
func DepositSwapAmount(deposits []*deposit.Deposit, amount btcutil.Amount,
	fast bool) (btcutil.Amount, error) {

	total := sumOfDeposits(deposits)
	swapAmount, err := DeduceSwapAmount(total, amount)
	if err != nil {
		return 0, fmt.Errorf("unable to determine swap amount: %w", err)
	}
	if fast && swapAmount == total {
		return 0, ErrFastRequiresChange
	}

	return swapAmount, nil
}

// DeduceSwapAmount calculates the swap amount based on the selected amount and
// the total deposit amount. It checks if the selected amount leaves a dust
// change output or exceeds the total deposits value. Note that if the selected
// amount is 0, the swap amount is the total deposit value. If the selected
// amount is equal to the total deposit value, the total deposit value will be
// swapped.
func DeduceSwapAmount(totalDepositAmount btcutil.Amount,
	selectedAmount btcutil.Amount) (btcutil.Amount, error) {

	// If the selected amount leaves a dust change output or exceeds the
	// total deposits value, we return an error.
	swapAmount := selectedAmount
	remainingAmount := totalDepositAmount - selectedAmount
	switch {
	case selectedAmount < 0:
		return 0, fmt.Errorf("selected amount %v is negative",
			selectedAmount)

	case selectedAmount > 0 && selectedAmount < dustLimit:
		return 0, fmt.Errorf("selected amount %v is dust, "+
			"need at least %v", selectedAmount, dustLimit)

	case totalDepositAmount < dustLimit:
		return 0, fmt.Errorf("total deposit value %v is dust, "+
			"need at least %v", totalDepositAmount, dustLimit)

	case remainingAmount < 0:
		return 0, fmt.Errorf("selected amount %v exceeds total "+
			"deposit value %v", selectedAmount, totalDepositAmount)

	case remainingAmount > 0 && remainingAmount < dustLimit:
		return 0, fmt.Errorf("selected amount %v leaves dust change "+
			"%v", selectedAmount, remainingAmount)

	default:
		// If the remaining amount is 0 or equal or greater than the
		// dust limit, we can proceed with the swap.
	}

	// If the client didn't select an amount, we quote for the total
	// deposits value.
	if selectedAmount == 0 {
		swapAmount = totalDepositAmount
	}

	return swapAmount, nil
}

// mapDepositsToIndices maps the deposit outpoints to their respective indices
// in the sweep transaction.
func mapDepositsToIndices(
	req *swapserverrpc.ServerStaticLoopInSweepNotification,
	loopIn *StaticAddressLoopIn, sweepTx *wire.MsgTx) (map[string]int,
	error) {

	depositToIdxMap := make(map[string]int)
	for reqOutpoint := range req.DepositToNonces {
		if !slices.Contains(loopIn.DepositOutpoints, reqOutpoint) {
			return nil, fmt.Errorf("deposit outpoint not part of " +
				"loop-in")
		}

		foundDepositInTx := false

		for i, txIn := range sweepTx.TxIn {
			if txIn.PreviousOutPoint.String() == reqOutpoint {
				// Check that the deposit does not exist in the
				// map yet.
				if _, ok := depositToIdxMap[reqOutpoint]; ok {
					return nil, fmt.Errorf("deposit "+
						"outpoint %v already part of "+
						"sweep tx", reqOutpoint)
				}

				depositToIdxMap[reqOutpoint] = i
				foundDepositInTx = true
				break
			}
		}

		if !foundDepositInTx {
			return nil, fmt.Errorf("deposit outpoint %v not part "+
				"of sweep tx", reqOutpoint)
		}
	}
	return depositToIdxMap, nil
}

func sumOfDeposits(deposits []*deposit.Deposit) btcutil.Amount {
	sum := btcutil.Amount(0)
	for _, d := range deposits {
		sum += d.Value
	}

	return sum
}
