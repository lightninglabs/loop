package loopd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/taproot-assets/rfqmath"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/queue"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lightninglabs/loop"
	"github.com/lightninglabs/loop/assets"
	assetreservation "github.com/lightninglabs/loop/assets/reservation"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/instantout"
	"github.com/lightninglabs/loop/instantout/reservation"
	"github.com/lightninglabs/loop/labels"
	"github.com/lightninglabs/loop/liquidity"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/loopin"
	"github.com/lightninglabs/loop/staticaddr/openchannel"
	"github.com/lightninglabs/loop/staticaddr/staticutil"
	"github.com/lightninglabs/loop/staticaddr/withdraw"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightninglabs/loop/utils"
)

const (
	completedSwapsCount = 5

	// minConfTarget is the minimum confirmation target we'll allow clients
	// to specify. This is driven by the minimum confirmation target allowed
	// by the backing fee estimator.
	minConfTarget = 2

	defaultLoopdInitiator = "loopd"

	defaultStaticAddressPageSize = 100
	maxStaticAddressPageSize     = 1000
)

var (
	// errIncorrectChain is returned when the format of the
	// destination address provided does not match the active chain.
	errIncorrectChain = errors.New("invalid address format for the " +
		"active chain")

	// errConfTargetTooLow is returned when the chosen confirmation target
	// is below the allowed minimum.
	errConfTargetTooLow = errors.New("confirmation target too low")

	// errBalanceTooLow is returned when the loop out amount can't be
	// satisfied given total balance of the selection of channels to loop
	// out on.
	errBalanceTooLow = errors.New(
		"channel balance too low for loop out amount",
	)

	// errInvalidAddress is returned when the destination address is of
	// an unsupported format such as P2PK or P2TR addresses.
	errInvalidAddress = errors.New(
		"invalid or unsupported address",
	)
)

// swapClientServer implements the grpc service exposed by loopd.
type swapClientServer struct {
	// Required by the grpc-gateway/v2 library for forward compatibility.
	looprpc.UnimplementedSwapClientServer
	looprpc.UnimplementedDebugServer
	looprpc.UnimplementedAssetReservationsServer

	config                  *Config
	network                 lndclient.Network
	impl                    *loop.Client
	loopInQuoter            loopInQuoter
	liquidityMgr            *liquidity.Manager
	lnd                     *lndclient.LndServices
	reservationManager      *reservation.Manager
	assetReservationManager assetReservationManager
	instantOutManager       *instantout.Manager
	staticAddressManager    *address.Manager
	depositManager          staticAddressDepositManager
	withdrawalManager       *withdraw.Manager
	staticLoopInManager     *loopin.Manager
	openChannelManager      *openchannel.Manager
	assetClient             *assets.TapdClient
	swaps                   map[lntypes.Hash]loop.SwapInfo
	subscribers             map[int]chan<- any
	statusChan              chan loop.SwapInfo
	nextSubscriberID        int
	swapsLock               sync.Mutex
	mainCtx                 context.Context

	// stopDaemon is invoked to trigger a graceful shutdown of the daemon.
	stopDaemon func()
}

// loopInQuoter is the Loop client behavior required to retrieve a Loop In
// quote.
type loopInQuoter interface {
	LoopInQuote(context.Context, *loop.LoopInQuoteRequest) (
		*loop.LoopInQuote, error)
}

// staticAddressDepositManager is the deposit manager behavior required by the
// RPC server.
type staticAddressDepositManager interface {
	// EnsureDepositsFresh reconciles tracked deposits with lnd's current
	// wallet view before user-facing deposit selection.
	EnsureDepositsFresh(context.Context) error

	// GetActiveDepositsInState returns active deposits that are currently in
	// the requested state.
	GetActiveDepositsInState(fsm.StateType) ([]*deposit.Deposit, error)

	// AllStringOutpointsActiveDeposits looks up the exact selection in the
	// live set, rejecting duplicates, missing deposits and incorrect states.
	AllStringOutpointsActiveDeposits([]string, fsm.StateType) (
		[]*deposit.Deposit, bool)

	// GetVisibleDeposits returns deposits that should be shown in normal
	// user-facing views.
	GetVisibleDeposits(context.Context) ([]*deposit.Deposit, error)

	// GetVisibleAddressDeposits pages through saved addresses and optionally
	// includes their visible deposits.
	GetVisibleAddressDeposits(ctx context.Context, labels []string, afterID,
		limit int32, includeDeposits bool) ([]deposit.AddressDeposits,
		int32, error)

	// GetAllDeposits returns all known deposit records, including historical
	// records that are no longer user-visible.
	GetAllDeposits(context.Context) ([]*deposit.Deposit, error)
}

// assetReservationManager is the reservation behavior used by the RPC server.
type assetReservationManager interface {
	DiscoverAssets(context.Context) ([]*looprpc.ClientReservationAsset, error)

	// NewPurchase saves an unpaid purchase or resumes the same ID when its
	// asset and amount match. The skip flag applies only to new purchases;
	// payment requires a separate approval.
	NewPurchase(context.Context, assetreservation.ID, assetreservation.AssetSelector, uint64,
		bool) (*assetreservation.Reservation, error)

	// Get returns a saved snapshot, including completed purchases, without
	// triggering payment or changing the worker's progress.
	Get(context.Context, assetreservation.ID) (
		*assetreservation.Reservation, error)

	// List returns saved snapshots matching the state filter. The RPC
	// handler sorts and paginates them before returning a response.
	List(context.Context, assetreservation.StateFilter) (
		[]*assetreservation.Reservation, error)

	// Approve authorizes the exact quoted terms and payment limits. The
	// worker saves consent before paying and continues recovery after the
	// call returns; the response does not imply delivery is complete.
	Approve(context.Context, assetreservation.ID,
		*looprpc.ApproveAssetReservationRequest) (
		*assetreservation.Reservation, error)
}

// LoopOut initiates a loop out swap with the given parameters. The call returns
// after the swap has been set up with the swap server. From that point onwards,
// progress can be tracked via the LoopOutStatus stream that is returned from
// Monitor().
func (s *swapClientServer) LoopOut(ctx context.Context,
	in *looprpc.LoopOutRequest) (
	*looprpc.SwapResponse, error) {

	infof("Loop out request received")

	// Note that LoopOutRequest.PaymentTimeout is unsigned and therefore
	// cannot be negative.
	paymentTimeout := time.Duration(in.PaymentTimeout) * time.Second

	// Make sure we don't exceed the total allowed payment timeout.
	if paymentTimeout > s.config.TotalPaymentTimeout {
		return nil, fmt.Errorf("payment timeout %v exceeds maximum "+
			"allowed timeout of %v", paymentTimeout,
			s.config.TotalPaymentTimeout)
	}

	var sweepAddr btcaddr.Address
	var isExternalAddr bool
	var err error
	//nolint:lll
	switch {
	case in.Dest != "" && in.Account != "":
		return nil, fmt.Errorf("destination address and external " +
			"account address cannot be set at the same time")

	case in.Dest != "":
		// Decode the client provided destination address for the loop
		// out sweep.
		sweepAddr, err = btcaddr.DecodeAddress(
			in.Dest, s.lnd.ChainParams,
		)
		if err != nil {
			return nil, fmt.Errorf("decode address: %v", err)
		}

		isExternalAddr = true

	case in.Account != "" && in.AccountAddrType == looprpc.AddressType_ADDRESS_TYPE_UNKNOWN:
		return nil, liquidity.ErrAccountAndAddrType

	case in.Account != "":
		// Derive a new receiving address from the stated account.
		addrType, err := toWalletAddrType(in.AccountAddrType)
		if err != nil {
			return nil, err
		}

		// Check if account with address type exists.
		if !s.accountExists(ctx, in.Account, addrType) {
			return nil, fmt.Errorf("the provided account does " +
				"not exist")
		}

		sweepAddr, err = s.lnd.WalletKit.NextAddr(
			ctx, in.Account, addrType, false,
		)
		if err != nil {
			return nil, fmt.Errorf("NextAddr from account error: "+
				"%v", err)
		}

		isExternalAddr = true

	default:
		// Generate sweep address if none specified.
		sweepAddr, err = s.lnd.WalletKit.NextAddr(
			context.Background(), "",
			walletrpc.AddressType_WITNESS_PUBKEY_HASH, false,
		)
		if err != nil {
			return nil, fmt.Errorf("NextAddr error: %v", err)
		}
	}

	sweepConfTarget, err := validateLoopOutRequest(
		ctx, s.lnd.Client, s.lnd.ChainParams, in, sweepAddr,
		s.impl.LoopOutMaxParts,
	)
	if err != nil {
		return nil, err
	}

	// Infer if the publication deadline is set in milliseconds.
	publicationDeadline := getPublicationDeadline(in.SwapPublicationDeadline)

	req := &loop.OutRequest{
		Amount:                  btcutil.Amount(in.Amt),
		DestAddr:                sweepAddr,
		IsExternalAddr:          isExternalAddr,
		MaxMinerFee:             btcutil.Amount(in.MaxMinerFee),
		MaxPrepayAmount:         btcutil.Amount(in.MaxPrepayAmt),
		MaxPrepayRoutingFee:     btcutil.Amount(in.MaxPrepayRoutingFee),
		MaxSwapRoutingFee:       btcutil.Amount(in.MaxSwapRoutingFee),
		MaxSwapFee:              btcutil.Amount(in.MaxSwapFee),
		SweepConfTarget:         sweepConfTarget,
		HtlcConfirmations:       in.HtlcConfirmations,
		SwapPublicationDeadline: publicationDeadline,
		Label:                   in.Label,
		Initiator:               in.Initiator,
		PaymentTimeout:          paymentTimeout,
	}

	// If the asset id is set, we need to set the asset amount and asset id
	// in the request.
	if in.AssetInfo != nil {
		if len(in.AssetInfo.AssetId) != 0 &&
			len(in.AssetInfo.AssetId) != 32 {

			return nil, fmt.Errorf(
				"asset id must be set to a 32 byte value",
			)
		}

		if len(in.AssetRfqInfo.PrepayRfqId) != 0 &&
			len(in.AssetRfqInfo.PrepayRfqId) != 32 {

			return nil, fmt.Errorf(
				"prepay rfq id must be set to a 32 byte value",
			)
		}

		if len(in.AssetRfqInfo.SwapRfqId) != 0 &&
			len(in.AssetRfqInfo.SwapRfqId) != 32 {

			return nil, fmt.Errorf(
				"swap rfq id must be set to a 32 byte value",
			)
		}

		req.AssetId = in.AssetInfo.AssetId
		req.AssetPrepayRfqId = in.AssetRfqInfo.PrepayRfqId
		req.AssetSwapRfqId = in.AssetRfqInfo.SwapRfqId
	}

	// Keep accepting the deprecated single-channel field for older clients.
	switch {
	case in.LoopOutChannel != 0 && len(in.OutgoingChanSet) > 0: // nolint:staticcheck
		return nil, errors.New("loop_out_channel and outgoing_" +
			"chan_ids are mutually exclusive")

	case in.LoopOutChannel != 0: // nolint:staticcheck
		req.OutgoingChanSet = loopdb.ChannelSet{in.LoopOutChannel} // nolint:staticcheck

	default:
		req.OutgoingChanSet = in.OutgoingChanSet
	}

	info, err := s.impl.LoopOut(ctx, req)
	if err != nil {
		errorf("LoopOut: %v", err)
		return nil, err
	}

	htlcAddress := info.HtlcAddress.String()
	resp := &looprpc.SwapResponse{
		Id:            info.SwapHash.String(),
		IdBytes:       info.SwapHash[:],
		HtlcAddress:   htlcAddress, //nolint:staticcheck
		ServerMessage: info.ServerMessage,
	}

	if loopdb.CurrentProtocolVersion() < loopdb.ProtocolVersionHtlcV3 {
		resp.HtlcAddressP2Wsh = htlcAddress
	} else {
		resp.HtlcAddressP2Tr = htlcAddress
	}

	return resp, nil
}

// accountExists returns true if account under the address type exists in the
// backing lnd instance and false otherwise.
func (s *swapClientServer) accountExists(ctx context.Context, account string,
	addrType walletrpc.AddressType) bool {

	accounts, err := s.lnd.WalletKit.ListAccounts(ctx, account, addrType)
	if err != nil {
		return false
	}

	for _, a := range accounts {
		if a.Name == account {
			return true
		}
	}

	return false
}

func toWalletAddrType(addrType looprpc.AddressType) (walletrpc.AddressType,
	error) {

	switch addrType {
	case looprpc.AddressType_TAPROOT_PUBKEY:
		return walletrpc.AddressType_TAPROOT_PUBKEY, nil

	default:
		return walletrpc.AddressType_UNKNOWN,
			fmt.Errorf("unknown address type")
	}
}

func (s *swapClientServer) marshallSwap(ctx context.Context,
	loopSwap *loop.SwapInfo) (*looprpc.SwapStatus, error) {

	var (
		state         looprpc.SwapState
		failureReason = looprpc.FailureReason_FAILURE_REASON_NONE
	)

	// Set our state var for non-failure states. If we get a failure, we
	// will update our failure reason. To remain backwards compatible with
	// previous versions where we squashed all failure reasons to a single
	// failure state, we set a failure reason for all our different failure
	// states, and set our failed state for all of them.
	switch loopSwap.State {
	case loopdb.StateInitiated:
		state = looprpc.SwapState_INITIATED

	case loopdb.StatePreimageRevealed:
		state = looprpc.SwapState_PREIMAGE_REVEALED

	case loopdb.StateHtlcPublished:
		state = looprpc.SwapState_HTLC_PUBLISHED

	case loopdb.StateInvoiceSettled:
		state = looprpc.SwapState_INVOICE_SETTLED

	case loopdb.StateSuccess:
		state = looprpc.SwapState_SUCCESS

	case loopdb.StateFailOffchainPayments:
		failureReason = looprpc.FailureReason_FAILURE_REASON_OFFCHAIN

	case loopdb.StateFailTimeout:
		failureReason = looprpc.FailureReason_FAILURE_REASON_TIMEOUT

	case loopdb.StateFailSweepTimeout:
		failureReason = looprpc.FailureReason_FAILURE_REASON_SWEEP_TIMEOUT

	case loopdb.StateFailInsufficientValue:
		failureReason = looprpc.FailureReason_FAILURE_REASON_INSUFFICIENT_VALUE

	case loopdb.StateFailTemporary:
		failureReason = looprpc.FailureReason_FAILURE_REASON_TEMPORARY

	case loopdb.StateFailIncorrectHtlcAmt:
		failureReason = looprpc.FailureReason_FAILURE_REASON_INCORRECT_AMOUNT

	case loopdb.StateFailAbandoned:
		failureReason = looprpc.FailureReason_FAILURE_REASON_ABANDONED

	case loopdb.StateFailInsufficientConfirmedBalance:
		failureReason = looprpc.FailureReason_FAILURE_REASON_INSUFFICIENT_CONFIRMED_BALANCE

	case loopdb.StateFailIncorrectHtlcAmtSwept:
		failureReason = looprpc.FailureReason_FAILURE_REASON_INCORRECT_HTLC_AMT_SWEPT

	default:
		return nil, fmt.Errorf("unknown swap state: %v", loopSwap.State)
	}

	// If we have a failure reason, we have a failure state, so should use
	// our catchall failed state.
	if failureReason != looprpc.FailureReason_FAILURE_REASON_NONE {
		state = looprpc.SwapState_FAILED
	}

	var swapType looprpc.SwapType
	staticLoopInState := looprpc.
		StaticAddressLoopInSwapState_UNKNOWN_STATIC_ADDRESS_SWAP_STATE
	var (
		htlcAddress      string
		htlcAddressP2TR  string
		htlcAddressP2WSH string
	)
	var outGoingChanSet []uint64
	var lastHop []byte
	var assetInfo *looprpc.AssetLoopOutInfo

	switch loopSwap.SwapType {
	case swap.TypeIn:
		swapType = looprpc.SwapType_LOOP_IN

		if loopSwap.HtlcAddressP2TR != nil {
			htlcAddressP2TR = loopSwap.HtlcAddressP2TR.EncodeAddress()
			htlcAddress = htlcAddressP2TR
		} else {
			htlcAddressP2WSH =
				loopSwap.HtlcAddressP2WSH.EncodeAddress()
			htlcAddress = htlcAddressP2WSH
		}

		if loopSwap.LastHop != nil {
			lastHop = loopSwap.LastHop[:]
		}

	case swap.TypeStaticAddressLoopIn:
		// Static loop-ins surface their precise FSM state through the
		// optional oneof and keep the reconstructed HTLC P2WSH address,
		// not the reusable static address.
		swapType = looprpc.SwapType_STATIC_LOOP_IN
		staticLoopInState = toClientStaticAddressLoopInState(
			loopSwap.StaticAddressLoopInState,
		)

		if loopSwap.HtlcAddressP2WSH == nil {
			return nil, errors.New(
				"missing static address loop-in P2WSH HTLC address",
			)
		}
		htlcAddressP2WSH = loopSwap.HtlcAddressP2WSH.EncodeAddress()
		htlcAddress = htlcAddressP2WSH

		if loopSwap.LastHop != nil {
			lastHop = loopSwap.LastHop[:]
		}

	case swap.TypeOut:
		swapType = looprpc.SwapType_LOOP_OUT
		if loopSwap.HtlcAddressP2WSH != nil {
			htlcAddressP2WSH = loopSwap.HtlcAddressP2WSH.EncodeAddress()
			htlcAddress = htlcAddressP2WSH
		} else {
			htlcAddressP2TR = loopSwap.HtlcAddressP2TR.EncodeAddress()
			htlcAddress = htlcAddressP2TR
		}

		outGoingChanSet = loopSwap.OutgoingChanSet

		if loopSwap.AssetSwapInfo != nil {
			var (
				// Default the asset name to "N/A" in case we
				// can't fetch it due to the asset client not
				// being set.
				assetName string = "N/A"
				err       error
			)
			if s.assetClient != nil {
				assetName, err = s.assetClient.GetAssetName(
					ctx, loopSwap.AssetSwapInfo.AssetId,
				)
				if err != nil {
					return nil, err
				}
			}

			assetInfo = &looprpc.AssetLoopOutInfo{
				AssetId: hex.EncodeToString(loopSwap.AssetSwapInfo.AssetId), // nolint:lll
				AssetCostOffchain: loopSwap.AssetSwapInfo.PrepayPaidAmt +
					loopSwap.AssetSwapInfo.SwapPaidAmt, // nolint:lll
				AssetName: assetName,
			}
		}

	default:
		return nil, errors.New("unknown swap type")
	}

	rpcSwap := &looprpc.SwapStatus{
		Amt:              int64(loopSwap.AmountRequested),
		Id:               loopSwap.SwapHash.String(),
		IdBytes:          loopSwap.SwapHash[:],
		State:            state,
		FailureReason:    failureReason,
		InitiationTime:   loopSwap.InitiationTime.UnixNano(),
		LastUpdateTime:   loopSwap.LastUpdate.UnixNano(),
		HtlcAddress:      htlcAddress,
		HtlcAddressP2Tr:  htlcAddressP2TR,
		HtlcAddressP2Wsh: htlcAddressP2WSH,
		Type:             swapType,
		CostServer:       int64(loopSwap.Cost.Server),
		CostOnchain:      int64(loopSwap.Cost.Onchain),
		CostOffchain:     int64(loopSwap.Cost.Offchain),
		Label:            loopSwap.Label,
		LastHop:          lastHop,
		OutgoingChanSet:  outGoingChanSet,
		AssetInfo:        assetInfo,
	}
	if swapType == looprpc.SwapType_STATIC_LOOP_IN {
		rpcSwap.StaticLoopInStateOptional =
			&looprpc.SwapStatus_StaticLoopInState{
				StaticLoopInState: staticLoopInState,
			}
	}

	return rpcSwap, nil
}

// Monitor will return a stream of swap updates for currently active swaps.
func (s *swapClientServer) Monitor(in *looprpc.MonitorRequest,
	server looprpc.SwapClient_MonitorServer) error {

	infof("Monitor request received")

	send := func(info loop.SwapInfo) error {
		rpcSwap, err := s.marshallSwap(server.Context(), &info)
		if err != nil {
			return err
		}

		return server.Send(rpcSwap)
	}

	// Start a notification queue for this subscriber.
	queue := queue.NewConcurrentQueue(20)
	queue.Start()
	ctx := server.Context()

	s.swapsLock.Lock()

	id := s.nextSubscriberID
	s.nextSubscriberID++
	s.subscribers[id] = queue.ChanIn()
	pendingSwaps, completedSwaps := s.monitorCachedSwaps()
	s.swapsLock.Unlock()

	err := s.appendStaticAddressLoopInMonitorSnapshot(
		ctx, &pendingSwaps, &completedSwaps,
	)
	if err != nil {
		s.swapsLock.Lock()
		delete(s.subscribers, id)
		s.swapsLock.Unlock()
		queue.Stop()

		return err
	}

	defer func() {
		s.swapsLock.Lock()
		delete(s.subscribers, id)
		s.swapsLock.Unlock()
		queue.Stop()
	}()

	// Sort completed swaps new to old.
	sort.Slice(completedSwaps, func(i, j int) bool {
		return completedSwaps[i].LastUpdate.After(
			completedSwaps[j].LastUpdate,
		)
	})

	// Discard all but top x latest.
	if len(completedSwaps) > completedSwapsCount {
		completedSwaps = completedSwaps[:completedSwapsCount]
	}

	// Concatenate both sets.
	filteredSwaps := append(pendingSwaps, completedSwaps...) // nolint: gocritic

	// Sort again, but this time old to new.
	sort.Slice(filteredSwaps, func(i, j int) bool {
		return filteredSwaps[i].LastUpdate.Before(
			filteredSwaps[j].LastUpdate,
		)
	})

	// Static-address loop-in updates can arrive from both the initial snapshot
	// and the live queue. Build a high-water mark from the snapshot so we can
	// suppress stale duplicate snapshot items without dropping newer live ones.
	staticSnapshotHighWater := staticAddressLoopInMonitorHighWater(
		filteredSwaps,
	)

	// Return swaps to caller.
	for _, swap := range filteredSwaps {
		if err := send(swap); err != nil {
			return err
		}
	}

	// As long as the client is connected, keep passing through swap
	// updates.
	for {
		select {
		case queueItem, ok := <-queue.ChanOut():
			if !ok {
				return nil
			}

			swap := queueItem.(loop.SwapInfo)
			if isInitialStaticAddressLoopInStale(
				staticSnapshotHighWater, swap,
			) {

				continue
			}

			if err := send(swap); err != nil {
				return err
			}

		// The client cancels the subscription.
		case <-server.Context().Done():
			return nil

		// The server is shutting down.
		case <-s.mainCtx.Done():
			return fmt.Errorf("server is shutting down")
		}
	}
}

// staticAddressLoopInMonitorHighWater records the latest snapshot item for each
// static-address loop-in swap hash.
func staticAddressLoopInMonitorHighWater(
	swaps []loop.SwapInfo) map[lntypes.Hash]staticAddressLoopInHighWater {

	highWater := make(map[lntypes.Hash]staticAddressLoopInHighWater)
	for _, swp := range swaps {
		if swp.SwapType != swap.TypeStaticAddressLoopIn {
			continue
		}

		current, ok := highWater[swp.SwapHash]
		if !ok || swp.StaticAddressLoopInUpdateID > current.updateID {
			highWater[swp.SwapHash] = staticAddressLoopInHighWater{
				updateID:    swp.StaticAddressLoopInUpdateID,
				staticState: swp.StaticAddressLoopInState,
			}
		}
	}

	return highWater
}

// staticAddressLoopInHighWater stores the most recent snapshot update id and
// state for one static-address loop-in swap. It uses the update id instead of
// the update time, since an update stored in local time before the times were
// stored in UTC can read back later than a newer update.
type staticAddressLoopInHighWater struct {
	updateID    int32
	staticState fsm.StateType
}

// isInitialStaticAddressLoopInStale reports whether a live static-address
// loop-in update is older than the snapshot copy already sent, or equal to it
// with the same static FSM state.
func isInitialStaticAddressLoopInStale(
	highWater map[lntypes.Hash]staticAddressLoopInHighWater,
	swp loop.SwapInfo) bool {

	if swp.SwapType != swap.TypeStaticAddressLoopIn {
		return false
	}
	current, ok := highWater[swp.SwapHash]
	if !ok {
		return false
	}

	if swp.StaticAddressLoopInUpdateID < current.updateID {
		return true
	}
	if swp.StaticAddressLoopInUpdateID > current.updateID {
		return false
	}

	// An update that is both in the initial DB snapshot and in the live
	// queue has the same id in both. Match the state too, so that only an
	// identical update is dropped.
	return swp.StaticAddressLoopInState == current.staticState
}

// monitorCachedSwaps returns the current in-memory swaps split into pending and
// completed slices for monitor snapshot construction.
func (s *swapClientServer) monitorCachedSwaps() ([]loop.SwapInfo,
	[]loop.SwapInfo) {

	var pendingSwaps, completedSwaps []loop.SwapInfo
	for _, swap := range s.swaps {
		if swap.State.Type() == loopdb.StateTypePending {
			pendingSwaps = append(pendingSwaps, swap)
		} else {
			completedSwaps = append(completedSwaps, swap)
		}
	}

	return pendingSwaps, completedSwaps
}

// appendStaticAddressLoopInMonitorSnapshot appends the current static-address
// loop-in swaps to the monitor snapshot.
func (s *swapClientServer) appendStaticAddressLoopInMonitorSnapshot(
	ctx context.Context, pendingSwaps, completedSwaps *[]loop.SwapInfo) error {

	staticSwaps, err := s.staticAddressLoopInSwapInfos(ctx)
	if err != nil {
		return err
	}
	for _, swap := range staticSwaps {
		if slices.Contains(
			loopin.FinalStates, swap.StaticAddressLoopInState,
		) {

			*completedSwaps = append(*completedSwaps, *swap)
		} else {
			*pendingSwaps = append(*pendingSwaps, *swap)
		}
	}

	return nil
}

// ListSwaps returns a list of all currently known swaps and their current
// status.
func (s *swapClientServer) ListSwaps(ctx context.Context,
	req *looprpc.ListSwapsRequest) (*looprpc.ListSwapsResponse, error) {

	var (
		rpcSwaps      = []*looprpc.SwapStatus{}
		swapInfos     = []*loop.SwapInfo{}
		maxSwaps      = int(req.MaxSwaps)
		nextStartTime = int64(0)
		canPage       = false
	)

	s.swapsLock.Lock()
	defer s.swapsLock.Unlock()

	// We can just use the server's in-memory cache as that contains the
	// most up-to-date state including temporary failures which aren't
	// persisted to disk. The swaps field is a map, that's why we need an
	// additional index.
	for _, swp := range s.swaps {
		// Filter the swap based on the provided filter.
		if !filterSwap(&swp, req.ListSwapFilter) {
			continue
		}

		swapInfos = append(swapInfos, &swp)
	}

	// Sort the swaps by initiation time in ascending order (oldest first).
	slices.SortFunc(swapInfos, func(a, b *loop.SwapInfo) int {
		return cmp.Compare(
			a.InitiationTime.UnixNano(),
			b.InitiationTime.UnixNano(),
		)
	})

	// Apply the maxSwaps limit if specified.
	if maxSwaps > 0 && len(swapInfos) > maxSwaps {
		canPage = true
		swapInfos = swapInfos[:maxSwaps]
	}

	// Marshal the filtered and limited swaps.
	for _, swp := range swapInfos {
		rpcSwap, err := s.marshallSwap(ctx, swp)
		if err != nil {
			return nil, err
		}
		rpcSwaps = append(rpcSwaps, rpcSwap)
	}

	// Set the next start time for pagination if needed.
	if canPage && len(rpcSwaps) > 0 {
		// Use the initiation time of the last swap plus 1 nanosecond.
		nextStartTime = rpcSwaps[len(rpcSwaps)-1].InitiationTime + 1
	}

	response := looprpc.ListSwapsResponse{
		Swaps:         rpcSwaps,
		NextStartTime: nextStartTime,
	}
	return &response, nil
}

// filterSwap filters the given swap based on the provided filter.
func filterSwap(swapInfo *loop.SwapInfo, filter *looprpc.ListSwapsFilter) bool {
	if filter == nil {
		return true
	}

	// If the swap type filter is set, we only return swaps that match the
	// filter.
	if filter.SwapType != looprpc.ListSwapsFilter_ANY {
		switch filter.SwapType {
		case looprpc.ListSwapsFilter_LOOP_IN:
			if swapInfo.SwapType != swap.TypeIn {
				return false
			}

		case looprpc.ListSwapsFilter_LOOP_OUT:
			if swapInfo.SwapType != swap.TypeOut {
				return false
			}
		}
	}

	// If the pending only filter is set, we only return pending swaps.
	if filter.PendingOnly && !swapInfo.State.IsPending() {
		return false
	}

	// If timestamp filters are set, only return swaps within the specified time range.
	if filter.StartTimestampNs > 0 &&
		swapInfo.InitiationTime.UnixNano() < filter.StartTimestampNs {

		return false
	}

	// If the swap is of type loop out and the outgoing channel filter is
	// set, we only return swaps that match the filter.
	if swapInfo.SwapType == swap.TypeOut && filter.OutgoingChanSet != nil {
		// First we sort both channel sets to make sure we can compare
		// them.
		slices.Sort(swapInfo.OutgoingChanSet)
		slices.Sort(filter.OutgoingChanSet)

		// Compare the outgoing channel set by using reflect.DeepEqual
		// which compares the underlying arrays.
		if !reflect.DeepEqual(swapInfo.OutgoingChanSet,
			filter.OutgoingChanSet) {

			return false
		}
	}

	// If the swap is of type loop in and the last hop filter is set, we
	// only return swaps that match the filter.
	if swapInfo.SwapType == swap.TypeIn && filter.LoopInLastHop != nil {
		// Compare the last hop by using reflect.DeepEqual which
		// compares the underlying arrays.
		if !reflect.DeepEqual(swapInfo.LastHop, filter.LoopInLastHop) {
			return false
		}
	}

	// If a label filter is set, we only return swaps that softly match the
	// filter.
	if filter.Label != "" {
		if !strings.Contains(swapInfo.Label, filter.Label) {
			return false
		}
	}

	// If we only want to return asset swaps, we only return swaps that have
	// an asset id set.
	if filter.AssetSwapOnly && swapInfo.AssetSwapInfo == nil {
		return false
	}

	return true
}

// SwapInfo returns all known details about a single swap.
func (s *swapClientServer) SwapInfo(ctx context.Context,
	req *looprpc.SwapInfoRequest) (*looprpc.SwapStatus, error) {

	swapHash, err := lntypes.MakeHash(req.Id)
	if err != nil {
		return nil, fmt.Errorf("error parsing swap hash: %v", err)
	}

	// Just return the server's in-memory cache here too as we also want to
	// return temporary failures to the client.
	s.swapsLock.Lock()
	swp, ok := s.swaps[swapHash]
	s.swapsLock.Unlock()
	if !ok {
		return nil, fmt.Errorf("swap with hash %s not found", req.Id)
	}

	return s.marshallSwap(ctx, &swp)
}

// AbandonSwap requests the server to abandon a swap with the given hash.
func (s *swapClientServer) AbandonSwap(ctx context.Context,
	req *looprpc.AbandonSwapRequest) (*looprpc.AbandonSwapResponse,
	error) {

	if !req.IKnowWhatIAmDoing {
		return nil, fmt.Errorf("please read the AbandonSwap API " +
			"documentation")
	}

	swapHash, err := lntypes.MakeHash(req.Id)
	if err != nil {
		return nil, fmt.Errorf("error parsing swap hash: %v", err)
	}

	s.swapsLock.Lock()
	swap, ok := s.swaps[swapHash]
	s.swapsLock.Unlock()
	if !ok {
		return nil, fmt.Errorf("swap with hash %s not found", req.Id)
	}

	if swap.SwapType.IsOut() {
		return nil, fmt.Errorf("abandoning loop out swaps is not " +
			"supported yet")
	}

	// If the swap is in a final state, we cannot abandon it.
	if swap.State.IsFinal() {
		return nil, fmt.Errorf("cannot abandon swap in final state, "+
			"state = %s, hash = %s", swap.State.String(), swapHash)
	}

	err = s.impl.AbandonSwap(ctx, &loop.AbandonSwapRequest{
		SwapHash: swapHash,
	})
	if err != nil {
		return nil, fmt.Errorf("error abandoning swap: %v", err)
	}

	return &looprpc.AbandonSwapResponse{}, nil
}

// LoopOutTerms returns the terms that the server enforces for loop out swaps.
func (s *swapClientServer) LoopOutTerms(ctx context.Context,
	_ *looprpc.TermsRequest) (*looprpc.OutTermsResponse, error) {

	infof("Loop out terms request received")

	terms, err := s.impl.LoopOutTerms(ctx, defaultLoopdInitiator)
	if err != nil {
		errorf("Terms request: %v", err)
		return nil, err
	}

	return &looprpc.OutTermsResponse{
		MinSwapAmount: int64(terms.MinSwapAmount),
		MaxSwapAmount: int64(terms.MaxSwapAmount),
		MinCltvDelta:  terms.MinCltvDelta,
		MaxCltvDelta:  terms.MaxCltvDelta,
	}, nil
}

// LoopOutQuote returns a quote for a loop out swap with the provided
// parameters.
func (s *swapClientServer) LoopOutQuote(ctx context.Context,
	req *looprpc.QuoteRequest) (*looprpc.OutQuoteResponse, error) {

	confTarget, err := validateConfTarget(
		req.ConfTarget, loop.DefaultSweepConfTarget,
	)
	if err != nil {
		return nil, err
	}

	publicactionDeadline := getPublicationDeadline(
		req.SwapPublicationDeadline,
	)

	loopOutQuoteReq := &loop.LoopOutQuoteRequest{
		Amount:                  btcutil.Amount(req.Amt),
		SweepConfTarget:         confTarget,
		SwapPublicationDeadline: publicactionDeadline,
		Initiator:               defaultLoopdInitiator,
	}

	if req.AssetInfo != nil {
		if req.AssetInfo.AssetId == nil ||
			req.AssetInfo.AssetEdgeNode == nil {

			return nil, fmt.Errorf(
				"asset id and edge node must both be set")
		}
		loopOutQuoteReq.AssetRFQRequest = &loop.AssetRFQRequest{
			AssetId:            req.AssetInfo.AssetId,
			AssetEdgeNode:      req.AssetInfo.AssetEdgeNode,
			Expiry:             req.AssetInfo.Expiry,
			MaxLimitMultiplier: req.AssetInfo.MaxLimitMultiplier,
		}
	}

	quote, err := s.impl.LoopOutQuote(ctx, loopOutQuoteReq)
	if err != nil {
		return nil, err
	}

	response := &looprpc.OutQuoteResponse{
		HtlcSweepFeeSat: int64(quote.MinerFee),
		PrepayAmtSat:    int64(quote.PrepayAmount),
		SwapFeeSat:      int64(quote.SwapFee),
		SwapPaymentDest: quote.SwapPaymentDest[:],
		ConfTarget:      confTarget,
	}

	if quote.LoopOutRfq != nil {
		response.AssetRfqInfo = &looprpc.AssetRfqInfo{
			PrepayRfqId:       quote.LoopOutRfq.PrepayRfqId,
			MaxPrepayAssetAmt: quote.LoopOutRfq.MaxPrepayAssetAmt,
			PrepayAssetRate: marshalFixedPoint(
				quote.LoopOutRfq.PrepayAssetRate,
			),
			SwapRfqId:       quote.LoopOutRfq.SwapRfqId,
			MaxSwapAssetAmt: quote.LoopOutRfq.MaxSwapAssetAmt,
			SwapAssetRate: marshalFixedPoint(
				quote.LoopOutRfq.SwapAssetRate,
			),
			AssetName: quote.LoopOutRfq.AssetName,
		}
	}

	return response, nil
}

// GetLoopInTerms returns the terms that the server enforces for swaps.
func (s *swapClientServer) GetLoopInTerms(ctx context.Context,
	_ *looprpc.TermsRequest) (*looprpc.InTermsResponse, error) {

	infof("Loop in terms request received")

	terms, err := s.impl.LoopInTerms(ctx, defaultLoopdInitiator)
	if err != nil {
		errorf("Terms request: %v", err)
		return nil, err
	}

	return &looprpc.InTermsResponse{
		MinSwapAmount: int64(terms.MinSwapAmount),
		MaxSwapAmount: int64(terms.MaxSwapAmount),
	}, nil
}

// GetLoopInQuote returns a quote for a swap with the provided parameters.
func (s *swapClientServer) GetLoopInQuote(ctx context.Context,
	req *looprpc.QuoteRequest) (*looprpc.InQuoteResponse, error) {

	infof("Loop in quote request received")

	var (
		selectedAmount     = btcutil.Amount(req.Amt)
		selectedDeposits   []*deposit.Deposit
		autoSelectDeposits = req.AutoSelectDeposits
		currentHeight      uint32
		err                error
	)

	htlcConfTarget, err := validateLoopInRequest(
		req.ConfTarget, req.ExternalHtlc,
		uint32(len(req.DepositOutpoints)), selectedAmount,
		autoSelectDeposits,
	)
	if err != nil {
		return nil, err
	}

	// The fast flag is only available for static loop in quote requests.
	if req.Fast {
		if !autoSelectDeposits && len(req.DepositOutpoints) == 0 {
			return nil, fmt.Errorf("fast flag is only " +
				"available for static address requests")
		}
	}

	// Both static address quote paths require fresh deposit information,
	// address parameters and the current block height.
	if autoSelectDeposits || len(req.DepositOutpoints) > 0 {
		err = s.depositManager.EnsureDepositsFresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("unable to refresh deposits: %w",
				err)
		}

		info, err := s.lnd.Client.GetInfo(ctx)
		if err != nil {
			return nil, fmt.Errorf("unable to get lnd info: %w",
				err)
		}
		currentHeight = info.BlockHeight
	}

	// If deposits should be automatically selected, we do so and count the
	// number of deposits to quote for.
	numDeposits := 0
	if autoSelectDeposits {
		deposits, err := s.depositManager.GetActiveDepositsInState(
			deposit.Deposited,
		)
		if err != nil {
			return nil, fmt.Errorf("unable to retrieve all "+
				"deposits: %w", err)
		}

		selectedDeposits, err = loopin.SelectDeposits(
			selectedAmount, deposits, currentHeight,
		)
		if err != nil {
			return nil, fmt.Errorf("unable to select deposits: %w",
				err)
		}

	} else if len(req.DepositOutpoints) > 0 {
		var ok bool
		selectedDeposits, ok = s.depositManager.AllStringOutpointsActiveDeposits(
			req.DepositOutpoints, deposit.Deposited,
		)
		if !ok {
			return nil, s.unavailableDepositError(
				req.DepositOutpoints,
			)
		}
		if err := loopin.ValidateDepositsSwappable(
			selectedDeposits, currentHeight,
		); err != nil {
			return nil, err
		}
	}

	if len(selectedDeposits) > 0 {
		numDeposits = len(selectedDeposits)
		selectedAmount, err = loopin.DepositSwapAmount(
			selectedDeposits, selectedAmount, req.Fast,
		)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	var (
		routeHints [][]zpay32.HopHint
		lastHop    *route.Vertex
	)

	if req.LoopInLastHop != nil {
		lastHopVertex, err := route.NewVertexFromBytes(
			req.LoopInLastHop,
		)
		if err != nil {
			return nil, err
		}
		lastHop = &lastHopVertex
	}

	if len(req.LoopInRouteHints) != 0 {
		routeHints, err = unmarshallRouteHints(req.LoopInRouteHints)
		if err != nil {
			return nil, err
		}
	}

	quote, err := s.loopInQuoter.LoopInQuote(
		ctx, &loop.LoopInQuoteRequest{
			Amount:         selectedAmount,
			HtlcConfTarget: htlcConfTarget,
			ExternalHtlc:   req.ExternalHtlc,
			LastHop:        lastHop,
			RouteHints:     routeHints,
			Private:        req.Private,
			Initiator:      defaultLoopdInitiator,
			NumDeposits:    uint32(numDeposits),
			Fast:           req.Fast,
		})
	if err != nil {
		return nil, err
	}

	return &looprpc.InQuoteResponse{
		HtlcPublishFeeSat: int64(quote.MinerFee),
		SwapFeeSat:        int64(quote.SwapFee),
		ConfTarget:        htlcConfTarget,
		QuotedAmt:         int64(selectedAmount),
	}, nil
}

// unmarshallRouteHints unmarshalls a list of route hints.
func unmarshallRouteHints(rpcRouteHints []*swapserverrpc.RouteHint) (
	[][]zpay32.HopHint, error) {

	routeHints := make([][]zpay32.HopHint, 0, len(rpcRouteHints))
	for routeIndex, rpcRouteHint := range rpcRouteHints {
		if rpcRouteHint == nil {
			return nil, fmt.Errorf("route hint %d is nil", routeIndex)
		}

		// An empty route would be encoded as an empty BOLT 11 r field,
		// which zpay32 rejects when decoding the invoice.
		if len(rpcRouteHint.HopHints) == 0 {
			return nil, fmt.Errorf(
				"route hint %d has no hop hints", routeIndex,
			)
		}

		routeHint := make(
			[]zpay32.HopHint, 0, len(rpcRouteHint.HopHints),
		)
		for hopIndex, rpcHint := range rpcRouteHint.HopHints {
			hint, err := unmarshallHopHint(rpcHint)
			if err != nil {
				return nil, fmt.Errorf("invalid hop hint %d in route "+
					"hint %d: %w", hopIndex, routeIndex, err)
			}

			routeHint = append(routeHint, hint)
		}
		routeHints = append(routeHints, routeHint)
	}

	return routeHints, nil
}

// unmarshallHopHint unmarshalls a single hop hint.
func unmarshallHopHint(rpcHint *swapserverrpc.HopHint) (zpay32.HopHint, error) {
	if rpcHint == nil {
		return zpay32.HopHint{}, fmt.Errorf("hop hint is nil")
	}
	if rpcHint.ChanId == 0 {
		return zpay32.HopHint{}, fmt.Errorf("channel ID is zero")
	}
	if rpcHint.CltvExpiryDelta > math.MaxUint16 {
		return zpay32.HopHint{}, fmt.Errorf(
			"CLTV expiry delta exceeds %d", uint32(math.MaxUint16),
		)
	}

	pubBytes, err := hex.DecodeString(rpcHint.NodeId)
	if err != nil {
		return zpay32.HopHint{}, err
	}

	pubkey, err := btcec.ParsePubKey(pubBytes)
	if err != nil {
		return zpay32.HopHint{}, err
	}

	return zpay32.HopHint{
		NodeID:                    pubkey,
		ChannelID:                 rpcHint.ChanId,
		FeeBaseMSat:               rpcHint.FeeBaseMsat,
		FeeProportionalMillionths: rpcHint.FeeProportionalMillionths,
		CLTVExpiryDelta:           uint16(rpcHint.CltvExpiryDelta),
	}, nil
}

// Probe requests the server to probe the client's node to test inbound
// liquidity.
func (s *swapClientServer) Probe(ctx context.Context,
	req *looprpc.ProbeRequest) (*looprpc.ProbeResponse, error) {

	infof("Probe request received")

	var lastHop *route.Vertex
	if req.LastHop != nil {
		lastHopVertex, err := route.NewVertexFromBytes(req.LastHop)
		if err != nil {
			return nil, err
		}

		lastHop = &lastHopVertex
	}

	routeHints, err := unmarshallRouteHints(req.RouteHints)
	if err != nil {
		return nil, err
	}

	err = s.impl.Probe(ctx, &loop.ProbeRequest{
		Amount:     btcutil.Amount(req.Amt),
		LastHop:    lastHop,
		RouteHints: routeHints,
	})
	if err != nil {
		return nil, err
	}

	return &looprpc.ProbeResponse{}, nil
}

func (s *swapClientServer) LoopIn(ctx context.Context,
	in *looprpc.LoopInRequest) (*looprpc.SwapResponse, error) {

	infof("Loop in request received")

	selectDeposits := false
	numDeposits := uint32(0)
	htlcConfTarget, err := validateLoopInRequest(
		in.HtlcConfTarget, in.ExternalHtlc, numDeposits,
		btcutil.Amount(in.Amt), selectDeposits,
	)
	if err != nil {
		return nil, err
	}

	// Check that the label is valid.
	if err := labels.Validate(in.Label); err != nil {
		return nil, err
	}

	routeHints, err := unmarshallRouteHints(in.RouteHints)
	if err != nil {
		return nil, err
	}

	req := &loop.LoopInRequest{
		Amount:         btcutil.Amount(in.Amt),
		MaxMinerFee:    btcutil.Amount(in.MaxMinerFee),
		MaxSwapFee:     btcutil.Amount(in.MaxSwapFee),
		HtlcConfTarget: htlcConfTarget,
		ExternalHtlc:   in.ExternalHtlc,
		Label:          in.Label,
		Initiator:      in.Initiator,
		Private:        in.Private,
		RouteHints:     routeHints,
	}
	if in.LastHop != nil {
		lastHop, err := route.NewVertexFromBytes(in.LastHop)
		if err != nil {
			return nil, err
		}
		req.LastHop = &lastHop
	}
	swapInfo, err := s.impl.LoopIn(ctx, req)
	if err != nil {
		errorf("Loop in: %v", err)
		return nil, err
	}

	response := &looprpc.SwapResponse{
		Id:            swapInfo.SwapHash.String(),
		IdBytes:       swapInfo.SwapHash[:],
		ServerMessage: swapInfo.ServerMessage,
	}

	if loopdb.CurrentProtocolVersion() < loopdb.ProtocolVersionHtlcV3 {
		p2wshAddr := swapInfo.HtlcAddressP2WSH.String()
		response.HtlcAddress = p2wshAddr //nolint:staticcheck
		response.HtlcAddressP2Wsh = p2wshAddr
	} else {
		p2trAddr := swapInfo.HtlcAddressP2TR.String()
		response.HtlcAddress = p2trAddr //nolint:staticcheck
		response.HtlcAddressP2Tr = p2trAddr
	}

	return response, nil
}

// GetL402Tokens returns all tokens that are contained in the L402 token store.
func (s *swapClientServer) GetL402Tokens(ctx context.Context,
	_ *looprpc.TokensRequest) (*looprpc.TokensResponse, error) {

	infof("Get L402 tokens request received")

	tokens, err := s.impl.L402Store.AllTokens()
	if err != nil {
		return nil, err
	}

	rpcTokens := make([]*looprpc.L402Token, len(tokens))
	idx := 0
	for key, token := range tokens {
		macBytes, err := token.BaseMacaroon().MarshalBinary()
		if err != nil {
			return nil, err
		}

		id, err := l402.DecodeIdentifier(
			bytes.NewReader(token.BaseMacaroon().Id()),
		)
		if err != nil {
			return nil, err
		}
		rpcTokens[idx] = &looprpc.L402Token{
			BaseMacaroon:       macBytes,
			PaymentHash:        token.PaymentHash[:],
			PaymentPreimage:    token.Preimage[:],
			AmountPaidMsat:     int64(token.AmountPaid),
			RoutingFeePaidMsat: int64(token.RoutingFeePaid),
			TimeCreated:        token.TimeCreated.Unix(),
			Expired:            !token.IsValid(),
			StorageName:        key,
			Id: hex.EncodeToString(
				id.TokenID[:],
			),
		}
		idx++
	}

	return &looprpc.TokensResponse{Tokens: rpcTokens}, nil
}

// GetLsatTokens returns all tokens that are contained in the L402 token store.
//
// Deprecated: use GetL402Tokens.
// This API is provided to maintain backward compatibility with gRPC clients
// (e.g. `loop listauth`, Terminal Web, RTL).
// Type LsatToken used by GetLsatTokens in the past was renamed to L402Token,
// but this does not affect binary encoding, so we can use type L402Token here.
func (s *swapClientServer) GetLsatTokens(ctx context.Context,
	req *looprpc.TokensRequest) (*looprpc.TokensResponse, error) {

	warnf("Received deprecated call GetLsatTokens. Please update the " +
		"client software. Calling GetL402Tokens now.")

	return s.GetL402Tokens(ctx, req)
}

// FetchL402Token fetches a L402 Token from the server. This is required to
// listen for server notifications such as reservations. If a token is already
// in the local L402, nothing will happen.
func (s *swapClientServer) FetchL402Token(ctx context.Context,
	_ *looprpc.FetchL402TokenRequest) (*looprpc.FetchL402TokenResponse,
	error) {

	err := s.impl.Server.FetchL402(ctx)
	if err != nil {
		return nil, err
	}

	return &looprpc.FetchL402TokenResponse{}, nil
}

// GetInfo returns basic information about the loop daemon and details to swaps
// from the swap store.
func (s *swapClientServer) GetInfo(ctx context.Context,
	_ *looprpc.GetInfoRequest) (*looprpc.GetInfoResponse, error) {

	// Fetch loop-outs from the loop db.
	outSwaps, err := s.impl.Store.FetchLoopOutSwaps(ctx)
	if err != nil {
		return nil, err
	}

	// Collect loop-out stats.
	loopOutStats := &looprpc.LoopStats{}
	for _, out := range outSwaps {
		switch out.State().State.Type() {
		case loopdb.StateTypeSuccess:
			loopOutStats.SuccessCount++
			loopOutStats.SumSucceededAmt += int64(
				out.Contract.AmountRequested,
			)

		case loopdb.StateTypePending:
			loopOutStats.PendingCount++
			loopOutStats.SumPendingAmt += int64(
				out.Contract.AmountRequested,
			)

		case loopdb.StateTypeFail:
			loopOutStats.FailCount++
		}
	}

	// Fetch loop-ins from the loop db.
	inSwaps, err := s.impl.Store.FetchLoopInSwaps(ctx)
	if err != nil {
		return nil, err
	}

	// Collect loop-in stats.
	loopInStats := &looprpc.LoopStats{}
	for _, in := range inSwaps {
		switch in.State().State.Type() {
		case loopdb.StateTypeSuccess:
			loopInStats.SuccessCount++
			loopInStats.SumSucceededAmt += int64(
				in.Contract.AmountRequested,
			)

		case loopdb.StateTypePending:
			loopInStats.PendingCount++
			loopInStats.SumPendingAmt += int64(
				in.Contract.AmountRequested,
			)

		case loopdb.StateTypeFail:
			loopInStats.FailCount++
		}
	}

	commitHash := loop.CommitHash
	if loop.Dirty != "" {
		// If the build was dirty, we add a "-dirty" suffix to the
		// commit hash.
		commitHash += "-" + loop.Dirty
	}

	return &looprpc.GetInfoResponse{
		Version:      loop.Version(),
		CommitHash:   commitHash,
		Network:      s.config.Network,
		RpcListen:    s.config.RPCListen,
		RestListen:   s.config.RESTListen,
		MacaroonPath: s.config.MacaroonPath,
		TlsCertPath:  s.config.TLSCertPath,
		LoopOutStats: loopOutStats,
		LoopInStats:  loopInStats,
	}, nil
}

// StopDaemon triggers a graceful shutdown of the daemon process.
func (s *swapClientServer) StopDaemon(ctx context.Context,
	_ *looprpc.StopDaemonRequest) (*looprpc.StopDaemonResponse, error) {

	// Ensure we have a shutdown handler to invoke.
	if s.stopDaemon == nil {
		return nil, status.Error(codes.Unimplemented,
			"stop daemon not supported")
	}

	// Initiate the shutdown sequence.
	s.stopDaemon()

	return &looprpc.StopDaemonResponse{}, nil
}

// SweepHtlc spends a Loop HTLC output using the success path and a known
// preimage.
func (s *swapClientServer) SweepHtlc(ctx context.Context,
	req *looprpc.SweepHtlcRequest) (*looprpc.SweepHtlcResponse, error) {

	return sweepHtlc(
		ctx, req, s.lnd.ChainParams, s.impl.Store,
		s.lnd.ChainNotifier, s.lnd.WalletKit, s.lnd.Signer,
		s.lnd.Signer, s.impl.MuSig2SignSweep,
	)
}

// GetLiquidityParams gets our current liquidity manager's parameters.
func (s *swapClientServer) GetLiquidityParams(ctx context.Context,
	_ *looprpc.GetLiquidityParamsRequest) (*looprpc.LiquidityParameters,
	error) {

	// Report the saved parameters while loopd has not restored them yet.
	saved, err := s.liquidityMgr.PendingParameters(ctx)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		return saved, nil
	}

	cfg := s.liquidityMgr.GetParameters()

	rpcCfg, err := liquidity.ParametersToRpc(cfg)
	if err != nil {
		return nil, err
	}

	return rpcCfg, nil
}

// SetLiquidityParams attempts to set our current liquidity manager's
// parameters.
func (s *swapClientServer) SetLiquidityParams(ctx context.Context,
	in *looprpc.SetLiquidityParamsRequest) (*looprpc.SetLiquidityParamsResponse,
	error) {

	enableExperimental := s.config != nil && s.config.EnableExperimental
	params := in.GetParameters()
	if params.GetLoopInSource() ==
		looprpc.LoopInSource_LOOP_IN_SOURCE_STATIC_ADDRESS &&
		!enableExperimental {

		return nil, status.Error(
			codes.FailedPrecondition,
			liquidity.ErrStaticAddressAutoloopExperimental.Error(),
		)
	}

	err := s.liquidityMgr.SetParameters(ctx, in.Parameters)
	if err != nil {
		return nil, err
	}

	return &looprpc.SetLiquidityParamsResponse{}, nil
}

// suggestedLoopOutToRPC converts a loop out that the liquidity manager
// suggests to the request that SuggestSwaps returns.
func suggestedLoopOutToRPC(out loop.OutRequest) *looprpc.LoopOutRequest {
	return &looprpc.LoopOutRequest{
		Amt:                 int64(out.Amount),
		OutgoingChanSet:     out.OutgoingChanSet,
		MaxSwapFee:          int64(out.MaxSwapFee),
		MaxMinerFee:         int64(out.MaxMinerFee),
		MaxPrepayAmt:        int64(out.MaxPrepayAmount),
		MaxSwapRoutingFee:   int64(out.MaxSwapRoutingFee),
		MaxPrepayRoutingFee: int64(out.MaxPrepayRoutingFee),
		SweepConfTarget:     out.SweepConfTarget,
		HtlcConfirmations:   out.HtlcConfirmations,
	}
}

// SuggestSwaps provides a list of suggested swaps based on lnd's current
// channel balances and rules set by the liquidity manager.
func (s *swapClientServer) SuggestSwaps(ctx context.Context,
	_ *looprpc.SuggestSwapsRequest) (*looprpc.SuggestSwapsResponse, error) {

	suggestions, err := s.liquidityMgr.SuggestSwaps(ctx)
	switch err {
	case liquidity.ErrNoRules:
		return nil, status.Error(codes.FailedPrecondition, err.Error())

	case nil:

	default:
		return nil, err
	}

	resp := &looprpc.SuggestSwapsResponse{
		LoopOut: make(
			[]*looprpc.LoopOutRequest, len(suggestions.OutSwaps),
		),
		LoopIn: make(
			[]*looprpc.LoopInRequest, len(suggestions.InSwaps),
		),
		StaticLoopIn: make(
			[]*looprpc.StaticAddressLoopInRequest,
			len(suggestions.StaticInSwaps),
		),
	}

	for i, swap := range suggestions.OutSwaps {
		resp.LoopOut[i] = suggestedLoopOutToRPC(swap)
	}

	for i, swap := range suggestions.InSwaps {
		loopIn := &looprpc.LoopInRequest{
			Amt:            int64(swap.Amount),
			MaxSwapFee:     int64(swap.MaxSwapFee),
			MaxMinerFee:    int64(swap.MaxMinerFee),
			HtlcConfTarget: swap.HtlcConfTarget,
		}

		if swap.LastHop != nil {
			loopIn.LastHop = swap.LastHop[:]
		}

		resp.LoopIn[i] = loopIn
	}

	for i, swap := range suggestions.StaticInSwaps {
		request := &looprpc.StaticAddressLoopInRequest{
			Outpoints:             swap.DepositOutpoints,
			MaxSwapFeeSatoshis:    int64(swap.MaxSwapFee),
			Label:                 swap.Label,
			Initiator:             swap.Initiator,
			PaymentTimeoutSeconds: swap.PaymentTimeoutSeconds,
			Amount:                int64(swap.SelectedAmount),
			Fast:                  swap.Fast,
		}

		if swap.LastHop != nil {
			request.LastHop = swap.LastHop[:]
		}

		resp.StaticLoopIn[i] = request
	}

	for id, reason := range suggestions.DisqualifiedChans {
		autoloopReason, err := rpcAutoloopReason(reason)
		if err != nil {
			return nil, err
		}

		exclChan := &looprpc.Disqualified{
			Reason:    autoloopReason,
			ChannelId: id.ToUint64(),
		}

		resp.Disqualified = append(resp.Disqualified, exclChan)
	}

	for pubkey, reason := range suggestions.DisqualifiedPeers {
		autoloopReason, err := rpcAutoloopReason(reason)
		if err != nil {
			return nil, err
		}

		clonedPubkey := route.Vertex{}
		copy(clonedPubkey[:], pubkey[:])

		exclChan := &looprpc.Disqualified{
			Reason: autoloopReason,
			Pubkey: clonedPubkey[:],
		}

		resp.Disqualified = append(resp.Disqualified, exclChan)
	}

	resp.EasyAutoloopReason, err = rpcAutoloopReason(
		suggestions.EasyAutoloopReason,
	)
	if err != nil {
		return nil, err
	}

	return resp, nil
}

// ListReservations lists all existing reservations the client has ever made.
func (s *swapClientServer) ListReservations(ctx context.Context,
	_ *looprpc.ListReservationsRequest) (
	*looprpc.ListReservationsResponse, error) {

	if s.reservationManager == nil {
		return nil, status.Error(codes.Unimplemented,
			"Restart loop with --experimental")
	}
	reservations, err := s.reservationManager.GetReservations(
		ctx,
	)
	if err != nil {
		return nil, err
	}

	return &looprpc.ListReservationsResponse{
		Reservations: ToClientReservations(
			reservations,
		),
	}, nil
}

// InstantOut initiates an instant out swap.
func (s *swapClientServer) InstantOut(ctx context.Context,
	req *looprpc.InstantOutRequest) (*looprpc.InstantOutResponse,
	error) {

	if s.instantOutManager == nil {
		return nil, status.Error(codes.Unimplemented,
			"Restart loop with --experimental")
	}
	if req.GetMaxSwapFee() == nil {
		return nil, status.Error(codes.InvalidArgument,
			"maximum swap fee must be specified")
	}

	reservationIds := make([]reservation.ID, len(req.ReservationIds))
	for i, id := range req.ReservationIds {
		if len(id) != reservation.IdLength {
			return nil, fmt.Errorf("invalid reservation id: "+
				"expected %v bytes, got %d",
				reservation.IdLength, len(id))
		}

		var resId reservation.ID
		copy(resId[:], id)

		reservationIds[i] = resId
	}

	instantOutFsm, err := s.instantOutManager.NewInstantOut(
		ctx, reservationIds, req.DestAddr,
		btcutil.Amount(req.GetMaxSwapFeeSat()),
	)
	if err != nil {
		return nil, err
	}

	res := &looprpc.InstantOutResponse{
		InstantOutHash: instantOutFsm.InstantOut.SwapHash[:],
		State:          string(instantOutFsm.InstantOut.State),
	}

	if instantOutFsm.InstantOut.SweepTxHash != nil {
		res.SweepTxId = instantOutFsm.InstantOut.SweepTxHash.String()
	}

	return res, nil
}

// InstantOutQuote returns a quote for an instant out swap with the provided
// parameters.
func (s *swapClientServer) InstantOutQuote(ctx context.Context,
	req *looprpc.InstantOutQuoteRequest) (
	*looprpc.InstantOutQuoteResponse, error) {

	if s.instantOutManager == nil {
		return nil, status.Error(codes.Unimplemented,
			"Restart loop with --experimental")
	}

	quote, err := s.instantOutManager.GetInstantOutQuote(
		ctx, btcutil.Amount(req.Amt), req.ReservationIds,
	)
	if err != nil {
		return nil, err
	}

	return &looprpc.InstantOutQuoteResponse{
		ServiceFeeSat: int64(quote.ServiceFee),
		SweepFeeSat:   int64(quote.OnChainFee),
	}, nil
}

// ListInstantOuts returns a list of all currently known instant out swaps and
// their current status.
func (s *swapClientServer) ListInstantOuts(ctx context.Context,
	_ *looprpc.ListInstantOutsRequest) (
	*looprpc.ListInstantOutsResponse, error) {

	if s.instantOutManager == nil {
		return nil, status.Error(codes.Unimplemented,
			"Restart loop with --experimental")
	}

	instantOuts, err := s.instantOutManager.ListInstantOuts(ctx)
	if err != nil {
		return nil, err
	}

	rpcSwaps := make([]*looprpc.InstantOut, 0, len(instantOuts))
	for _, instantOut := range instantOuts {
		rpcSwaps = append(rpcSwaps, rpcInstantOut(instantOut))
	}

	return &looprpc.ListInstantOutsResponse{
		Swaps: rpcSwaps,
	}, nil
}

func rpcInstantOut(instantOut *instantout.InstantOut) *looprpc.InstantOut {
	var sweepTxId string
	if instantOut.SweepTxHash != nil {
		sweepTxId = instantOut.SweepTxHash.String()
	}

	reservations := make([][]byte, len(instantOut.Reservations))
	for i, res := range instantOut.Reservations {
		reservations[i] = res.ID[:]
	}

	return &looprpc.InstantOut{
		SwapHash:       instantOut.SwapHash[:],
		State:          string(instantOut.State),
		Amount:         uint64(instantOut.Value),
		SweepTxId:      sweepTxId,
		ReservationIds: reservations,
	}
}

// NewStaticAddress creates a fresh static receive address without funding it.
// Its label is local operator metadata and is validated before address creation.
func (s *swapClientServer) NewStaticAddress(ctx context.Context,
	req *looprpc.NewStaticAddressRequest) (
	*looprpc.NewStaticAddressResponse, error) {

	label := req.GetLabel()
	if err := labels.Validate(label); err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid static address label: %v", err)
	}

	staticAddress, expiry, err := s.staticAddressManager.NewAddress(
		ctx, label,
	)
	if err != nil {
		return nil, err
	}

	return &looprpc.NewStaticAddressResponse{
		Address: staticAddress.String(),
		Expiry:  uint32(expiry),
		Label:   label,
	}, nil
}

// UpdateStaticAddressLabel updates the local label for a static address so
// operators can rename it without changing the address script or contacting the
// Loop server.
func (s *swapClientServer) UpdateStaticAddressLabel(ctx context.Context,
	req *looprpc.UpdateStaticAddressLabelRequest) (
	*looprpc.UpdateStaticAddressLabelResponse, error) {

	label := req.GetLabel()
	if err := labels.Validate(label); err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid static address label: %v", err)
	}

	staticAddress, err := btcaddr.DecodeAddress(
		req.GetStaticAddress(), s.lnd.ChainParams,
	)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"decode static address: %v", err)
	}

	// DecodeAddress accepts SegWit addresses with any known network prefix,
	// and the script lookup below drops that prefix. Reject other networks
	// so a mainnet address can't relabel a testnet record, or vice versa.
	if !staticAddress.IsForNet(s.lnd.ChainParams) {
		return nil, status.Errorf(codes.InvalidArgument,
			"static address %v is not for network %v",
			req.GetStaticAddress(), s.lnd.ChainParams.Name)
	}

	pkScript, err := txscript.PayToAddrScript(staticAddress)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"static address pkScript: %v", err)
	}

	err = s.staticAddressManager.UpdateStaticAddressLabel(
		ctx, pkScript, label,
	)
	if errors.Is(err, address.ErrStaticAddressNotFound) {
		return nil, status.Errorf(codes.NotFound, "static address %v "+
			"not found", staticAddress)
	}
	if err != nil {
		return nil, fmt.Errorf("update static address label: %w", err)
	}

	return &looprpc.UpdateStaticAddressLabelResponse{
		StaticAddress: staticAddress.String(),
		Label:         label,
	}, nil
}

// ListUnspentDeposits returns a list of utxos behind the static address.
func (s *swapClientServer) ListUnspentDeposits(ctx context.Context,
	req *looprpc.ListUnspentDepositsRequest) (
	*looprpc.ListUnspentDepositsResponse, error) {

	// Refresh before taking the response snapshot so an output that vanished
	// during reconciliation cannot be returned from an older wallet read.
	if err := s.depositManager.EnsureDepositsFresh(ctx); err != nil {
		return nil, err
	}

	// List all unspent utxos the wallet sees, regardless of the number of
	// confirmations.
	utxos, err := s.staticAddressManager.ListUnspent(
		ctx, req.MinConfs, req.MaxConfs,
	)
	if err != nil {
		return nil, err
	}

	// Historical DB records can remain Deposited after their live FSM is
	// removed. Only current active deposits are eligible for this listing.
	deposits, err := s.depositManager.GetActiveDepositsInState(deposit.Deposited)
	if err != nil {
		return nil, err
	}
	isUnspent := make(map[wire.OutPoint]struct{}, len(deposits))
	for _, d := range deposits {
		if d != nil {
			isUnspent[d.OutPoint] = struct{}{}
		}
	}

	// Prepare the list of unspent deposits for the rpc response.
	var respUtxos []*looprpc.Utxo
	for _, u := range utxos {
		if _, ok := isUnspent[u.OutPoint]; !ok {
			continue
		}

		params := s.staticAddressManager.GetParameters(u.PkScript)
		if params == nil {
			return nil, fmt.Errorf("missing static address "+
				"parameters for %v (pkScript=%x)",
				u.OutPoint, u.PkScript)
		}

		chainParams, err := s.network.ChainParams()
		if err != nil {
			return nil, err
		}
		staticAddress, err := address.GetTaprootAddressFromScript(
			params.PkScript, chainParams,
		)
		if err != nil {
			return nil, err
		}

		utxo := &looprpc.Utxo{
			StaticAddress: staticAddress.String(),
			AmountSat:     int64(u.Value),
			Confirmations: u.Confirmations,
			Outpoint:      u.OutPoint.String(),
			AddressLabel:  params.Label,
		}
		respUtxos = append(respUtxos, utxo)
	}

	return &looprpc.ListUnspentDepositsResponse{Utxos: respUtxos}, nil
}

// WithdrawDeposits tries to obtain a partial signature from the server to spend
// the selected deposits to the client's wallet.
func (s *swapClientServer) WithdrawDeposits(ctx context.Context,
	req *looprpc.WithdrawDepositsRequest) (
	*looprpc.WithdrawDepositsResponse, error) {

	var (
		isAllSelected  = req.All
		isUtxoSelected = len(req.Outpoints) > 0
		outpoints      []wire.OutPoint
		err            error
	)

	switch {
	case isAllSelected == isUtxoSelected:
		return nil, fmt.Errorf("must select either all or some utxos")

	case isAllSelected:
		err = s.depositManager.EnsureDepositsFresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("unable to refresh deposits: %w",
				err)
		}

		deposits, err := s.depositManager.GetActiveDepositsInState(
			deposit.Deposited,
		)
		if err != nil {
			return nil, err
		}

		outpoints, err = withdrawAllDepositOutpoints(deposits)
		if err != nil {
			return nil, err
		}

	case isUtxoSelected:
		outpoints, err = staticutil.ToWireOutpoints(req.Outpoints)
		if err != nil {
			return nil, err
		}
	}

	txhash, address, err := s.withdrawalManager.DeliverWithdrawalRequest(
		ctx, outpoints, req.DestAddr, req.SatPerVbyte, req.Amount,
	)
	if err != nil {
		return nil, err
	}

	return &looprpc.WithdrawDepositsResponse{
		WithdrawalTxHash: txhash,
		Address:          address,
	}, err
}

// withdrawAllDepositOutpoints returns all deposit outpoints for an `all`
// withdrawal request. The request must fail if any deposited output is still
// unconfirmed because `all` should not silently downgrade to a subset.
func withdrawAllDepositOutpoints(deposits []*deposit.Deposit) ([]wire.OutPoint,
	error) {

	outpoints := make([]wire.OutPoint, 0, len(deposits))
	for _, d := range deposits {
		if d.GetConfirmationHeight() <= 0 {
			return nil, fmt.Errorf("can't withdraw all deposits while " +
				"some deposits are unconfirmed")
		}

		outpoints = append(outpoints, d.OutPoint)
	}

	return outpoints, nil
}

// ListStaticAddressDeposits returns a list of all sufficiently confirmed
// deposits behind the static address and displays properties like value,
// state or blocks til expiry.
func (s *swapClientServer) ListStaticAddressDeposits(ctx context.Context,
	req *looprpc.ListStaticAddressDepositsRequest) (
	*looprpc.ListStaticAddressDepositsResponse, error) {

	outpoints := req.Outpoints
	if req.StateFilter != looprpc.DepositState_UNKNOWN_STATE &&
		len(outpoints) > 0 {

		return nil, fmt.Errorf("can either filter by state or " +
			"outpoints")
	}

	allDeposits, err := s.depositManager.GetVisibleDeposits(ctx)
	if err != nil {
		return nil, err
	}

	// Deposits filtered by state or outpoints.
	var filteredDeposits []*looprpc.Deposit
	if len(outpoints) > 0 {
		f := func(d *deposit.Deposit) bool {
			return slices.Contains(outpoints, d.OutPoint.String())
		}
		filteredDeposits, err = s.filterDeposits(allDeposits, f)
		if err != nil {
			return nil, err
		}

		if len(outpoints) != len(filteredDeposits) {
			return nil, fmt.Errorf("not all outpoints found in " +
				"deposits")
		}
	} else {
		f := func(d *deposit.Deposit) bool {
			return matchesDepositState(d, req.StateFilter)
		}
		filteredDeposits, err = s.filterDeposits(allDeposits, f)
		if err != nil {
			return nil, err
		}
	}

	s.populateDepositDetails(
		ctx, allDeposits, filteredDeposits, req.SkipFundingTxLabels,
	)

	return &looprpc.ListStaticAddressDepositsResponse{
		FilteredDeposits: filteredDeposits,
	}, nil
}

// ListStaticAddresses returns saved static addresses, optionally including
// their visible deposits. The state filter applies within each address group,
// and an address without a deposit in that state is left out.
func (s *swapClientServer) ListStaticAddresses(ctx context.Context,
	req *looprpc.ListStaticAddressesRequest) (
	*looprpc.ListStaticAddressesResponse, error) {

	if req.AfterId > math.MaxInt32 {
		return nil, status.Errorf(codes.InvalidArgument,
			"after_id must be at most %d", math.MaxInt32)
	}
	if req.PageSize > maxStaticAddressPageSize {
		return nil, status.Errorf(codes.InvalidArgument,
			"page_size must be between 0 and %d",
			maxStaticAddressPageSize)
	}
	if req.StateFilter != looprpc.DepositState_UNKNOWN_STATE {
		if !req.IncludeDeposits {
			return nil, status.Error(codes.InvalidArgument,
				"state_filter requires include_deposits")
		}
		if toServerState(req.StateFilter) == fsm.EmptyState {
			return nil, status.Errorf(codes.InvalidArgument,
				"unknown deposit state %d", req.StateFilter)
		}
	}

	pageSize := cmp.Or(req.PageSize, defaultStaticAddressPageSize)
	groups, nextID, err := s.depositManager.GetVisibleAddressDeposits(
		ctx, req.Labels, int32(req.AfterId), int32(pageSize),
		req.IncludeDeposits,
	)
	if err != nil {
		return nil, err
	}
	chainParams, err := s.network.ChainParams()
	if err != nil {
		return nil, err
	}

	resp := &looprpc.ListStaticAddressesResponse{NextAfterId: uint32(nextID)}
	var matched []*deposit.Deposit
	var deposits []*looprpc.Deposit
	for _, group := range groups {
		params := group.Address
		addr, err := address.GetTaprootAddressFromScript(
			params.PkScript, chainParams,
		)
		if err != nil {
			return nil, err
		}
		family := params.KeyLocator.Family
		result := &looprpc.StaticAddressInfo{
			StaticAddress:    addr.String(),
			AddressLabel:     params.Label,
			Type:             rpcStaticAddressType(int32(family)),
			KeyFamily:        uint32(family),
			KeyIndex:         params.KeyLocator.Index,
			Expiry:           params.Expiry,
			InitiationHeight: params.InitiationHeight,
			ProtocolVersion:  uint32(params.ProtocolVersion),
		}
		for _, d := range group.Deposits {
			if !matchesDepositState(d, req.StateFilter) {
				continue
			}
			rpcDeposit := rpcDepositForAddress(
				d, result.StaticAddress, result.AddressLabel,
			)
			result.Deposits = append(result.Deposits, rpcDeposit)
			matched = append(matched, d)
			deposits = append(deposits, rpcDeposit)
		}

		// A state filter asks for the addresses that hold a deposit in
		// that state, so an address without one is left out.
		filtered := req.StateFilter != looprpc.DepositState_UNKNOWN_STATE
		if filtered && len(result.Deposits) == 0 {
			continue
		}

		resp.Addresses = append(resp.Addresses, result)
	}
	s.populateDepositDetails(ctx, matched, deposits, false)

	return resp, nil
}

func rpcStaticAddressType(keyFamily int32) looprpc.StaticAddressType {
	switch keyFamily {
	case swap.StaticSingleAddressKeyFamily:
		return looprpc.StaticAddressType_STATIC_ADDRESS_TYPE_LEGACY

	case swap.StaticMultiAddressKeyFamily:
		return looprpc.StaticAddressType_STATIC_ADDRESS_TYPE_RECEIVE

	case swap.StaticAddressChangeKeyFamily:
		return looprpc.StaticAddressType_STATIC_ADDRESS_TYPE_CHANGE

	default:
		return looprpc.StaticAddressType_STATIC_ADDRESS_TYPE_UNKNOWN
	}
}

func matchesDepositState(d *deposit.Deposit, state looprpc.DepositState) bool {
	return state == looprpc.DepositState_UNKNOWN_STATE ||
		d.IsInState(toServerState(state))
}

// populateDepositDetails adds best-effort chain height and wallet metadata.
func (s *swapClientServer) populateDepositDetails(ctx context.Context,
	source []*deposit.Deposit, deposits []*looprpc.Deposit,
	skipFundingTxLabels bool) {

	if len(deposits) == 0 {
		return
	}
	if err := s.populateBlocksUntilExpiry(ctx, source, deposits); err != nil {
		infof("Failed to populate blocks until expiry: %v", err)
	}
	if !skipFundingTxLabels {
		s.populateFundingTxLabels(ctx, deposits)
	}
}

// ListStaticAddressWithdrawals returns a list of all finalized withdrawal
// transactions.
func (s *swapClientServer) ListStaticAddressWithdrawals(ctx context.Context,
	_ *looprpc.ListStaticAddressWithdrawalRequest) (
	*looprpc.ListStaticAddressWithdrawalResponse, error) {

	withdrawals, err := s.withdrawalManager.GetAllWithdrawals(ctx)
	if err != nil {
		return nil, err
	}

	if len(withdrawals) == 0 {
		return &looprpc.ListStaticAddressWithdrawalResponse{}, nil
	}

	clientWithdrawals := make(
		[]*looprpc.StaticAddressWithdrawal, 0, len(withdrawals),
	)
	var deposits []*looprpc.Deposit
	for _, w := range withdrawals {
		withdrawal, err := s.rpcStaticAddressWithdrawal(w)
		if err != nil {
			return nil, err
		}

		clientWithdrawals = append(clientWithdrawals, withdrawal)
		deposits = append(deposits, withdrawal.Deposits...)
	}
	s.populateFundingTxLabels(ctx, deposits)

	return &looprpc.ListStaticAddressWithdrawalResponse{
		Withdrawals: clientWithdrawals,
	}, nil
}

// toClientWithdrawalDeposit converts a deposit of a withdrawal.
func toClientWithdrawalDeposit(d *deposit.Deposit) *looprpc.Deposit {
	onchainCost, onchainCostStatus := depositOnchainCost(d)

	return &looprpc.Deposit{
		Id:                 d.ID[:],
		Outpoint:           d.OutPoint.String(),
		Value:              int64(d.Value),
		ConfirmationHeight: d.GetConfirmationHeight(),
		State:              toClientDepositState(d.GetState()),
		CostOnchain:        onchainCost,
		CostOnchainStatus:  onchainCostStatus,
	}
}

func (s *swapClientServer) rpcStaticAddressWithdrawal(
	w withdraw.Withdrawal) (*looprpc.StaticAddressWithdrawal, error) {

	deposits := make([]*looprpc.Deposit, 0, len(w.Deposits))
	for _, d := range w.Deposits {
		rpcDeposit, err := s.rpcDeposit(d)
		if err != nil {
			return nil, err
		}

		deposits = append(deposits, rpcDeposit)
	}

	return &looprpc.StaticAddressWithdrawal{
		TxId:                       w.TxID.String(),
		Deposits:                   deposits,
		TotalDepositAmountSatoshis: int64(w.TotalDepositAmount),
		WithdrawnAmountSatoshis:    int64(w.WithdrawnAmount),
		ChangeAmountSatoshis:       int64(w.ChangeAmount),
		ConfirmationHeight:         uint32(w.ConfirmationHeight),
	}, nil
}

// ListStaticAddressSwaps returns a list of all swaps that are currently pending
// or previously succeeded.
func (s *swapClientServer) ListStaticAddressSwaps(ctx context.Context,
	_ *looprpc.ListStaticAddressSwapsRequest) (
	*looprpc.ListStaticAddressSwapsResponse, error) {

	swaps, err := s.staticLoopInManager.GetAllSwaps(ctx)
	if err != nil {
		return nil, err
	}

	if len(swaps) == 0 {
		return &looprpc.ListStaticAddressSwapsResponse{}, nil
	}

	// Query lnd's info to get the current block height.
	lndInfo, err := s.lnd.Client.GetInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Fetch all deposits at once and index them by swap hash for a quick
	// lookup.
	allDeposits, err := s.depositManager.GetAllDeposits(ctx)
	if err != nil {
		return nil, err
	}

	depositsBySwap := make(map[lntypes.Hash][]*deposit.Deposit, len(swaps))
	for _, d := range allDeposits {
		if d.SwapHash == nil {
			// This deposit is not associated with a swap, so we
			// skip it.
			continue
		}
		depositsBySwap[*d.SwapHash] = append(
			depositsBySwap[*d.SwapHash], d,
		)
	}

	var (
		clientSwaps []*looprpc.StaticAddressLoopInSwap
		deposits    []*looprpc.Deposit
	)
	for _, swp := range swaps {
		if swp == nil {
			continue
		}

		chainParams, err := s.network.ChainParams()
		if err != nil {
			return nil, fmt.Errorf("error getting chain params")
		}
		swapPayReq, err := zpay32.Decode(swp.SwapInvoice, chainParams)
		if err != nil {
			return nil, fmt.Errorf("error decoding swap "+
				"invoice: %v", err)
		}

		// Assemble the deposits associated with this swap, if any.
		var protoDeposits []*looprpc.Deposit
		if ds, ok := depositsBySwap[swp.SwapHash]; ok {
			protoDeposits = make([]*looprpc.Deposit, 0, len(ds))
			for _, d := range ds {
				confirmationHeight := d.GetConfirmationHeight()
				if d.AddressParams == nil {
					return nil, fmt.Errorf("missing static "+
						"address parameters for deposit %v",
						d.OutPoint)
				}
				blocksUntilExpiry := depositBlocksUntilExpiry(
					confirmationHeight,
					d.AddressParams.Expiry,
					int64(lndInfo.BlockHeight),
				)

				pd, err := s.rpcDeposit(d)
				if err != nil {
					return nil, err
				}
				pd.BlocksUntilExpiry = blocksUntilExpiry
				protoDeposits = append(protoDeposits, pd)
			}
		}

		swapAmount := swp.TotalDepositAmount()
		state := toClientStaticAddressLoopInState(swp.GetState())
		payReqAmount := int64(swapPayReq.MilliSat.ToSatoshis())
		if swp.SelectedAmount > 0 {
			swapAmount = swp.SelectedAmount
		}
		costServer := staticAddressLoopInSwapServerCost(swp)
		onchainCost := loopin.SwapOnchainCost(
			swp, depositsBySwap[swp.SwapHash],
		)
		costOnchain, costOnchainStatus := toClientOnchainCost(
			onchainCost,
		)
		initiationTime := staticAddressLoopInTimestamp(swp.InitiationTime)
		lastUpdateTime := staticAddressLoopInTimestamp(swp.LastUpdateTime)
		swap := &looprpc.StaticAddressLoopInSwap{
			SwapHash:                     swp.SwapHash[:],
			DepositOutpoints:             swp.DepositOutpoints,
			State:                        state,
			SwapAmountSatoshis:           int64(swapAmount),
			PaymentRequestAmountSatoshis: payReqAmount,
			Deposits:                     protoDeposits,
			InitiationTime:               initiationTime,
			LastUpdateTime:               lastUpdateTime,
			CostServer:                   costServer,
			CostOnchain:                  costOnchain,
			CostOnchainStatus:            costOnchainStatus,
		}

		clientSwaps = append(clientSwaps, swap)
		deposits = append(deposits, protoDeposits...)
	}
	s.populateFundingTxLabels(ctx, deposits)

	return &looprpc.ListStaticAddressSwapsResponse{
		Swaps: clientSwaps,
	}, nil
}

// staticAddressLoopInTimestamp converts a non-zero timestamp to Unix nano
// form and preserves zero timestamps as zero.
func staticAddressLoopInTimestamp(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}

	return t.UnixNano()
}

// staticAddressLoopInSwapServerCost returns the paid server cost using the
// legacy ListSwaps cost semantics. Static loop-ins only persist the accepted
// quote fee, and that fee is paid once the swap invoice settles.
func staticAddressLoopInSwapServerCost(swp *loopin.StaticAddressLoopIn) int64 {
	switch swp.GetState() {
	case loopin.PaymentReceived, loopin.Succeeded,
		loopin.SucceededTransitioningFailed:

		return int64(swp.QuotedSwapFee)

	default:
		return 0
	}
}

// toClientOnchainCost converts the on-chain cost of a static loop-in.
func toClientOnchainCost(cost loopin.OnchainCost) (int64,
	looprpc.OnchainCostStatus) {

	switch cost.Status {
	case loopin.OnchainCostPartial:
		return int64(cost.Amount),
			looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_PARTIAL

	case loopin.OnchainCostComplete:
		return int64(cost.Amount),
			looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_COMPLETE

	case loopin.OnchainCostPending:
		return int64(cost.Amount),
			looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_PENDING

	default:
		return 0, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_UNKNOWN
	}
}

// depositOnchainCost returns the on-chain cost of a deposit and whether it is
// known, unknown or not determined yet.
func depositOnchainCost(d *deposit.Deposit) (int64,
	looprpc.OnchainCostStatus) {

	cost := d.GetOnchainCost()
	switch cost.Status {
	case deposit.OnchainCostKnown:
		return int64(cost.Amount),
			looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_COMPLETE

	case deposit.OnchainCostUnknown:
		return 0, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_UNKNOWN

	default:
		return 0, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_PENDING
	}
}

// staticAddressLoopInSwapInfos loads the static-address loop-in manager swaps
// and converts them to client-facing swap info records.
func (s *swapClientServer) staticAddressLoopInSwapInfos(
	ctx context.Context) ([]*loop.SwapInfo, error) {

	if s.staticLoopInManager == nil {
		return nil, nil
	}

	staticSwaps, err := s.staticLoopInManager.GetAllSwaps(ctx)
	if err != nil {
		return nil, err
	}

	swapInfos := make([]*loop.SwapInfo, 0, len(staticSwaps))
	for _, swp := range staticSwaps {
		if swp == nil {
			continue
		}

		swapInfo, err := s.staticAddressLoopInSwapInfo(ctx, swp)
		if err != nil {
			return nil, err
		}
		swapInfos = append(swapInfos, swapInfo)
	}

	return swapInfos, nil
}

// staticAddressLoopInSwapInfo converts one static-address loop-in into swap
// info using the daemon's current chain parameters.
func (s *swapClientServer) staticAddressLoopInSwapInfo(_ context.Context,
	swp *loopin.StaticAddressLoopIn) (*loop.SwapInfo, error) {

	chainParams, err := s.network.ChainParams()
	if err != nil {
		return nil, fmt.Errorf("error getting chain params")
	}

	// The deposits of a swap loaded from the store are the ones mapped to
	// it.
	return staticAddressLoopInSwapInfoWithChainParams(
		swp, swp.Deposits, chainParams,
	)
}

// staticAddressLoopInSwapInfoWithChainParams converts one static-address
// loop-in into swap info, including its reconstructed V2 P2WSH HTLC address.
// The on-chain cost is the cost of the given deposits, which must be the ones
// mapped to the swap.
func staticAddressLoopInSwapInfoWithChainParams(
	swp *loopin.StaticAddressLoopIn, deposits []*deposit.Deposit,
	chainParams *chaincfg.Params) (*loop.SwapInfo, error) {

	htlcAddress, err := staticAddressLoopInHtlcAddress(swp, chainParams)
	if err != nil {
		return nil, err
	}

	var lastHop *route.Vertex
	if len(swp.LastHop) > 0 {
		vertex, err := route.NewVertexFromBytes(swp.LastHop)
		if err != nil {
			return nil, err
		}
		lastHop = &vertex
	}

	amount := swp.TotalDepositAmount()
	if swp.SelectedAmount > 0 {
		amount = swp.SelectedAmount
	}

	lastUpdate := swp.LastUpdateTime
	if lastUpdate.IsZero() {
		lastUpdate = swp.InitiationTime
	}

	onchainCost, _ := toClientOnchainCost(
		loopin.SwapOnchainCost(swp, deposits),
	)

	return &loop.SwapInfo{
		SwapStateData: loopdb.SwapStateData{
			// Mirror ListStaticAddressSwaps by reporting the
			// client-visible costs. An unknown on-chain cost is
			// reported as zero, a partial or pending one as its
			// known part, and off-chain costs stay zero.
			Cost: loopdb.SwapCost{
				Server: btcutil.Amount(
					staticAddressLoopInSwapServerCost(swp),
				),
				Onchain: btcutil.Amount(onchainCost),
			},
		},
		SwapContract: loopdb.SwapContract{
			AmountRequested: amount,
			CltvExpiry:      swp.HtlcCltvExpiry,
			MaxSwapFee:      swp.MaxSwapFee,
			InitiationTime:  swp.InitiationTime,
			Label:           swp.Label,
			ProtocolVersion: loopdb.ProtocolVersion(
				swp.ProtocolVersion,
			),
		},
		LastUpdate:                  lastUpdate,
		SwapHash:                    swp.SwapHash,
		SwapType:                    swap.TypeStaticAddressLoopIn,
		StaticAddressLoopInState:    swp.GetState(),
		StaticAddressLoopInUpdateID: swp.LastUpdateID,
		HtlcAddressP2WSH:            htlcAddress,
		LastHop:                     lastHop,
	}, nil
}

// staticAddressLoopInHtlcAddress reconstructs the V2 P2WSH HTLC address from
// the static-address loop-in's client and server keys.
func staticAddressLoopInHtlcAddress(swp *loopin.StaticAddressLoopIn,
	chainParams *chaincfg.Params) (btcaddr.Address, error) {

	if swp.ClientPubkey == nil {
		return nil, errors.New("missing static address loop-in client HTLC key")
	}
	if swp.ServerPubkey == nil {
		return nil, errors.New("missing static address loop-in server HTLC key")
	}

	htlc, err := swap.NewHtlcV2(
		swp.HtlcCltvExpiry, pubkeyTo33ByteSlice(swp.ClientPubkey),
		pubkeyTo33ByteSlice(swp.ServerPubkey), swp.SwapHash, chainParams,
	)
	if err != nil {
		return nil, fmt.Errorf("construct static address loop-in HTLC: %w", err)
	}

	return htlc.Address, nil
}

// pubkeyTo33ByteSlice converts a compressed public key to a fixed 33-byte
// array.
func pubkeyTo33ByteSlice(pubkey *btcec.PublicKey) [33]byte {
	var pubkeyBytes [33]byte
	copy(pubkeyBytes[:], pubkey.SerializeCompressed())

	return pubkeyBytes
}

// GetStaticAddressSummary returns a summary of static address-related
// information. Amongst deposits and withdrawals and their total values, it also
// includes a list of detailed deposit information filtered by their state.
func (s *swapClientServer) GetStaticAddressSummary(ctx context.Context,
	_ *looprpc.StaticAddressSummaryRequest) (
	*looprpc.StaticAddressSummaryResponse, error) {

	allDeposits, err := s.depositManager.GetVisibleDeposits(ctx)
	if err != nil {
		return nil, err
	}

	var (
		totalNumDeposits    = len(allDeposits)
		valueUnconfirmed    int64
		valueDeposited      int64
		valueExpired        int64
		valueWithdrawn      int64
		valueLoopedIn       int64
		valueChannelsOpened int64
		htlcTimeoutSwept    int64
	)

	// Total values by category.
	for _, d := range allDeposits {
		value := int64(d.Value)
		switch d.GetState() {
		case deposit.Deposited:
			if d.GetConfirmationHeight() <= 0 {
				valueUnconfirmed += value
			} else {
				valueDeposited += value
			}

		case deposit.Expired:
			valueExpired += value

		case deposit.Withdrawn:
			valueWithdrawn += value

		case deposit.LoopedIn:
			valueLoopedIn += value

		case deposit.HtlcTimeoutSwept:
			htlcTimeoutSwept += value

		case deposit.ChannelPublished:
			valueChannelsOpened += value
		}
	}

	legacyParams, err :=
		s.staticAddressManager.GetStaticAddressParameters(ctx)

	if errors.Is(err, address.ErrNoStaticAddress) {
		return nil, status.Error(
			codes.NotFound, address.ErrNoStaticAddress.Error(),
		)
	}
	if err != nil {
		return nil, err
	}

	legacyAddress, err := s.staticAddressManager.GetTaprootAddress(
		legacyParams.ClientPubkey, legacyParams.ServerPubkey,
		int64(legacyParams.Expiry),
	)
	if err != nil {
		return nil, err
	}

	return &looprpc.StaticAddressSummaryResponse{
		StaticAddress:                  legacyAddress.String(), //nolint:staticcheck
		RelativeExpiryBlocks:           uint64(legacyParams.Expiry),
		TotalNumDeposits:               uint32(totalNumDeposits),
		ValueUnconfirmedSatoshis:       valueUnconfirmed,
		ValueDepositedSatoshis:         valueDeposited,
		ValueExpiredSatoshis:           valueExpired,
		ValueWithdrawnSatoshis:         valueWithdrawn,
		ValueLoopedInSatoshis:          valueLoopedIn,
		ValueChannelsOpened:            valueChannelsOpened,
		ValueHtlcTimeoutSweepsSatoshis: htlcTimeoutSwept,
	}, nil
}

// StaticAddressLoopIn initiates a loop-in request using static address
// deposits.
func (s *swapClientServer) StaticAddressLoopIn(ctx context.Context,
	in *looprpc.StaticAddressLoopInRequest) (
	*looprpc.StaticAddressLoopInResponse, error) {

	infof("Static loop-in request received")

	routeHints, err := unmarshallRouteHints(in.RouteHints)
	if err != nil {
		return nil, err
	}

	req := &loop.StaticAddressLoopInRequest{
		SelectedAmount:        btcutil.Amount(in.Amount),
		DepositOutpoints:      in.Outpoints,
		MaxSwapFee:            btcutil.Amount(in.MaxSwapFeeSatoshis),
		Label:                 in.Label,
		Initiator:             in.Initiator,
		Private:               in.Private,
		RouteHints:            routeHints,
		PaymentTimeoutSeconds: in.PaymentTimeoutSeconds,
		Fast:                  in.Fast,
	}

	// External callers must not be able to use reserved autoloop labels.
	// Internal autoloop dispatch bypasses this RPC and can still use the
	// reserved labels needed to attribute automated swaps correctly.
	if err := labels.Validate(req.Label); err != nil {
		return nil, fmt.Errorf("invalid label: %w", err)
	}

	if in.LastHop != nil {
		lastHop, err := route.NewVertexFromBytes(in.LastHop)
		if err != nil {
			return nil, err
		}
		req.LastHop = &lastHop
	}

	loopIn, err := s.staticLoopInManager.DeliverLoopInRequest(ctx, req)
	if errors.Is(err, loopin.ErrFastRequiresChange) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err != nil {
		return nil, err
	}

	return s.rpcStaticAddressLoopInResponse(ctx, loopIn)
}

func (s *swapClientServer) rpcStaticAddressLoopInResponse(ctx context.Context,
	loopIn *loopin.StaticAddressLoopIn) (
	*looprpc.StaticAddressLoopInResponse, error) {

	// Build a list of used deposits for the response.
	usedDeposits, err := s.filterDeposits(
		loopIn.Deposits, func(d *deposit.Deposit) bool { return true },
	)
	if err != nil {
		return nil, err
	}

	s.populateDepositDetails(ctx, loopIn.Deposits, usedDeposits, false)

	// Determine the actual swap amount and change based on the selected
	// amount and the total value of the selected deposits.
	total := loopIn.TotalDepositAmount()
	swapAmt := total
	var changeAmt btcutil.Amount
	if loopIn.SelectedAmount > 0 {
		amt, err := loopin.DeduceSwapAmount(
			total, loopIn.SelectedAmount,
		)
		if err == nil {
			swapAmt = amt
			changeAmt = total - amt
		}
	}

	return &looprpc.StaticAddressLoopInResponse{
		SwapHash:              loopIn.SwapHash[:],
		State:                 string(loopIn.GetState()),
		Amount:                uint64(total),
		SwapAmount:            uint64(swapAmt),
		Change:                int64(changeAmt),
		QuotedSwapFeeSatoshis: int64(loopIn.QuotedSwapFee),
		Fast:                  loopIn.Fast,
		HtlcCltv:              loopIn.HtlcCltvExpiry,
		MaxSwapFeeSatoshis:    int64(loopIn.MaxSwapFee),
		InitiationHeight:      loopIn.InitiationHeight,
		ProtocolVersion:       loopIn.ProtocolVersion.String(),
		Initiator:             loopIn.Initiator,
		Label:                 loopIn.Label,
		PaymentTimeoutSeconds: loopIn.PaymentTimeoutSeconds,
		UsedDeposits:          usedDeposits,
	}, nil
}

// Calculate the blocks until expiry for each deposit and return the modified
// StaticAddressLoopInResponse.
func (s *swapClientServer) populateBlocksUntilExpiry(ctx context.Context,
	sourceDeposits []*deposit.Deposit, deposits []*looprpc.Deposit) error {

	lndInfo, err := s.lnd.Client.GetInfo(ctx)
	if err != nil {
		return err
	}

	expiryByOutpoint := make(map[string]uint32, len(sourceDeposits))
	for _, d := range sourceDeposits {
		if d.AddressParams == nil {
			return fmt.Errorf("missing static address parameters for "+
				"deposit %v", d.OutPoint)
		}

		expiryByOutpoint[d.OutPoint.String()] = d.AddressParams.Expiry
	}

	bestBlockHeight := int64(lndInfo.BlockHeight)
	for i := range len(deposits) {
		expiry, ok := expiryByOutpoint[deposits[i].Outpoint]
		if !ok {
			continue
		}

		deposits[i].BlocksUntilExpiry = depositBlocksUntilExpiry(
			deposits[i].ConfirmationHeight, expiry,
			bestBlockHeight,
		)
	}
	return nil
}

// depositBlocksUntilExpiry returns the remaining blocks until a deposit
// expires. Unconfirmed deposits return the full CSV value because the timeout
// has not started yet.
func depositBlocksUntilExpiry(confirmationHeight int64, expiry uint32,
	bestBlockHeight int64) int64 {

	if confirmationHeight <= 0 {
		return int64(expiry)
	}

	return confirmationHeight + int64(expiry) - bestBlockHeight
}

// unavailableDepositError returns the error for selected deposits that are not
// all unique, active and in the Deposited state. It names the first selected
// deposit that is not available by itself.
func (s *swapClientServer) unavailableDepositError(outpoints []string) error {
	for _, outpoint := range outpoints {
		_, ok := s.depositManager.AllStringOutpointsActiveDeposits(
			[]string{outpoint}, deposit.Deposited,
		)
		if !ok {
			return fmt.Errorf("deposit %s is not currently "+
				"available", outpoint)
		}
	}

	return errors.New("selected deposits are not currently available: " +
		"outpoints must be unique, active and in Deposited state")
}

// StaticOpenChannel initiates an open channel request using static address
// deposits.
func (s *swapClientServer) StaticOpenChannel(ctx context.Context,
	req *looprpc.StaticOpenChannelRequest) (*looprpc.StaticOpenChannelResponse,
	error) {

	infof("Static open channel request received")

	if req == nil || req.OpenChannelRequest == nil {
		return &looprpc.StaticOpenChannelResponse{},
			fmt.Errorf("missing open channel request")
	}

	chanOutpoint, err := s.openChannelManager.DeliverOpenChannelRequest(
		ctx, req.OpenChannelRequest,
	)

	var outpointStr string
	if chanOutpoint != nil {
		outpointStr = chanOutpoint.String()
	}

	return &looprpc.StaticOpenChannelResponse{
		ChannelOpenOutpoint: outpointStr,
	}, err
}

type filterFunc func(deposits *deposit.Deposit) bool

func (s *swapClientServer) filterDeposits(deposits []*deposit.Deposit,
	f filterFunc) ([]*looprpc.Deposit, error) {

	var clientDeposits []*looprpc.Deposit
	for _, d := range deposits {
		if !f(d) {
			continue
		}

		deposit, err := s.rpcDeposit(d)
		if err != nil {
			return nil, err
		}

		clientDeposits = append(clientDeposits, deposit)
	}

	return clientDeposits, nil
}

func (s *swapClientServer) rpcDeposit(d *deposit.Deposit) (
	*looprpc.Deposit, error) {

	if d.AddressParams == nil {
		return nil, fmt.Errorf("missing static address parameters for "+
			"deposit %v", d.OutPoint)
	}

	chainParams, err := s.network.ChainParams()
	if err != nil {
		return nil, err
	}

	staticAddress, err := address.GetTaprootAddressFromScript(
		d.AddressParams.PkScript, chainParams,
	)
	if err != nil {
		return nil, err
	}

	// Deposits read from the database carry the current label, but active
	// deposits held in memory keep the label from when they were loaded.
	// Prefer the address manager's copy, which relabeling updates.
	label := d.AddressParams.Label
	if s.staticAddressManager != nil {
		params := s.staticAddressManager.GetParameters(
			d.AddressParams.PkScript,
		)
		if params != nil {
			label = params.Label
		}
	}

	return rpcDepositForAddress(d, staticAddress.String(), label), nil
}

func rpcDepositForAddress(d *deposit.Deposit, addr,
	label string) *looprpc.Deposit {

	rpcDeposit := toClientWithdrawalDeposit(d)
	d.Lock()
	if d.SwapHash != nil {
		rpcDeposit.SwapHash = d.SwapHash[:]
	}
	d.Unlock()

	rpcDeposit.StaticAddress = addr
	rpcDeposit.AddressLabel = label
	return rpcDeposit
}

// populateFundingTxLabels sets the lnd wallet label of each deposit's funding
// transaction. The lookup is best-effort: deposits whose transaction lnd can't
// return keep an empty label.
func (s *swapClientServer) populateFundingTxLabels(ctx context.Context,
	deposits []*looprpc.Deposit) {

	labelByTxid := make(map[chainhash.Hash]string)
	for _, d := range deposits {
		outpoint, err := wire.NewOutPointFromString(d.Outpoint)
		if err != nil {
			warnf("Invalid deposit outpoint %v: %v", d.Outpoint, err)
			continue
		}

		txid := outpoint.Hash
		if _, ok := labelByTxid[txid]; !ok {
			tx, err := s.lnd.WalletKit.GetTransaction(ctx, txid)
			if err != nil {
				debugf("Unable to look up funding transaction "+
					"%v: %v", txid, err)
			}

			// Several deposits can share a funding transaction.
			// On error tx is empty, so we cache an empty label and
			// don't query lnd again for the same txid.
			labelByTxid[txid] = tx.Label
		}

		d.FundingTxLabel = labelByTxid[txid]
	}
}

func toClientDepositState(state fsm.StateType) looprpc.DepositState {
	switch state {
	case deposit.Deposited:
		return looprpc.DepositState_DEPOSITED

	case deposit.Withdrawing:
		return looprpc.DepositState_WITHDRAWING

	case deposit.Withdrawn:
		return looprpc.DepositState_WITHDRAWN

	case deposit.PublishExpirySweep:
		return looprpc.DepositState_PUBLISH_EXPIRED

	case deposit.LoopingIn:
		return looprpc.DepositState_LOOPING_IN

	case deposit.LoopedIn:
		return looprpc.DepositState_LOOPED_IN

	case deposit.OpeningChannel:
		return looprpc.DepositState_OPENING_CHANNEL

	case deposit.ChannelPublished:
		return looprpc.DepositState_CHANNEL_PUBLISHED

	case deposit.SweepHtlcTimeout:
		return looprpc.DepositState_SWEEP_HTLC_TIMEOUT

	case deposit.HtlcTimeoutSwept:
		return looprpc.DepositState_HTLC_TIMEOUT_SWEPT

	case deposit.WaitForExpirySweep:
		return looprpc.DepositState_WAIT_FOR_EXPIRY_SWEEP

	case deposit.Expired:
		return looprpc.DepositState_EXPIRED

	default:
		return looprpc.DepositState_UNKNOWN_STATE
	}
}

// toClientStaticAddressLoopInState maps the static-address loop-in FSM state
// to the RPC enum exposed to clients.
func toClientStaticAddressLoopInState(
	state fsm.StateType) looprpc.StaticAddressLoopInSwapState {

	switch state {
	case loopin.InitHtlcTx:
		return looprpc.StaticAddressLoopInSwapState_INIT_HTLC

	case loopin.SignHtlcTx:
		return looprpc.StaticAddressLoopInSwapState_SIGN_HTLC_TX

	case loopin.MonitorInvoiceAndHtlcTx:
		return looprpc.StaticAddressLoopInSwapState_MONITOR_INVOICE_HTLC_TX

	case loopin.PaymentReceived:
		return looprpc.StaticAddressLoopInSwapState_PAYMENT_RECEIVED

	case loopin.SweepHtlcTimeout:
		return looprpc.StaticAddressLoopInSwapState_SWEEP_STATIC_ADDRESS_HTLC_TIMEOUT

	case loopin.MonitorHtlcTimeoutSweep:
		return looprpc.StaticAddressLoopInSwapState_MONITOR_HTLC_TIMEOUT_SWEEP

	case loopin.HtlcTimeoutSwept:
		return looprpc.StaticAddressLoopInSwapState_HTLC_STATIC_ADDRESS_TIMEOUT_SWEPT

	case loopin.Succeeded:
		return looprpc.StaticAddressLoopInSwapState_SUCCEEDED

	case loopin.SucceededTransitioningFailed:
		return looprpc.StaticAddressLoopInSwapState_SUCCEEDED_TRANSITIONING_FAILED

	case loopin.UnlockDeposits:
		return looprpc.StaticAddressLoopInSwapState_UNLOCK_DEPOSITS

	case loopin.Failed:
		return looprpc.StaticAddressLoopInSwapState_FAILED_STATIC_ADDRESS_SWAP

	default:
		return looprpc.StaticAddressLoopInSwapState_UNKNOWN_STATIC_ADDRESS_SWAP_STATE
	}
}

func toServerState(state looprpc.DepositState) fsm.StateType {
	switch state {
	case looprpc.DepositState_DEPOSITED:
		return deposit.Deposited

	case looprpc.DepositState_WITHDRAWING:
		return deposit.Withdrawing

	case looprpc.DepositState_WITHDRAWN:
		return deposit.Withdrawn

	case looprpc.DepositState_PUBLISH_EXPIRED:
		return deposit.PublishExpirySweep

	case looprpc.DepositState_LOOPING_IN:
		return deposit.LoopingIn

	case looprpc.DepositState_LOOPED_IN:
		return deposit.LoopedIn

	case looprpc.DepositState_OPENING_CHANNEL:
		return deposit.OpeningChannel

	case looprpc.DepositState_CHANNEL_PUBLISHED:
		return deposit.ChannelPublished

	case looprpc.DepositState_SWEEP_HTLC_TIMEOUT:
		return deposit.SweepHtlcTimeout

	case looprpc.DepositState_HTLC_TIMEOUT_SWEPT:
		return deposit.HtlcTimeoutSwept

	case looprpc.DepositState_WAIT_FOR_EXPIRY_SWEEP:
		return deposit.WaitForExpirySweep

	case looprpc.DepositState_EXPIRED:
		return deposit.Expired

	default:
		return fsm.EmptyState
	}
}

func rpcAutoloopReason(reason liquidity.Reason) (looprpc.AutoReason, error) {
	switch reason {
	case liquidity.ReasonNone:
		return looprpc.AutoReason_AUTO_REASON_UNKNOWN, nil

	case liquidity.ReasonBudgetNotStarted:
		return looprpc.AutoReason_AUTO_REASON_BUDGET_NOT_STARTED, nil

	case liquidity.ReasonSweepFees:
		return looprpc.AutoReason_AUTO_REASON_SWEEP_FEES, nil

	case liquidity.ReasonBudgetElapsed:
		return looprpc.AutoReason_AUTO_REASON_BUDGET_ELAPSED, nil

	case liquidity.ReasonInFlight:
		return looprpc.AutoReason_AUTO_REASON_IN_FLIGHT, nil

	case liquidity.ReasonSwapFee:
		return looprpc.AutoReason_AUTO_REASON_SWAP_FEE, nil

	case liquidity.ReasonMinerFee:
		return looprpc.AutoReason_AUTO_REASON_MINER_FEE, nil

	case liquidity.ReasonPrepay:
		return looprpc.AutoReason_AUTO_REASON_PREPAY, nil

	case liquidity.ReasonFailureBackoff:
		return looprpc.AutoReason_AUTO_REASON_FAILURE_BACKOFF, nil

	case liquidity.ReasonLoopOut:
		return looprpc.AutoReason_AUTO_REASON_LOOP_OUT, nil

	case liquidity.ReasonLoopIn:
		return looprpc.AutoReason_AUTO_REASON_LOOP_IN, nil

	case liquidity.ReasonLiquidityOk:
		return looprpc.AutoReason_AUTO_REASON_LIQUIDITY_OK, nil

	case liquidity.ReasonBudgetInsufficient:
		return looprpc.AutoReason_AUTO_REASON_BUDGET_INSUFFICIENT, nil

	case liquidity.ReasonFeePPMInsufficient:
		return looprpc.AutoReason_AUTO_REASON_SWAP_FEE, nil

	case liquidity.ReasonStaticLoopInNoCandidate:
		return looprpc.AutoReason_AUTO_REASON_STATIC_LOOP_IN_NO_CANDIDATE,
			nil

	case liquidity.ReasonCustomChannelData:
		return looprpc.AutoReason_AUTO_REASON_CUSTOM_CHANNEL_DATA, nil

	case liquidity.ReasonBelowMinimum:
		return looprpc.AutoReason_AUTO_REASON_BELOW_MINIMUM, nil

	case liquidity.ReasonNoEligibleChannel:
		return looprpc.AutoReason_AUTO_REASON_NO_ELIGIBLE_CHANNEL, nil

	case liquidity.ReasonChannelInactive:
		return looprpc.AutoReason_AUTO_REASON_CHANNEL_INACTIVE, nil

	case liquidity.ReasonPeerExcluded:
		return looprpc.AutoReason_AUTO_REASON_PEER_EXCLUDED, nil

	default:
		return 0, fmt.Errorf("unknown autoloop reason: %v", reason)
	}
}

// processStatusUpdates reads updates on the status channel and processes them.
//
// NOTE: This must run inside a goroutine as it blocks until the main context
// shuts down.
func (s *swapClientServer) processStatusUpdates(mainCtx context.Context) {
	for {
		select {
		// On updates, refresh the server's in-memory state and inform
		// subscribers about the changes.
		case swp := <-s.statusChan:
			s.swapsLock.Lock()
			// Static loop-ins are broadcast to monitor subscribers, but they
			// stay out of the legacy swap cache so ListSwaps and SwapInfo remain
			// traditional-swap views.
			if swp.SwapType != swap.TypeStaticAddressLoopIn {
				s.swaps[swp.SwapHash] = swp
			}

			for _, subscriber := range s.subscribers {
				select {
				case subscriber <- swp:
				case <-mainCtx.Done():
					s.swapsLock.Unlock()
					return
				}
			}

			s.swapsLock.Unlock()

		// Server is shutting down.
		case <-mainCtx.Done():
			return
		}
	}
}

// validateConfTarget ensures the given confirmation target is valid. If one
// isn't specified (0 value), then the default target is used.
func validateConfTarget(target, defaultTarget int32) (int32, error) {
	switch {
	case target == 0:
		return defaultTarget, nil

	// Ensure the target respects our minimum threshold.
	case target < minConfTarget:
		return 0, fmt.Errorf("%w: A confirmation target of at "+
			"least %v must be provided", errConfTargetTooLow,
			minConfTarget)

	default:
		return target, nil
	}
}

// validateLoopInRequest fails if the mutually exclusive conf target and
// external parameters are both set. It returns the confirmation target of the
// legacy loop-in.
func validateLoopInRequest(htlcConfTarget int32, external bool,
	numDeposits uint32, amount btcutil.Amount,
	autoSelectDeposits bool) (int32, error) {

	if amount < 0 {
		return 0, errors.New("amount cannot be negative")
	}

	if amount == 0 && numDeposits == 0 {
		return 0, errors.New("either amount, or deposits or both " +
			"must be set")
	}

	if autoSelectDeposits && numDeposits > 0 {
		return 0, errors.New("cannot auto-select deposits while " +
			"providing deposits at the same time")
	}

	// If the htlc is going to be externally set, the htlcConfTarget should
	// not be set, because it has no relevance when the htlc is external.
	if external && htlcConfTarget != 0 {
		return 0, errors.New("external and htlc conf target cannot " +
			"both be set")
	}

	// If the htlc is being externally published, we do not need to set a
	// confirmation target.
	if external {
		return 0, nil
	}

	// If the loop in uses static address deposits, we do not need to set a
	// confirmation target since the HTLC won't be published by the client.
	if numDeposits > 0 || autoSelectDeposits {
		return 0, nil
	}

	return validateConfTarget(htlcConfTarget, loop.DefaultHtlcConfTarget)
}

// validateLoopOutRequest validates the confirmation target, destination
// address and label of the loop out request. It also checks that the requested
// loop amount is valid given the available balance.
func validateLoopOutRequest(ctx context.Context, lnd lndclient.LightningClient,
	chainParams *chaincfg.Params, req *looprpc.LoopOutRequest,
	sweepAddr btcaddr.Address, maxParts uint32) (int32, error) {

	// Check that the provided destination address has the correct format
	// for the active network.
	if !sweepAddr.IsForNet(chainParams) {
		return 0, fmt.Errorf("%w: Current active network is %s",
			errIncorrectChain, chainParams.Name)
	}

	// Check that the provided destination address is a supported
	// address format.
	if !utils.IsSupportedDestAddr(sweepAddr) {
		return 0, errInvalidAddress
	}

	// If this is an asset payment, we'll check that we have the necessary
	// outbound asset capacaity to fulfill the request.
	if req.AssetInfo != nil {
		// Todo(sputn1ck) actually check outbound capacity.
		return validateConfTarget(
			req.SweepConfTarget, loop.DefaultSweepConfTarget,
		)
	}

	// Check that the label is valid.
	if err := labels.Validate(req.Label); err != nil {
		return 0, err
	}

	channels, err := lnd.ListChannels(ctx, false, false)
	if err != nil {
		return 0, err
	}

	unlimitedChannels := len(req.OutgoingChanSet) == 0
	outgoingChanSetMap := make(map[uint64]bool)
	for _, chanID := range req.OutgoingChanSet {
		outgoingChanSetMap[chanID] = true
	}

	var activeChannelSet []lndclient.ChannelInfo
	for _, c := range channels {
		// Don't bother looking at inactive channels.
		if !c.Active {
			continue
		}

		// If no outgoing channel set was specified then all active
		// channels are considered. However, if a channel set was
		// specified then only the specified channels are considered.
		if unlimitedChannels || outgoingChanSetMap[c.ChannelID] {
			activeChannelSet = append(activeChannelSet, c)
		}
	}

	// Determine if the loop out request is theoretically possible given
	// the amount requested, the maximum possible routing fees,
	// the available channel set and the fact that equal splitting is
	// used for MPP.
	//
	// TODO: Also account for the quoted server fee and the concurrent prepay
	// payment. The CLI and autoloop obtain the fee and prepay amounts from a
	// quote, but this RPC only carries maximum limits, which direct callers may
	// set higher than the quoted amounts. Treating those limits as exact can
	// reject a viable swap, while the actual routing fees are only known when
	// the invoices are paid.
	requiredBalance := btcutil.Amount(req.Amt + req.MaxSwapRoutingFee)
	isRoutable, _ := hasBandwidth(activeChannelSet, requiredBalance,
		int(maxParts))

	if !isRoutable {
		return 0, fmt.Errorf("%w: Requested swap amount of %d "+
			"sats along with the maximum routing fee of %d sats "+
			"is more than what can be routed given current state "+
			"of the channel set", errBalanceTooLow, req.Amt,
			req.MaxSwapRoutingFee)
	}

	return validateConfTarget(
		req.SweepConfTarget, loop.DefaultSweepConfTarget,
	)
}

// hasBandwidth simulates the MPP splitting logic that will be used by LND when
// attempting to route the payment. This function is used to evaluate if a
// payment will be routable given the splitting logic used by LND.
// It returns true if the amount is routable given the channel set and the
// maximum number of shards allowed. If the amount is routable then the number
// of shards used is also returned. This function makes an assumption that the
// minimum loop amount divided by max parts will not be less than the minimum
// shard amount. If the MPP logic changes, then this function should be updated.
func hasBandwidth(channels []lndclient.ChannelInfo, amt btcutil.Amount,
	maxParts int) (bool, int) {

	tracef("Checking if %v sats can be routed with %v parts over "+
		"channel set of length %v", amt, maxParts, len(channels))

	localBalances := make([]btcutil.Amount, len(channels))
	var totalBandwidth btcutil.Amount
	for i, channel := range channels {
		localBalance := channel.LocalBalance
		var reserve btcutil.Amount
		if channel.LocalConstraints != nil {
			reserve = channel.LocalConstraints.Reserve
		}

		if reserve >= localBalance {
			localBalance = 0
		} else {
			localBalance -= reserve
		}

		tracef("Channel %v: local=%v reserve=%v available=%v "+
			"remote=%v", channel.ChannelID, channel.LocalBalance,
			reserve, localBalance, channel.RemoteBalance)

		localBalances[i] = localBalance
		totalBandwidth += localBalance
	}

	tracef("Total bandwidth: %v", totalBandwidth)
	if totalBandwidth < amt {
		return false, 0
	}

	logLocalBalances := func(shard int) {
		tracef("Local balances for %v shards:", shard)
		for i, balance := range localBalances {
			tracef("Channel %v: localBalances[%v]=%v",
				channels[i].ChannelID, i, balance)
		}
	}

	split := amt
	for shard := 0; shard <= maxParts; {
		tracef("Trying to split %v sats into %v parts", amt, shard)

		paid := false
		for i := range len(localBalances) {
			if localBalances[i] >= split {
				tracef("len(shards)=%v: Local channel "+
					"balance %v can pay %v sats",
					shard, localBalances[i], split)

				localBalances[i] -= split
				tracef("len(shards)=%v: Subtracted "+
					"%v sats from localBalance[%v]=%v",
					shard, split, i, localBalances[i])

				amt -= split
				tracef("len(shards)=%v: Remaining total "+
					"amount amt=%v", shard, amt)

				paid = true
				shard++

				break
			}
		}

		logLocalBalances(shard)

		if amt == 0 {
			tracef("Payment is routable with %v part(s)", shard)

			return true, shard
		}

		if !paid {
			tracef("len(shards)=%v: No channel could pay %v "+
				"sats, halving payment to %v and trying again",
				split/2)

			split /= 2
		} else {
			tracef("len(shards)=%v: Payment was made, trying "+
				"to pay remaining sats %v", shard, amt)

			split = amt
		}
	}

	tracef("Payment is not routable, remaining amount that can't be "+
		"sent: %v sats", amt)

	logLocalBalances(maxParts)

	return false, 0
}

// getPublicationDeadline returns the publication deadline for a swap given the
// unix timestamp. If the timestamp is believed to be in milliseconds, then it
// is converted to seconds.
func getPublicationDeadline(unixTimestamp uint64) time.Time {
	length := len(fmt.Sprintf("%d", unixTimestamp))
	if length >= 13 {
		// Likely a millisecond timestamp
		secs := unixTimestamp / 1000
		nsecs := (unixTimestamp % 1000) * 1e6
		return time.Unix(int64(secs), int64(nsecs))
	} else {
		// Likely a second timestamp
		return time.Unix(int64(unixTimestamp), 0)
	}
}

// ToClientReservations converts a slice of server
// reservations to a slice of client reservations.
func ToClientReservations(
	res []*reservation.Reservation) []*looprpc.ClientReservation {

	var result []*looprpc.ClientReservation
	for _, r := range res {
		result = append(result, toClientReservation(r))
	}

	return result
}

// toClientReservation converts a server reservation to a
// client reservation.
func toClientReservation(
	res *reservation.Reservation) *looprpc.ClientReservation {

	var (
		txid string
		vout uint32
	)
	if res.Outpoint != nil {
		txid = res.Outpoint.Hash.String()
		vout = res.Outpoint.Index
	}

	return &looprpc.ClientReservation{
		ReservationId: res.ID[:],
		State:         string(res.State),
		Amount:        uint64(res.Value),
		TxId:          txid,
		Vout:          vout,
		Expiry:        res.Expiry,
	}
}

// marshalFixedPoint marshals a fixed point from the tap rfqmath package to the
// looprpc package.
func marshalFixedPoint(bigIntFixedPoint *rfqmath.BigIntFixedPoint,
) *looprpc.FixedPoint {

	return &looprpc.FixedPoint{
		Coefficient: bigIntFixedPoint.Coefficient.String(),
		Scale:       uint32(bigIntFixedPoint.Scale),
	}
}

// DiscoverAssets returns available selectors without creating a purchase.
func (s *swapClientServer) DiscoverAssets(ctx context.Context,
	_ *looprpc.DiscoverClientAssetsRequest) (
	*looprpc.DiscoverClientAssetsResponse, error) {

	unavailable := status.Error(codes.Unavailable, "reservation unavailable")
	if s.assetReservationManager == nil {
		return nil, unavailable
	}
	assets, err := s.assetReservationManager.DiscoverAssets(ctx)
	if err != nil {
		return nil, unavailable
	}
	return &looprpc.DiscoverClientAssetsResponse{Assets: assets}, nil
}

func assetReservationResult(r *assetreservation.Reservation, err error) (
	*looprpc.ClientAssetReservation, error) {

	if err != nil {
		return nil, status.Error(codes.Unavailable, "reservation unavailable")
	}
	if r == nil {
		return nil, status.Error(codes.Unavailable, "reservation unavailable")
	}
	result := &looprpc.ClientAssetReservation{
		ReservationId:         bytes.Clone(r.ID[:]),
		State:                 string(r.State),
		AssetId:               bytes.Clone(r.AssetID[:]),
		Amount:                r.Amount,
		AssetFee:              r.Fee,
		CsvDelay:              r.CSVDelay,
		RequiredConfirmations: r.RequiredConfirmations,
		ExecutionDelta:        r.ExecutionDelta,
		ConfirmationHeight:    r.ConfirmationHeight,
		PrepayCredit:          r.PrepayCredit,
		ProofVerified: len(r.ReservationProof) != 0 &&
			(r.State == assetreservation.Ready || r.State == assetreservation.Expired),
		SkipProbe:                   r.SkipProbe,
		MainProbe:                   looprpc.ReservationProbeResult(r.Probes.Main),
		EstimatedPrepayRouteFeeMsat: r.Probes.PrepayFeeMsat,
		MainProbeFeeMsat:            r.Probes.MainFeeMsat,
		ProbeFeeKnown: r.Probes.FeeKnown &&
			r.Probes.Main == assetreservation.ProbeSucceeded,
	}
	if r.GroupKey != ([33]byte{}) {
		result.GroupKey = bytes.Clone(r.GroupKey[:])
		if r.Quote == nil {
			result.AssetId = nil
		}
		result.PaymentAssetId = bytes.Clone(r.Quote.GetGroup().GetPaymentAssetId())
	}
	if !r.Probes.CheckedAt.IsZero() {
		result.ProbesCheckedAt = r.Probes.CheckedAt.Unix()
	}
	if r.FundingOutpoint != nil {
		result.Outpoint = r.FundingOutpoint.String()
	}
	if result.ProofVerified {
		lifetime, err := r.Terms.Lifetime(r.ConfirmationHeight)
		if err != nil {
			return nil, status.Error(codes.Internal, "invalid reservation lifetime")
		}
		result.TimeoutHeight = lifetime.TimeoutHeight
		result.ExecutionCutoff = lifetime.ExecutionCutoff
	}
	if r.Quote != nil {
		hash, err := assetreservation.QuoteHash(r.Quote)
		if err != nil {
			return nil, status.Error(codes.Internal, "invalid saved quote")
		}
		result.QuoteHash = hash[:]
		result.EdgeKey = bytes.Clone(r.Quote.EdgeKey)
		result.PrepayAmountMsat = r.Quote.PrepayAmountMsat
		result.EstimatedMainAmountMsat = r.Quote.EstimatedMainAmountMsat
		result.QuoteExpiresAt = r.Quote.ExpiresAt
	}
	return result, nil
}

// Buy starts an unpaid purchase under a caller-supplied idempotency key.
func (s *swapClientServer) Buy(ctx context.Context,
	req *looprpc.BuyAssetReservationRequest) (*looprpc.ClientAssetReservation,
	error) {

	if s.assetReservationManager == nil {
		return assetReservationResult(nil, errors.New("purchases are disabled"))
	}
	selector, err := assetreservation.ParseAssetSelector(req.GetAssetId(), req.GetGroupKey())
	if err != nil || len(req.GetReservationId()) != 32 {
		return nil, status.Error(codes.InvalidArgument, "invalid purchase request")
	}
	return assetReservationResult(s.assetReservationManager.NewPurchase(
		ctx, assetreservation.ID(req.ReservationId), selector,
		req.Amount, req.SkipProbe,
	))
}

func (s *swapClientServer) resolveAssetReservation(ctx context.Context,
	req *looprpc.ClientAssetReservationSelector) (
	*assetreservation.Reservation, error) {

	if s.assetReservationManager == nil || req == nil {
		return nil, errors.New("missing reservation service or selector")
	}
	switch v := req.Selector.(type) {
	case *looprpc.ClientAssetReservationSelector_ReservationId:
		if len(v.ReservationId) != 32 ||
			assetreservation.ID(v.ReservationId) == (assetreservation.ID{}) {

			return nil, errors.New("invalid reservation ID")
		}
		return s.assetReservationManager.Get(
			ctx, assetreservation.ID(v.ReservationId),
		)

	case *looprpc.ClientAssetReservationSelector_Outpoint:
		point, err := assetreservation.ParseOutpoint(v.Outpoint)
		if err != nil {
			return nil, err
		}
		records, err := s.assetReservationManager.List(
			ctx, assetreservation.StateFilter{},
		)
		if err != nil {
			return nil, err
		}
		for _, r := range records {
			if r.FundingOutpoint != nil && *r.FundingOutpoint == *point {
				return r, nil
			}
		}
	}
	return nil, assetreservation.ErrNotFound
}

// Get returns saved progress; it cannot trigger a new payment.
func (s *swapClientServer) Get(ctx context.Context,
	req *looprpc.ClientAssetReservationSelector) (*looprpc.ClientAssetReservation,
	error) {

	return assetReservationResult(s.resolveAssetReservation(ctx, req))
}

// Approve binds payment to the displayed quote and explicit limits.
func (s *swapClientServer) Approve(ctx context.Context,
	req *looprpc.ApproveAssetReservationRequest) (*looprpc.ClientAssetReservation,
	error) {

	if req == nil || len(req.QuoteHash) != 32 {
		return nil, status.Error(codes.InvalidArgument, "invalid approval")
	}
	r, err := s.resolveAssetReservation(ctx, req.Reservation)
	if err != nil {
		return assetReservationResult(nil, err)
	}
	r, err = s.assetReservationManager.Approve(ctx, r.ID, req)
	// Once consent is durable, a retryable payment or delivery error does
	// not undo approval. Report the saved progress; the worker logs the
	// action error and continues recovery.
	if r != nil {
		switch r.State {
		case assetreservation.PayPrepay, assetreservation.WaitForDelivery,
			assetreservation.VerifyReservation, assetreservation.Ready:

			return assetReservationResult(r, nil)
		}
	}
	return assetReservationResult(r, err)
}

// List returns one bounded page of matching states in stable ID order.
func (s *swapClientServer) List(ctx context.Context,
	req *looprpc.ListClientAssetReservationsRequest) (
	*looprpc.ListClientAssetReservationsResponse, error) {

	if s.assetReservationManager == nil {
		return nil, status.Error(codes.Unavailable, "reservation unavailable")
	}
	if req == nil || req.Limit > 1000 ||
		(len(req.AfterId) != 0 && len(req.AfterId) != 32) {

		return nil, status.Error(codes.InvalidArgument, "invalid reservation page")
	}
	filter := assetreservation.StateFilter{
		State: fsm.StateType(req.State), ActiveOnly: req.ActiveOnly,
	}
	if err := filter.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	records, err := s.assetReservationManager.List(ctx, filter)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "reservation unavailable")
	}
	slices.SortFunc(records, func(a, b *assetreservation.Reservation) int {
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	limit := req.Limit
	if limit == 0 {
		limit = 100
	}
	result := &looprpc.ListClientAssetReservationsResponse{}
	for _, r := range records {
		if bytes.Compare(r.ID[:], req.AfterId) <= 0 {
			continue
		}
		if len(result.Reservations) == int(limit) {
			last := result.Reservations[len(result.Reservations)-1]
			result.NextAfterId = bytes.Clone(last.ReservationId)
			break
		}
		value, err := assetReservationResult(r, nil)
		if err != nil {
			return nil, err
		}
		result.Reservations = append(result.Reservations, value)
	}
	return result, nil
}
