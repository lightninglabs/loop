package loopd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop"
	assetreservation "github.com/lightninglabs/loop/assets/reservation"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/instantout"
	"github.com/lightninglabs/loop/labels"
	"github.com/lightninglabs/loop/liquidity"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/loopin"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/swapserverrpc"
	mock_lnd "github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var (
	testnetAddr, _ = btcaddr.NewAddressScriptHash(
		[]byte{123}, &chaincfg.TestNet3Params,
	)

	mainnetAddr, _ = btcaddr.NewAddressScriptHash(
		[]byte{123}, &chaincfg.MainNetParams,
	)

	nodepubkeyAddr, _ = btcaddr.DecodeAddress(
		mock_lnd.NewMockLnd().NodePubkey, &chaincfg.MainNetParams,
	)

	// Anyone can spend a pay-to-anchor output.
	payToAnchorAddr, _ = btcaddr.DecodeAddress(
		"bc1pfeessrawgf", &chaincfg.MainNetParams,
	)

	chanID1 = lnwire.NewShortChanIDFromInt(1)
	chanID2 = lnwire.NewShortChanIDFromInt(2)
	chanID3 = lnwire.NewShortChanIDFromInt(3)
	chanID4 = lnwire.NewShortChanIDFromInt(4)

	peer1 = route.Vertex{1}
	peer2 = route.Vertex{2}

	channel1 = lndclient.ChannelInfo{
		Active:        false,
		ChannelID:     chanID1.ToUint64(),
		PubKeyBytes:   peer1,
		LocalBalance:  10000,
		RemoteBalance: 0,
		Capacity:      10000,
	}

	channel2 = lndclient.ChannelInfo{
		Active:        true,
		ChannelID:     chanID2.ToUint64(),
		PubKeyBytes:   peer2,
		LocalBalance:  10000,
		RemoteBalance: 0,
		Capacity:      10000,
	}

	channel3 = lndclient.ChannelInfo{
		Active:        true,
		ChannelID:     chanID3.ToUint64(),
		PubKeyBytes:   peer2,
		LocalBalance:  10000,
		RemoteBalance: 0,
		Capacity:      10000,
	}

	channel4 = lndclient.ChannelInfo{
		Active:        true,
		ChannelID:     chanID4.ToUint64(),
		PubKeyBytes:   peer2,
		LocalBalance:  1000,
		RemoteBalance: 0,
		Capacity:      1000,
	}
)

// TestInstantOutRequiresMaxSwapFee verifies that the RPC rejects an omitted
// fee cap before initiating the swap.
func TestInstantOutRequiresMaxSwapFee(t *testing.T) {
	server := &swapClientServer{
		instantOutManager: instantout.NewInstantOutManager(nil, 0),
	}

	_, err := server.InstantOut(t.Context(), &looprpc.InstantOutRequest{})
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "maximum swap fee must be specified")
}

// TestValidateConfTarget tests all failure and success cases for our conf
// target validation function, including the case where we replace a zero
// target with the default provided.
func TestValidateConfTarget(t *testing.T) {
	const (
		// Various input confirmation values for tests.
		zeroConf int32 = 0
		oneConf  int32 = 1
		twoConf  int32 = 2
		fiveConf int32 = 5

		// defaultConf is the default confirmation target we use for
		// all tests.
		defaultConf = 6
	)

	tests := []struct {
		name           string
		confTarget     int32
		expectedTarget int32
		expectErr      bool
	}{
		{
			name:           "zero conf, get default",
			confTarget:     zeroConf,
			expectedTarget: defaultConf,
			expectErr:      false,
		},
		{
			name:       "one conf, get error",
			confTarget: oneConf,
			expectErr:  true,
		},
		{
			name:           "two conf, ok",
			confTarget:     twoConf,
			expectedTarget: twoConf,
			expectErr:      false,
		},
		{
			name:           "five conf, ok",
			confTarget:     fiveConf,
			expectedTarget: fiveConf,
			expectErr:      false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target, err := validateConfTarget(
				test.confTarget, defaultConf,
			)

			if test.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, test.expectedTarget, target)
		})
	}
}

// TestValidateLoopInRequest tests validation of loop in requests.
func TestValidateLoopInRequest(t *testing.T) {
	tests := []struct {
		name               string
		amount             int64
		numDeposits        uint32
		external           bool
		confTarget         int32
		autoSelectDeposits bool
		expectErr          bool
		expectedTarget     int32
	}{
		{
			name:           "external and htlc conf set",
			amount:         100_000,
			external:       true,
			confTarget:     1,
			expectErr:      true,
			expectedTarget: 0,
		},
		{
			name:           "external and no conf",
			amount:         100_000,
			external:       true,
			confTarget:     0,
			expectErr:      false,
			expectedTarget: 0,
		},
		{
			name:           "not external, zero conf",
			amount:         100_000,
			external:       false,
			confTarget:     0,
			expectErr:      false,
			expectedTarget: loop.DefaultHtlcConfTarget,
		},
		{
			name:           "not external, bad conf",
			amount:         100_000,
			external:       false,
			confTarget:     1,
			expectErr:      true,
			expectedTarget: 0,
		},
		{
			name:           "not external, ok conf",
			amount:         100_000,
			external:       false,
			confTarget:     5,
			expectErr:      false,
			expectedTarget: 5,
		},
		{
			name:           "not external, amount no deposit",
			amount:         100_000,
			numDeposits:    0,
			external:       false,
			expectErr:      false,
			expectedTarget: loop.DefaultHtlcConfTarget,
		},
		{
			name:        "not external, deposit no amount",
			amount:      100_000,
			numDeposits: 1,
			external:    false,
			expectErr:   false,
		},

		{
			name:        "not external, deposit fractional amount",
			amount:      100_000,
			numDeposits: 1,
			external:    false,
			expectErr:   false,
		},
		{
			name:               "amount with deposit coin select",
			amount:             100_000,
			autoSelectDeposits: true,
			external:           false,
			expectErr:          false,
		},
		{
			name:               "amount with deposit coin select",
			numDeposits:        1,
			autoSelectDeposits: true,
			external:           false,
			expectErr:          true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			external := test.external
			conf, err := validateLoopInRequest(
				test.confTarget, external, test.numDeposits,
				btcutil.Amount(test.amount),
				test.autoSelectDeposits,
			)

			if test.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, test.expectedTarget, conf)
		})
	}
}

// TestStaticAddressLoopInRejectsReservedLabel verifies that external static
// loop-in requests still reject reserved autoloop labels at the RPC boundary.
func TestStaticAddressLoopInRejectsReservedLabel(t *testing.T) {
	logger := btclog.NewSLogger(
		btclog.NewDefaultHandler(os.Stdout),
	)
	setLogger(logger.SubSystem(Subsystem))

	server := &swapClientServer{}

	_, err := server.StaticAddressLoopIn(
		t.Context(), &looprpc.StaticAddressLoopInRequest{
			Label: labels.AutoloopLabel(swap.TypeIn),
		},
	)
	require.ErrorContains(t, err, labels.ErrReservedPrefix.Error())
}

// TestSetLiquidityParamsRejectsStaticAutoloopWithoutExperimental verifies that
// users must restart loopd with --experimental before enabling static-address
// autoloop.
func TestSetLiquidityParamsRejectsStaticAutoloopWithoutExperimental(
	t *testing.T) {

	server := &swapClientServer{
		config: &Config{},
	}

	_, err := server.SetLiquidityParams(
		t.Context(), &looprpc.SetLiquidityParamsRequest{
			Parameters: &looprpc.LiquidityParameters{
				LoopInSource: looprpc.
					LoopInSource_LOOP_IN_SOURCE_STATIC_ADDRESS,
			},
		},
	)
	require.Error(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "--experimental")
}

// TestStaticAddressLoopInTimestamp verifies that zero timestamps are omitted
// from static loop-in responses instead of passing a zero time to UnixNano.
func TestStaticAddressLoopInTimestamp(t *testing.T) {
	require.Zero(t, staticAddressLoopInTimestamp(time.Time{}))

	timestamp := time.Unix(1_234, 567).UTC()
	require.Equal(
		t, timestamp.UnixNano(),
		staticAddressLoopInTimestamp(timestamp),
	)
}

// TestStaticAddressLoopInSwapServerCost verifies that static loop-in server
// costs are only reported once the invoice payment was received. Timeout path
// costs are not persisted today, so they are intentionally not estimated here.
func TestStaticAddressLoopInSwapServerCost(t *testing.T) {
	const quoteFee = btcutil.Amount(1_234)

	tests := []struct {
		name       string
		state      fsm.StateType
		wantServer int64
	}{
		{
			name:  "pending before payment",
			state: loopin.SignHtlcTx,
		},
		{
			name:       "payment received",
			state:      loopin.PaymentReceived,
			wantServer: int64(quoteFee),
		},
		{
			name:       "succeeded",
			state:      loopin.Succeeded,
			wantServer: int64(quoteFee),
		},
		{
			name:       "succeeded transition failed",
			state:      loopin.SucceededTransitioningFailed,
			wantServer: int64(quoteFee),
		},
		{
			name:  "timeout swept",
			state: loopin.HtlcTimeoutSwept,
		},
		{
			name:  "failed",
			state: loopin.Failed,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			swap := &loopin.StaticAddressLoopIn{
				QuotedSwapFee: quoteFee,
			}
			swap.SetState(test.state)

			costServer := staticAddressLoopInSwapServerCost(swap)

			require.Equal(t, test.wantServer, costServer)
		})
	}
}

// TestListStaticAddressSwapsPopulatesTimingAndCosts verifies that the RPC
// response maps stored static loop-in timing fields and cost fields.
func TestListStaticAddressSwapsPopulatesTimingAndCosts(t *testing.T) {
	ctx := t.Context()
	lnd := mock_lnd.NewMockLnd()

	const (
		paymentRequestAmount = btcutil.Amount(50_000)
		quotedSwapFee        = btcutil.Amount(1_234)
		onchainCost          = btcutil.Amount(1_550)
		depositValue         = btcutil.Amount(51_234)
		depositConfHeight    = int64(590)
		staticAddressExpiry  = uint32(25)
	)

	_, swapInvoice, err := lnd.Client.AddInvoice(
		ctx, &invoicesrpc.AddInvoiceData{
			Value: lnwire.NewMSatFromSatoshis(paymentRequestAmount),
		},
	)
	require.NoError(t, err)

	swapHash := lntypes.Hash{1, 2, 3}
	depositID := deposit.ID{4, 5, 6}
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{7, 8, 9},
		Index: 1,
	}
	testDeposit := &deposit.Deposit{
		ID:                 depositID,
		OutPoint:           depositOutpoint,
		Value:              depositValue,
		ConfirmationHeight: depositConfHeight,
		SwapHash:           &swapHash,
		OnchainCost: deposit.OnchainCost{
			Amount: onchainCost,
			Status: deposit.OnchainCostKnown,
		},
	}
	testDeposit.SetState(deposit.LoopedIn)

	_, clientPubkey := mock_lnd.CreateKey(1)
	_, serverPubkey := mock_lnd.CreateKey(2)
	staticAddressParams := &script.Parameters{
		ID:           1,
		ClientPubkey: clientPubkey,
		ServerPubkey: serverPubkey,
		Expiry:       staticAddressExpiry,
		PkScript:     []byte("pkscript"),
	}
	testDeposit.AddressParams = staticAddressParams

	initiationTime := time.Unix(1_234, 567).UTC()
	lastUpdateTime := time.Unix(2_345, 678).UTC()
	staticLoopIn := &loopin.StaticAddressLoopIn{
		SwapHash:         swapHash,
		SwapInvoice:      swapInvoice,
		InitiationTime:   initiationTime,
		LastUpdateTime:   lastUpdateTime,
		QuotedSwapFee:    quotedSwapFee,
		DepositOutpoints: []string{depositOutpoint.String()},
		Deposits:         []*deposit.Deposit{testDeposit},
	}
	staticLoopIn.SetState(loopin.Succeeded)

	depositStore := &mockDepositStore{
		byOutpoint: map[string]*deposit.Deposit{
			depositOutpoint.String(): testDeposit,
		},
	}
	depositMgr := deposit.NewManager(&deposit.ManagerConfig{
		Store: depositStore,
	})

	staticLoopInMgr, err := loopin.NewManager(&loopin.Config{
		Store: &mockStaticAddressLoopInStore{
			swaps: []*loopin.StaticAddressLoopIn{staticLoopIn},
		},
		DepositManager: depositMgr,
	}, 1)
	require.NoError(t, err)

	addrStore := &mockAddressStore{
		params: []*script.Parameters{staticAddressParams},
	}
	addrMgr, err := address.NewManager(&address.ManagerConfig{
		Store:       addrStore,
		WalletKit:   lnd.WalletKit,
		ChainParams: lnd.ChainParams,
	}, 1)
	require.NoError(t, err)
	expectedStaticAddress, err := addrMgr.GetTaprootAddress(
		staticAddressParams.ClientPubkey,
		staticAddressParams.ServerPubkey,
		int64(staticAddressParams.Expiry),
	)
	require.NoError(t, err)

	staticAddressParams.PkScript, err = txscript.PayToAddrScript(
		expectedStaticAddress,
	)
	require.NoError(t, err)

	server := &swapClientServer{
		network:              lndclient.NetworkTestnet,
		lnd:                  &lnd.LndServices,
		staticAddressManager: addrMgr,
		depositManager:       depositMgr,
		staticLoopInManager:  staticLoopInMgr,
	}
	resp, err := server.ListStaticAddressSwaps(
		ctx, &looprpc.ListStaticAddressSwapsRequest{},
	)
	require.NoError(t, err)
	require.Len(t, resp.Swaps, 1)

	swap := resp.Swaps[0]
	require.Equal(t, swapHash[:], swap.SwapHash)
	require.Equal(t, []string{depositOutpoint.String()}, swap.DepositOutpoints)
	require.Equal(
		t, looprpc.StaticAddressLoopInSwapState_SUCCEEDED, swap.State,
	)
	require.Equal(t, int64(depositValue), swap.SwapAmountSatoshis)
	require.Equal(
		t, int64(paymentRequestAmount), swap.PaymentRequestAmountSatoshis,
	)
	require.Equal(t, initiationTime.UnixNano(), swap.InitiationTime)
	require.Equal(t, lastUpdateTime.UnixNano(), swap.LastUpdateTime)
	require.Equal(t, int64(quotedSwapFee), swap.CostServer)
	require.Equal(t, int64(onchainCost), swap.CostOnchain)
	require.Equal(
		t, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_COMPLETE,
		swap.CostOnchainStatus,
	)
	require.Zero(t, swap.CostOffchain)
	require.Len(t, swap.Deposits, 1)

	rpcDeposit := swap.Deposits[0]
	require.Equal(t, depositID[:], rpcDeposit.Id)
	require.Equal(t, depositOutpoint.String(), rpcDeposit.Outpoint)
	require.Equal(t, int64(depositValue), rpcDeposit.Value)
	require.Equal(t, depositConfHeight, rpcDeposit.ConfirmationHeight)
	require.Equal(t, swapHash[:], rpcDeposit.SwapHash)
	require.Equal(t, looprpc.DepositState_LOOPED_IN, rpcDeposit.State)
	require.Equal(t, expectedStaticAddress.String(), rpcDeposit.StaticAddress)
	require.Equal(
		t, depositConfHeight+int64(staticAddressExpiry)-600,
		rpcDeposit.BlocksUntilExpiry,
	)
	require.Equal(t, int64(onchainCost), rpcDeposit.CostOnchain)
	require.Equal(
		t, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_COMPLETE,
		rpcDeposit.CostOnchainStatus,
	)

	// A deposit whose cost is unknown makes the swap's cost unknown, and
	// one whose cost hasn't been determined yet makes it pending.
	for _, test := range []struct {
		cost   deposit.OnchainCost
		status looprpc.OnchainCostStatus
	}{
		{
			cost: deposit.OnchainCost{
				Status: deposit.OnchainCostUnknown,
			},
			status: looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_UNKNOWN,
		},
		{
			status: looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_PENDING,
		},
	} {
		testDeposit.OnchainCost = test.cost
		resp, err = server.ListStaticAddressSwaps(
			ctx, &looprpc.ListStaticAddressSwapsRequest{},
		)
		require.NoError(t, err)
		require.Len(t, resp.Swaps, 1)
		require.Zero(t, resp.Swaps[0].CostOnchain)
		require.Equal(t, test.status, resp.Swaps[0].CostOnchainStatus)
		require.Zero(t, resp.Swaps[0].Deposits[0].CostOnchain)
		require.Equal(
			t, test.status,
			resp.Swaps[0].Deposits[0].CostOnchainStatus,
		)
	}
}

// TestListStaticAddressSwapsOnchainCostOfReusedDeposits tests that deposits
// that a failed swap gave back and a later swap spent only count for the later
// swap, and that a partial cost reports its known part.
func TestListStaticAddressSwapsOnchainCostOfReusedDeposits(t *testing.T) {
	ctx := t.Context()
	lnd := mock_lnd.NewMockLnd()
	addrParams, _ := newTestStaticAddressParams(t)

	newInvoice := func() string {
		_, invoice, err := lnd.Client.AddInvoice(
			ctx, &invoicesrpc.AddInvoiceData{
				Value: lnwire.NewMSatFromSatoshis(50_000),
			},
		)
		require.NoError(t, err)

		return invoice
	}

	failedHash := lntypes.Hash{1}
	succeededHash := lntypes.Hash{2}

	// Both deposits were first selected by the failed swap and then
	// spent by the succeeded one, so they are mapped to it.
	walletDeposit := &deposit.Deposit{
		ID: deposit.ID{1},
		OutPoint: wire.OutPoint{
			Hash: chainhash.Hash{1},
		},
		Value:         100_000,
		SwapHash:      &succeededHash,
		AddressParams: addrParams,
		OnchainCost: deposit.OnchainCost{
			Amount: 900,
			Status: deposit.OnchainCostKnown,
		},
	}
	walletDeposit.SetState(deposit.LoopedIn)

	externalDeposit := &deposit.Deposit{
		ID: deposit.ID{2},
		OutPoint: wire.OutPoint{
			Hash: chainhash.Hash{2},
		},
		Value:         200_000,
		SwapHash:      &succeededHash,
		AddressParams: addrParams,
		OnchainCost: deposit.OnchainCost{
			Status: deposit.OnchainCostUnknown,
		},
	}
	externalDeposit.SetState(deposit.LoopedIn)

	outpoints := []string{
		walletDeposit.OutPoint.String(),
		externalDeposit.OutPoint.String(),
	}
	failed := &loopin.StaticAddressLoopIn{
		SwapHash:         failedHash,
		SwapInvoice:      newInvoice(),
		DepositOutpoints: outpoints,
	}
	failed.SetState(loopin.Failed)

	succeeded := &loopin.StaticAddressLoopIn{
		SwapHash:         succeededHash,
		SwapInvoice:      newInvoice(),
		DepositOutpoints: outpoints,
		Deposits: []*deposit.Deposit{
			walletDeposit, externalDeposit,
		},
	}
	succeeded.SetState(loopin.Succeeded)

	depositMgr := deposit.NewManager(&deposit.ManagerConfig{
		Store: &mockDepositStore{
			byOutpoint: map[string]*deposit.Deposit{
				outpoints[0]: walletDeposit,
				outpoints[1]: externalDeposit,
			},
		},
	})
	staticLoopInMgr, err := loopin.NewManager(&loopin.Config{
		Store: &mockStaticAddressLoopInStore{
			swaps: []*loopin.StaticAddressLoopIn{
				failed, succeeded,
			},
		},
		DepositManager: depositMgr,
	}, 1)
	require.NoError(t, err)

	addrMgr, err := address.NewManager(&address.ManagerConfig{
		Store: &mockAddressStore{
			params: []*script.Parameters{addrParams},
		},
		WalletKit:   lnd.WalletKit,
		ChainParams: lnd.ChainParams,
	}, 1)
	require.NoError(t, err)

	server := &swapClientServer{
		network:              lndclient.NetworkTestnet,
		lnd:                  &lnd.LndServices,
		staticAddressManager: addrMgr,
		depositManager:       depositMgr,
		staticLoopInManager:  staticLoopInMgr,
	}
	resp, err := server.ListStaticAddressSwaps(
		ctx, &looprpc.ListStaticAddressSwapsRequest{},
	)
	require.NoError(t, err)
	require.Len(t, resp.Swaps, 2)

	bySwap := make(map[lntypes.Hash]*looprpc.StaticAddressLoopInSwap)
	for _, swap := range resp.Swaps {
		hash, err := lntypes.MakeHash(swap.SwapHash)
		require.NoError(t, err)
		bySwap[hash] = swap
	}

	require.Zero(t, bySwap[failedHash].CostOnchain)
	require.Equal(
		t, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_UNKNOWN,
		bySwap[failedHash].CostOnchainStatus,
	)
	require.Equal(t, int64(900), bySwap[succeededHash].CostOnchain)
	require.Equal(
		t, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_PARTIAL,
		bySwap[succeededHash].CostOnchainStatus,
	)

	// The deposits report their own cost.
	depositsResp, err := server.ListStaticAddressDeposits(
		ctx, &looprpc.ListStaticAddressDepositsRequest{
			Outpoints: outpoints,
		},
	)
	require.NoError(t, err)
	require.Len(t, depositsResp.FilteredDeposits, 2)
	byOutpoint := make(map[string]*looprpc.Deposit)
	for _, d := range depositsResp.FilteredDeposits {
		require.NotEmpty(t, d.StaticAddress)
		byOutpoint[d.Outpoint] = d
	}
	require.Equal(t, int64(900), byOutpoint[outpoints[0]].CostOnchain)
	require.Equal(
		t, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_COMPLETE,
		byOutpoint[outpoints[0]].CostOnchainStatus,
	)
	require.Zero(t, byOutpoint[outpoints[1]].CostOnchain)
	require.Equal(
		t, looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_UNKNOWN,
		byOutpoint[outpoints[1]].CostOnchainStatus,
	)
}

// TestToClientWithdrawalDeposit tests that the deposits of a withdrawal report
// their on-chain cost.
func TestToClientWithdrawalDeposit(t *testing.T) {
	tests := []struct {
		name   string
		cost   deposit.OnchainCost
		amount int64
		status looprpc.OnchainCostStatus
	}{
		{
			name: "known",
			cost: deposit.OnchainCost{
				Amount: 700, Status: deposit.OnchainCostKnown,
			},
			amount: 700,
			status: looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_COMPLETE,
		},
		{
			name: "unknown",
			cost: deposit.OnchainCost{
				Status: deposit.OnchainCostUnknown,
			},
			status: looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_UNKNOWN,
		},
		{
			name:   "not determined yet",
			status: looprpc.OnchainCostStatus_ONCHAIN_COST_STATUS_PENDING,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := &deposit.Deposit{
				ID: deposit.ID{1},
				OutPoint: wire.OutPoint{
					Hash: chainhash.Hash{2}, Index: 1,
				},
				Value:       100_000,
				OnchainCost: test.cost,
			}
			d.SetState(deposit.Withdrawn)

			rpcDeposit := toClientWithdrawalDeposit(d)
			require.Equal(t, d.ID[:], rpcDeposit.Id)
			require.Equal(t, d.OutPoint.String(), rpcDeposit.Outpoint)
			require.Equal(t, int64(100_000), rpcDeposit.Value)
			require.Equal(
				t, looprpc.DepositState_WITHDRAWN,
				rpcDeposit.State,
			)
			require.Equal(t, test.amount, rpcDeposit.CostOnchain)
			require.Equal(t, test.status, rpcDeposit.CostOnchainStatus)
		})
	}
}

// TestStaticAddressLoopInSwapInfoOnchainCost tests that the generic swap
// representation reports the on-chain cost of a static loop-in's deposits: a
// partial or pending cost as its known part and an unknown cost as zero.
func TestStaticAddressLoopInSwapInfoOnchainCost(t *testing.T) {
	tests := []struct {
		name  string
		costs []deposit.OnchainCost
		want  int64
	}{
		{
			name: "known",
			costs: []deposit.OnchainCost{{
				Amount: 700, Status: deposit.OnchainCostKnown,
			}},
			want: 700,
		},
		{
			name: "partial",
			costs: []deposit.OnchainCost{
				{Amount: 700, Status: deposit.OnchainCostKnown},
				{Status: deposit.OnchainCostUnknown},
			},
			want: 700,
		},
		{
			name: "unknown",
			costs: []deposit.OnchainCost{{
				Status: deposit.OnchainCostUnknown,
			}},
		},
		{
			name:  "not determined yet",
			costs: []deposit.OnchainCost{{}},
		},
		{
			name: "one not determined yet",
			costs: []deposit.OnchainCost{
				{Amount: 700, Status: deposit.OnchainCostKnown},
				{},
			},
			want: 700,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, staticLoopIn := newGenericStaticLoopInServer(t)

			template := staticLoopIn.Deposits[0]
			staticLoopIn.Deposits = nil
			for i, cost := range test.costs {
				d := &deposit.Deposit{
					OutPoint: wire.OutPoint{
						Hash:  template.Hash,
						Index: uint32(i),
					},
					Value:       template.Value,
					OnchainCost: cost,
				}
				d.SetState(deposit.LoopedIn)
				staticLoopIn.Deposits = append(
					staticLoopIn.Deposits, d,
				)
			}

			loopSwap, err := server.staticAddressLoopInSwapInfo(
				t.Context(), staticLoopIn,
			)
			require.NoError(t, err)
			require.Equal(
				t, btcutil.Amount(test.want),
				loopSwap.Cost.Onchain,
			)

			rpcSwap, err := server.marshallSwap(
				t.Context(), loopSwap,
			)
			require.NoError(t, err)
			require.Equal(t, test.want, rpcSwap.CostOnchain)
		})
	}
}

// TestStaticAddressLoopInMarshallUsesStaticTypeAndP2WSH protects the RPC
// mapping invariant that static loop-ins expose their static type, static
// state, and P2WSH HTLC address without leaking a taproot HTLC address.
func TestStaticAddressLoopInMarshallUsesStaticTypeAndP2WSH(t *testing.T) {
	server := &swapClientServer{}
	loopSwap := &loop.SwapInfo{
		SwapStateData: loopdb.SwapStateData{
			State: loopdb.StateInitiated,
		},
		SwapContract: loopdb.SwapContract{
			InitiationTime: time.Now(),
		},
		LastUpdate:               time.Now(),
		SwapHash:                 lntypes.Hash{1},
		SwapType:                 swap.TypeStaticAddressLoopIn,
		StaticAddressLoopInState: loopin.SignHtlcTx,
		HtlcAddressP2WSH:         testnetAddr,
	}

	rpcSwap, err := server.marshallSwap(t.Context(), loopSwap)
	require.NoError(t, err)
	require.Equal(t, looprpc.SwapType_STATIC_LOOP_IN, rpcSwap.Type)
	require.Equal(
		t, looprpc.StaticAddressLoopInSwapState_SIGN_HTLC_TX,
		rpcSwap.GetStaticLoopInState(),
	)
	require.Equal(t, looprpc.SwapState_INITIATED, rpcSwap.State)
	require.Equal(t, testnetAddr.EncodeAddress(), rpcSwap.HtlcAddressP2Wsh)
	require.Empty(t, rpcSwap.HtlcAddressP2Tr)
}

// TestStaticAddressLoopInMarshallFailuresLeaveLegacyFieldsDefault asserts that
// static loop-in failures keep default legacy fields while preserving the
// precise static state.
func TestStaticAddressLoopInMarshallFailuresLeaveLegacyFieldsDefault(
	t *testing.T) {

	tests := []struct {
		name            string
		state           fsm.StateType
		wantStaticState looprpc.StaticAddressLoopInSwapState
	}{
		{
			name:  "failed",
			state: loopin.Failed,
			wantStaticState: looprpc.
				StaticAddressLoopInSwapState_FAILED_STATIC_ADDRESS_SWAP,
		},
		{
			name:  "succeeded transitioning failed",
			state: loopin.SucceededTransitioningFailed,
			wantStaticState: looprpc.
				StaticAddressLoopInSwapState_SUCCEEDED_TRANSITIONING_FAILED,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, staticLoopIn := newGenericStaticLoopInServer(t)
			staticLoopIn.SetState(test.state)
			loopSwap, err := server.staticAddressLoopInSwapInfo(
				t.Context(), staticLoopIn,
			)
			require.NoError(t, err)

			rpcSwap, err := server.marshallSwap(t.Context(), loopSwap)

			require.NoError(t, err)
			require.Equal(t, looprpc.SwapState_INITIATED, rpcSwap.State)
			require.Equal(
				t, looprpc.FailureReason_FAILURE_REASON_NONE,
				rpcSwap.FailureReason,
			)
			require.Equal(
				t, test.wantStaticState,
				rpcSwap.GetStaticLoopInState(),
			)
		})
	}
}

// TestStaticAddressLoopInMarshallRejectsMissingHtlcAddress protects the
// fail-closed HTLC-address invariant for static loop-ins missing the P2WSH
// address required by the client-facing RPC representation.
func TestStaticAddressLoopInMarshallRejectsMissingHtlcAddress(t *testing.T) {
	_, taprootAddress := newTestStaticAddressParams(t)
	server := &swapClientServer{}
	loopSwap := &loop.SwapInfo{
		SwapStateData: loopdb.SwapStateData{
			State: loopdb.StateInitiated,
		},
		SwapContract: loopdb.SwapContract{
			InitiationTime: time.Now(),
		},
		LastUpdate:               time.Now(),
		SwapHash:                 lntypes.Hash{1},
		SwapType:                 swap.TypeStaticAddressLoopIn,
		StaticAddressLoopInState: loopin.SignHtlcTx,
		HtlcAddressP2TR:          taprootAddress,
	}

	_, err := server.marshallSwap(t.Context(), loopSwap)
	require.ErrorContains(t, err, "missing static address loop-in P2WSH HTLC address")
}

// TestStaticAddressLoopInSwapInfoFailsClosedWhenHtlcKeysMissing protects the
// HTLC-address construction invariant that missing cooperative keys must not
// produce monitorable swap info.
func TestStaticAddressLoopInSwapInfoFailsClosedWhenHtlcKeysMissing(t *testing.T) {
	server, staticLoopIn := newGenericStaticLoopInServer(t)
	staticLoopIn.ClientPubkey = nil

	_, err := server.staticAddressLoopInSwapInfo(t.Context(), staticLoopIn)
	require.ErrorContains(
		t, err, "missing static address loop-in client HTLC key",
	)
}

// TestMonitorSnapshotIncludesStaticAddressLoopIns protects the monitor snapshot
// invariant that pending static loop-ins are included alongside cached generic
// swaps with their static state and swap-specific HTLC address.
func TestMonitorSnapshotIncludesStaticAddressLoopIns(t *testing.T) {
	ctx := t.Context()
	server, staticLoopIn := newGenericStaticLoopInServer(t)

	pendingSwaps, completedSwaps := server.monitorCachedSwaps()
	err := server.appendStaticAddressLoopInMonitorSnapshot(
		ctx, &pendingSwaps, &completedSwaps,
	)
	require.NoError(t, err)
	require.Empty(t, completedSwaps)
	require.Len(t, pendingSwaps, 1)
	require.Equal(t, staticLoopIn.SwapHash, pendingSwaps[0].SwapHash)
	require.Equal(t, swap.TypeStaticAddressLoopIn, pendingSwaps[0].SwapType)
	require.Equal(
		t, staticLoopIn.GetState(),
		pendingSwaps[0].StaticAddressLoopInState,
	)
	assertStaticLoopInUsesSwapHtlcAddress(t, staticLoopIn, pendingSwaps[0])
}

// TestMonitorSnapshotIncludesFinalStaticAddressLoopIns protects the monitor
// snapshot invariant that exact final static loop-in states are completed swaps.
func TestMonitorSnapshotIncludesFinalStaticAddressLoopIns(t *testing.T) {
	server, staticLoopIn := newGenericStaticLoopInServer(t)
	staticLoopIn.SetState(loopin.Succeeded)

	pendingSwaps, completedSwaps := server.monitorCachedSwaps()
	err := server.appendStaticAddressLoopInMonitorSnapshot(
		t.Context(), &pendingSwaps, &completedSwaps,
	)

	require.NoError(t, err)
	require.Empty(t, pendingSwaps)
	require.Len(t, completedSwaps, 1)
}

// swapDepositsFunc is a swap deposit store backed by a function.
type swapDepositsFunc func(context.Context, lntypes.Hash) ([]*deposit.Deposit,
	error)

// DepositsForSwap calls the function.
func (f swapDepositsFunc) DepositsForSwap(ctx context.Context,
	swapHash lntypes.Hash) ([]*deposit.Deposit, error) {

	return f(ctx, swapHash)
}

// TestStaticLoopInStatusUpdaterUsesSwapHtlcAddress protects the live-update
// invariant that static loop-in status events derive the HTLC address from the
// swap, not from reusable static address parameters.
func TestStaticLoopInStatusUpdaterUsesSwapHtlcAddress(t *testing.T) {
	ctx := t.Context()
	_, staticLoopIn := newGenericStaticLoopInServer(t)
	statusChan := make(chan loop.SwapInfo, 1)
	updater := newStaticLoopInStatusUpdater(
		statusChan, ctx, &chaincfg.TestNet3Params,
		swapDepositsFunc(func(context.Context, lntypes.Hash) (
			[]*deposit.Deposit, error) {

			return nil, nil
		}),
	)

	err := updater.sendUpdate(ctx, staticLoopIn)
	require.NoError(t, err)
	swapInfo := <-statusChan
	assertStaticLoopInUsesSwapHtlcAddress(t, staticLoopIn, swapInfo)
}

// TestStaticLoopInStatusUpdaterOnchainCost tests that live static loop-in
// updates report the on-chain cost of the deposits mapped to the swap, not of
// the deposits the swap holds in memory.
func TestStaticLoopInStatusUpdaterOnchainCost(t *testing.T) {
	logger := btclog.NewSLogger(
		btclog.NewDefaultHandler(os.Stdout),
	)
	setLogger(logger.SubSystem(Subsystem))

	knownDeposit := func(state fsm.StateType,
		amount btcutil.Amount) *deposit.Deposit {

		d := &deposit.Deposit{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}},
			Value:    51_000,
			OnchainCost: deposit.OnchainCost{
				Amount: amount,
				Status: deposit.OnchainCostKnown,
			},
		}
		d.SetState(state)

		return d
	}

	tests := []struct {
		name     string
		state    fsm.StateType
		inMemory []*deposit.Deposit
		mapped   []*deposit.Deposit
		err      error
		want     btcutil.Amount
	}{
		{
			// The swap gave its deposits back and a later swap
			// spent them, so they are mapped to the later swap.
			name:  "deposits taken by another swap",
			state: loopin.Failed,
			inMemory: []*deposit.Deposit{
				knownDeposit(deposit.LoopedIn, 900),
			},
		},
		{
			// The swap loaded its deposits before their cost was
			// determined.
			name:     "cost determined later",
			state:    loopin.PaymentReceived,
			inMemory: []*deposit.Deposit{{Value: 51_000}},
			mapped: []*deposit.Deposit{
				knownDeposit(deposit.LoopedIn, 700),
			},
			want: 700,
		},
		{
			name:  "loading the deposits fails",
			state: loopin.PaymentReceived,
			inMemory: []*deposit.Deposit{
				knownDeposit(deposit.LoopedIn, 900),
			},
			err: errors.New("db unavailable"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			_, staticLoopIn := newGenericStaticLoopInServer(t)
			staticLoopIn.SetState(test.state)
			staticLoopIn.Deposits = test.inMemory

			statusChan := make(chan loop.SwapInfo, 1)
			updater := newStaticLoopInStatusUpdater(
				statusChan, ctx, &chaincfg.TestNet3Params,
				swapDepositsFunc(func(_ context.Context,
					swapHash lntypes.Hash) (
					[]*deposit.Deposit, error) {

					require.Equal(
						t, staticLoopIn.SwapHash,
						swapHash,
					)

					return test.mapped, test.err
				}),
			)

			err := updater.sendUpdate(ctx, staticLoopIn)
			require.NoError(t, err)
			swapInfo := <-statusChan
			require.Equal(t, test.want, swapInfo.Cost.Onchain)
		})
	}
}

// TestMonitorSuppressesStaticAddressLoopInSnapshotLiveDuplicate protects the
// monitor race invariant that live static loop-in updates arriving during the
// initial snapshot are deduplicated without dropping newer progress. Updates
// are ordered by their ids, not their times: an update stored in local time
// before the times were stored in UTC can read back later than a newer update.
func TestMonitorSuppressesStaticAddressLoopInSnapshotLiveDuplicate(t *testing.T) {
	logger := btclog.NewSLogger(
		btclog.NewDefaultHandler(os.Stdout),
	)
	setLogger(logger.SubSystem(Subsystem))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mainCtx, mainCancel := context.WithCancel(t.Context())
	defer mainCancel()
	server, staticLoopIn, store := newGenericStaticLoopInServerWithStore(t)
	staticLoopIn.LastUpdateID = 5
	server.statusChan = make(chan loop.SwapInfo)
	server.subscribers = make(map[int]chan<- any)
	server.mainCtx = mainCtx

	snapshotStarted := make(chan struct{}, 1)
	releaseSnapshot := make(chan struct{})
	store.beforeGet = func() {
		select {
		case snapshotStarted <- struct{}{}:
		default:
		}
	}
	store.waitGet = releaseSnapshot

	go server.processStatusUpdates(mainCtx)

	monitorServer := &testMonitorServer{
		ctx:  ctx,
		sent: make(chan *looprpc.SwapStatus, 3),
	}
	errChan := make(chan error, 1)
	go func() {
		errChan <- server.Monitor(&looprpc.MonitorRequest{}, monitorServer)
	}()

	select {
	case <-snapshotStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	staticUpdate, err := server.staticAddressLoopInSwapInfo(ctx, staticLoopIn)
	require.NoError(t, err)
	require.EqualValues(t, 5, staticUpdate.StaticAddressLoopInUpdateID)

	// An older update with a later time is dropped.
	staleUpdate := *staticUpdate
	staleUpdate.StaticAddressLoopInState = loopin.MonitorInvoiceAndHtlcTx
	staleUpdate.StaticAddressLoopInUpdateID = 4
	staleUpdate.LastUpdate = staticUpdate.LastUpdate.Add(time.Hour)
	server.statusChan <- staleUpdate

	server.statusChan <- *staticUpdate
	close(releaseSnapshot)

	first := receiveMonitorUpdate(t, ctx, monitorServer.sent)
	require.Equal(t, staticLoopIn.SwapHash[:], first.IdBytes)
	require.Equal(t, looprpc.SwapType_STATIC_LOOP_IN, first.Type)
	require.Equal(
		t, looprpc.StaticAddressLoopInSwapState_PAYMENT_RECEIVED,
		first.GetStaticLoopInState(),
	)

	// A newer update with an earlier time is sent.
	nextUpdate := *staticUpdate
	nextUpdate.State = loopdb.StateSuccess
	nextUpdate.StaticAddressLoopInState = loopin.Succeeded
	nextUpdate.StaticAddressLoopInUpdateID = 6
	nextUpdate.LastUpdate = staticUpdate.LastUpdate.Add(-time.Hour)
	server.statusChan <- nextUpdate

	second := receiveMonitorUpdate(t, ctx, monitorServer.sent)
	require.Equal(t, staticLoopIn.SwapHash[:], second.IdBytes)
	require.Equal(t, looprpc.SwapType_STATIC_LOOP_IN, second.Type)
	require.Equal(
		t, looprpc.StaticAddressLoopInSwapState_SUCCEEDED,
		second.GetStaticLoopInState(),
	)

	cancel()
	require.NoError(t, <-errChan)
}

// TestStaticAddressLoopInHighWaterSuppressesExactDuplicate protects the
// high-water dedup invariant that an initial live update identical to the
// snapshot is treated as stale.
func TestStaticAddressLoopInHighWaterSuppressesExactDuplicate(t *testing.T) {
	swapHash := lntypes.Hash{1, 2, 3}
	snapshot := loop.SwapInfo{
		SwapHash:                    swapHash,
		SwapType:                    swap.TypeStaticAddressLoopIn,
		LastUpdate:                  time.Unix(100, 0).UTC(),
		StaticAddressLoopInState:    loopin.PaymentReceived,
		StaticAddressLoopInUpdateID: 5,
	}
	highWater := staticAddressLoopInMonitorHighWater([]loop.SwapInfo{
		snapshot,
	})

	isStale := isInitialStaticAddressLoopInStale(highWater, snapshot)

	require.True(t, isStale)
}

// TestStaticAddressLoopInHighWaterKeepsSameIDDifferentState protects the
// high-water invariant that an equal update id does not hide a distinct static
// loop-in state transition.
func TestStaticAddressLoopInHighWaterKeepsSameIDDifferentState(t *testing.T) {
	swapHash := lntypes.Hash{1, 2, 3}
	snapshot := loop.SwapInfo{
		SwapHash:                    swapHash,
		SwapType:                    swap.TypeStaticAddressLoopIn,
		LastUpdate:                  time.Unix(100, 0).UTC(),
		StaticAddressLoopInState:    loopin.PaymentReceived,
		StaticAddressLoopInUpdateID: 5,
	}
	liveUpdate := snapshot
	liveUpdate.StaticAddressLoopInState = loopin.Succeeded
	highWater := staticAddressLoopInMonitorHighWater([]loop.SwapInfo{
		snapshot,
	})

	isStale := isInitialStaticAddressLoopInStale(highWater, liveUpdate)

	require.False(t, isStale)
}

// TestStaticAddressLoopInHighWaterSuppressesOlderStaticOnly protects the
// high-water cache invariant that stale suppression applies only to static
// loop-ins and cannot filter generic swap updates.
func TestStaticAddressLoopInHighWaterSuppressesOlderStaticOnly(t *testing.T) {
	swapHash := lntypes.Hash{1, 2, 3}
	snapshot := loop.SwapInfo{
		SwapHash:                    swapHash,
		SwapType:                    swap.TypeStaticAddressLoopIn,
		LastUpdate:                  time.Unix(100, 0).UTC(),
		StaticAddressLoopInState:    loopin.PaymentReceived,
		StaticAddressLoopInUpdateID: 5,
	}
	highWater := staticAddressLoopInMonitorHighWater([]loop.SwapInfo{
		snapshot,
	})
	olderStatic := snapshot
	olderStatic.StaticAddressLoopInUpdateID = 4
	olderStatic.StaticAddressLoopInState = loopin.Succeeded
	nonStatic := olderStatic
	nonStatic.SwapType = swap.TypeOut

	staticStale := isInitialStaticAddressLoopInStale(highWater, olderStatic)
	nonStaticStale := isInitialStaticAddressLoopInStale(
		highWater, nonStatic,
	)

	require.True(t, staticStale)
	require.False(t, nonStaticStale)
}

// TestStaticAddressLoopInHighWaterKeepsNewerUpdateWithEarlierTime tests that a
// live update that is newer than the snapshot isn't treated as stale when it
// has an earlier time. An update stored in local time before the times were
// stored in UTC reads back as UTC on Postgres, so east of UTC it can read back
// later than the next update.
func TestStaticAddressLoopInHighWaterKeepsNewerUpdateWithEarlierTime(
	t *testing.T) {

	snapshot := loop.SwapInfo{
		SwapHash: lntypes.Hash{1, 2, 3},
		SwapType: swap.TypeStaticAddressLoopIn,
		LastUpdate: time.Date(
			2026, 10, 16, 14, 1, 0, 0, time.UTC,
		),
		StaticAddressLoopInState:    loopin.PaymentReceived,
		StaticAddressLoopInUpdateID: 5,
	}
	highWater := staticAddressLoopInMonitorHighWater([]loop.SwapInfo{
		snapshot,
	})

	liveUpdate := snapshot
	liveUpdate.LastUpdate = time.Date(2026, 10, 16, 12, 5, 0, 0, time.UTC)
	liveUpdate.StaticAddressLoopInState = loopin.Succeeded
	liveUpdate.StaticAddressLoopInUpdateID = 6

	require.False(t, isInitialStaticAddressLoopInStale(
		highWater, liveUpdate,
	))
}

// TestStaticAddressLoopInStatusUpdateDoesNotEnterGenericSwapCache protects the
// cache isolation invariant that static loop-in live updates reach subscribers
// without entering the generic swap cache.
func TestStaticAddressLoopInStatusUpdateDoesNotEnterGenericSwapCache(t *testing.T) {
	ctx := t.Context()
	server, staticLoopIn := newGenericStaticLoopInServer(t)
	server.statusChan = make(chan loop.SwapInfo)
	updates := make(chan any, 1)
	server.subscribers = map[int]chan<- any{0: updates}
	mainCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go server.processStatusUpdates(mainCtx)

	staticUpdate, err := server.staticAddressLoopInSwapInfo(ctx, staticLoopIn)
	require.NoError(t, err)
	server.statusChan <- *staticUpdate

	select {
	case update := <-updates:
		require.Equal(t, staticLoopIn.SwapHash, update.(loop.SwapInfo).SwapHash)

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	server.swapsLock.Lock()
	_, cached := server.swaps[staticLoopIn.SwapHash]
	server.swapsLock.Unlock()
	require.False(t, cached)
}

func newGenericStaticLoopInServer(t *testing.T) (*swapClientServer,
	*loopin.StaticAddressLoopIn) {

	server, staticLoopIn, _ := newGenericStaticLoopInServerWithStore(t)

	return server, staticLoopIn
}

func newTestStaticAddressParams(t *testing.T) (*script.Parameters,
	*btcaddr.AddressTaproot) {

	t.Helper()

	const staticAddressExpiry = uint32(25)

	_, staticClientPubkey := mock_lnd.CreateKey(12)
	_, staticServerPubkey := mock_lnd.CreateKey(13)
	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, int64(staticAddressExpiry),
		staticClientPubkey, staticServerPubkey,
	)
	require.NoError(t, err)

	staticPkScript, err := staticAddress.StaticAddressScript()
	require.NoError(t, err)

	taprootAddress, err := btcaddr.NewAddressTaproot(
		schnorr.SerializePubKey(staticAddress.TaprootKey),
		&chaincfg.TestNet3Params,
	)
	require.NoError(t, err)

	return &script.Parameters{
		ClientPubkey: staticClientPubkey,
		ServerPubkey: staticServerPubkey,
		Expiry:       staticAddressExpiry,
		PkScript:     staticPkScript,
	}, taprootAddress
}

func newGenericStaticLoopInServerWithStore(t *testing.T) (*swapClientServer,
	*loopin.StaticAddressLoopIn, *mockStaticAddressLoopInStore) {

	t.Helper()

	_, clientPubkey := mock_lnd.CreateKey(10)
	_, serverPubkey := mock_lnd.CreateKey(11)
	depositOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{12, 13, 14},
		Index: 2,
	}
	staticDeposit := &deposit.Deposit{
		OutPoint: depositOutpoint,
		Value:    51_000,
	}
	lastHop := route.Vertex{7, 8, 9}

	staticLoopIn := &loopin.StaticAddressLoopIn{
		SwapHash:         lntypes.Hash{1, 2, 3},
		HtlcCltvExpiry:   700,
		InitiationTime:   time.Unix(100, 0).UTC(),
		LastUpdateTime:   time.Unix(200, 0).UTC(),
		Label:            "static-loop-in",
		ClientPubkey:     clientPubkey,
		ServerPubkey:     serverPubkey,
		LastHop:          lastHop[:],
		QuotedSwapFee:    1_111,
		SelectedAmount:   50_000,
		DepositOutpoints: []string{depositOutpoint.String()},
		Deposits:         []*deposit.Deposit{staticDeposit},
	}
	staticLoopIn.SetState(loopin.PaymentReceived)

	depositStore := &mockDepositStore{
		byOutpoint: map[string]*deposit.Deposit{
			depositOutpoint.String(): staticDeposit,
		},
	}
	loopInStore := &mockStaticAddressLoopInStore{
		swaps: []*loopin.StaticAddressLoopIn{staticLoopIn},
	}
	staticLoopInManager, err := loopin.NewManager(&loopin.Config{
		Store: loopInStore,
		DepositManager: deposit.NewManager(&deposit.ManagerConfig{
			Store: depositStore,
		}),
	}, 1)
	require.NoError(t, err)

	return &swapClientServer{
		network:             lndclient.NetworkTestnet,
		swaps:               make(map[lntypes.Hash]loop.SwapInfo),
		staticLoopInManager: staticLoopInManager,
	}, staticLoopIn, loopInStore
}

// assertStaticLoopInUsesSwapHtlcAddress verifies the static loop-in uses the
// swap HTLC P2WSH address expected by the fixture.
func assertStaticLoopInUsesSwapHtlcAddress(t *testing.T,
	staticLoopIn *loopin.StaticAddressLoopIn, swapInfo loop.SwapInfo) {

	t.Helper()

	expectedAddress, err := staticAddressLoopInHtlcAddress(
		staticLoopIn, &chaincfg.TestNet3Params,
	)
	require.NoError(t, err)
	require.Nil(t, swapInfo.HtlcAddressP2TR)
	require.NotNil(t, swapInfo.HtlcAddressP2WSH)
	require.Equal(
		t, expectedAddress.EncodeAddress(),
		swapInfo.HtlcAddressP2WSH.EncodeAddress(),
	)
}

// testMonitorServer implements the monitor stream interface for tests.
type testMonitorServer struct {
	ctx  context.Context
	sent chan *looprpc.SwapStatus
}

// Send forwards monitor updates to the test channel until the context is canceled.
func (s *testMonitorServer) Send(swapStatus *looprpc.SwapStatus) error {
	select {
	case s.sent <- swapStatus:
		return nil

	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

// SetHeader is a no-op stub that satisfies the monitor stream interface in tests.
func (s *testMonitorServer) SetHeader(metadata.MD) error {
	return nil
}

// SendHeader is a no-op stub that satisfies the monitor stream interface in tests.
func (s *testMonitorServer) SendHeader(metadata.MD) error {
	return nil
}

// SetTrailer is a no-op stub that satisfies the monitor stream interface in tests.
func (s *testMonitorServer) SetTrailer(metadata.MD) {}

// Context returns the stream context used by the test monitor server.
func (s *testMonitorServer) Context() context.Context {
	return s.ctx
}

// SendMsg is a no-op stub that satisfies the monitor stream interface in tests.
func (s *testMonitorServer) SendMsg(any) error {
	return nil
}

// RecvMsg is a no-op stub that satisfies the monitor stream interface in tests.
func (s *testMonitorServer) RecvMsg(any) error {
	return nil
}

// receiveMonitorUpdate waits for a monitor update or fails if the context is canceled.
func receiveMonitorUpdate(t *testing.T, ctx context.Context,
	updates <-chan *looprpc.SwapStatus) *looprpc.SwapStatus {

	t.Helper()

	select {
	case update := <-updates:
		return update

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	return nil
}

// mockStaticAddressLoopInStore is a minimal in-memory loop-in store for RPC
// response mapping tests.
type mockStaticAddressLoopInStore struct {
	swaps     []*loopin.StaticAddressLoopIn
	beforeGet func()
	waitGet   <-chan struct{}
}

// CreateLoopIn satisfies the static loop-in store interface.
func (s *mockStaticAddressLoopInStore) CreateLoopIn(_ context.Context,
	_ *loopin.StaticAddressLoopIn) error {

	return nil
}

// UpdateLoopIn satisfies the static loop-in store interface.
func (s *mockStaticAddressLoopInStore) UpdateLoopIn(_ context.Context,
	_ *loopin.StaticAddressLoopIn) error {

	return nil
}

// GetStaticAddressLoopInSwapsByStates returns the configured loop-ins.
func (s *mockStaticAddressLoopInStore) GetStaticAddressLoopInSwapsByStates(
	ctx context.Context, _ []fsm.StateType) ([]*loopin.StaticAddressLoopIn,
	error) {

	if s.beforeGet != nil {
		s.beforeGet()
	}
	if s.waitGet != nil {
		select {
		case <-s.waitGet:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	return s.swaps, nil
}

// GetPaidStaticAddressLoopInClaims returns the configured paid ownership claims.
func (s *mockStaticAddressLoopInStore) GetPaidStaticAddressLoopInClaims(
	_ context.Context, afterID int32) ([]loopin.LoopInClaim, error) {

	var claims []loopin.LoopInClaim
	for _, swp := range s.swaps {
		state := swp.GetState()
		if swp.ID > afterID && (state == loopin.Succeeded ||
			state == loopin.SucceededTransitioningFailed) {

			claims = append(claims, loopin.LoopInClaim{
				ID: swp.ID, SwapHash: swp.SwapHash, State: state,
				DepositOutpoints: swp.DepositOutpoints,
			})
		}
	}
	return claims, nil
}

// IsStored satisfies the static loop-in store interface.
func (s *mockStaticAddressLoopInStore) IsStored(_ context.Context,
	_ lntypes.Hash) (bool, error) {

	return false, nil
}

// RecordStaticAddressRiskDecision satisfies the static loop-in store interface.
func (s *mockStaticAddressLoopInStore) RecordStaticAddressRiskDecision(
	_ context.Context, _ lntypes.Hash,
	_ loopin.ConfirmationRiskDecision) error {

	return nil
}

// GetLoopInByHash returns the configured loop-in with the given hash.
func (s *mockStaticAddressLoopInStore) GetLoopInByHash(_ context.Context,
	swapHash lntypes.Hash) (*loopin.StaticAddressLoopIn, error) {

	for _, swp := range s.swaps {
		if swp.SwapHash == swapHash {
			return swp, nil
		}
	}

	return nil, nil
}

// SwapHashesForDepositIDs satisfies the static loop-in store interface.
func (s *mockStaticAddressLoopInStore) SwapHashesForDepositIDs(
	_ context.Context, _ []deposit.ID) (map[lntypes.Hash][]deposit.ID,
	error) {

	return nil, nil
}

// TestRPCAutoloopReasonStaticLoopInNoCandidate verifies that the new planner
// reason is exposed over rpc.
func TestRPCAutoloopReasonStaticLoopInNoCandidate(t *testing.T) {
	reason, err := rpcAutoloopReason(
		liquidity.ReasonStaticLoopInNoCandidate,
	)
	require.NoError(t, err)
	require.Equal(
		t,
		looprpc.AutoReason_AUTO_REASON_STATIC_LOOP_IN_NO_CANDIDATE,
		reason,
	)
}

// TestRPCAutoloopReasonCustomChannelData verifies that custom-channel
// disqualifications are exposed over rpc instead of failing the whole dry run.
func TestRPCAutoloopReasonCustomChannelData(t *testing.T) {
	reason, err := rpcAutoloopReason(liquidity.ReasonCustomChannelData)
	require.NoError(t, err)
	require.Equal(
		t, looprpc.AutoReason_AUTO_REASON_CUSTOM_CHANNEL_DATA, reason,
	)
}

// TestSwapClientServerStopDaemon ensures that calling StopDaemon triggers the
// daemon shutdown.
func TestSwapClientServerStopDaemon(t *testing.T) {
	t.Parallel()

	// Prepare a server instance that tracks whether shutdown is requested.
	var stopCalled bool
	server := &swapClientServer{
		stopDaemon: func() {
			stopCalled = true
		},
	}

	// Request the daemon to stop and assert the callback executed.
	_, err := server.StopDaemon(
		context.Background(), &looprpc.StopDaemonRequest{},
	)
	require.NoError(t, err)

	// Ensure our shutdown callback executed.
	require.True(t, stopCalled)
}

// TestValidateLoopOutRequest tests validation of loop out requests.
func TestValidateLoopOutRequest(t *testing.T) {
	tests := []struct {
		name            string
		chain           chaincfg.Params
		confTarget      int32
		destAddr        btcaddr.Address
		label           string
		channels        []lndclient.ChannelInfo
		outgoingChanSet []uint64
		amount          int64
		maxRoutingFee   int64
		maxParts        uint32
		err             error
		expectedTarget  int32
	}{
		{
			name:       "mainnet address with mainnet backend",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxParts:       5,
			err:            nil,
			expectedTarget: 2,
		},
		{
			name:       "mainnet address with testnet backend",
			chain:      chaincfg.TestNet3Params,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxParts:       5,
			err:            errIncorrectChain,
			expectedTarget: 0,
		},
		{
			name:       "testnet address with testnet backend",
			chain:      chaincfg.TestNet3Params,
			destAddr:   testnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxParts:       5,
			err:            nil,
			expectedTarget: 2,
		},
		{
			name:       "testnet address with mainnet backend",
			chain:      chaincfg.MainNetParams,
			destAddr:   testnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxParts:       5,
			err:            errIncorrectChain,
			expectedTarget: 0,
		},
		{
			name:       "invalid label",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      labels.Reserved,
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxParts:       5,
			err:            labels.ErrReservedPrefix,
			expectedTarget: 0,
		},
		{
			name:       "invalid conf target",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 1,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxParts:       5,
			err:            errConfTargetTooLow,
			expectedTarget: 0,
		},
		{
			name:       "default conf target",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 0,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxParts:       5,
			err:            nil,
			expectedTarget: 9,
		},
		{
			name:       "valid amount for default channel set",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel1, channel2, channel3,
			},
			amount:         20000,
			maxParts:       5,
			err:            nil,
			expectedTarget: 2,
		},
		{
			name:       "invalid amount for default channel set",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel1, channel2, channel3,
			},
			amount:         25000,
			maxParts:       5,
			err:            errBalanceTooLow,
			expectedTarget: 0,
		},
		{
			name:       "inactive channel in outgoing channel set",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel1, channel2, channel3,
			},
			outgoingChanSet: []uint64{
				chanID1.ToUint64(),
			},
			amount:         1000,
			maxParts:       5,
			err:            errBalanceTooLow,
			expectedTarget: 0,
		},
		{
			name:       "outgoing channel set balance is enough",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel1, channel2, channel3,
			},
			outgoingChanSet: []uint64{
				chanID2.ToUint64(),
			},
			amount:         1000,
			maxParts:       5,
			err:            nil,
			expectedTarget: 2,
		},
		{
			name:       "outgoing channel set balance not sufficient",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel1, channel2, channel3,
			},
			outgoingChanSet: []uint64{
				chanID2.ToUint64(),
			},
			amount:         20000,
			maxParts:       5,
			err:            errBalanceTooLow,
			expectedTarget: 0,
		},
		{
			name:       "amount with routing fee too high",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2,
			},
			amount:         10000,
			maxRoutingFee:  100,
			maxParts:       5,
			err:            errBalanceTooLow,
			expectedTarget: 0,
		},
		{
			name:       "channel reserve leaves balance one sat short",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				{
					Active:       true,
					ChannelID:    chanID2.ToUint64(),
					LocalBalance: 10100,
					LocalConstraints: &lndclient.ChannelConstraints{
						Reserve: 100,
					},
				},
			},
			amount:         10000,
			maxRoutingFee:  1,
			maxParts:       1,
			err:            errBalanceTooLow,
			expectedTarget: 0,
		},
		{
			name:       "channel reserve leaves exact balance",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				{
					Active:       true,
					ChannelID:    chanID2.ToUint64(),
					LocalBalance: 10101,
					LocalConstraints: &lndclient.ChannelConstraints{
						Reserve: 100,
					},
				},
			},
			amount:         10000,
			maxRoutingFee:  1,
			maxParts:       1,
			err:            nil,
			expectedTarget: 2,
		},
		{
			name:       "can split between channels",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2, channel4,
			},
			amount:         11000,
			maxParts:       16,
			err:            nil,
			expectedTarget: 2,
		},
		{
			name:       "can't split between channels",
			chain:      chaincfg.MainNetParams,
			destAddr:   mainnetAddr,
			label:      "label ok",
			confTarget: 2,
			channels: []lndclient.ChannelInfo{
				channel2, channel4,
			},
			amount:         11000,
			maxParts:       5,
			err:            errBalanceTooLow,
			expectedTarget: 0,
		},
		{
			name:           "node pubkey as dest addr",
			chain:          chaincfg.MainNetParams,
			destAddr:       nodepubkeyAddr,
			err:            errInvalidAddress,
			expectedTarget: 0,
		},
		{
			name:           "pay to anchor as dest addr",
			chain:          chaincfg.MainNetParams,
			destAddr:       payToAnchorAddr,
			err:            errInvalidAddress,
			expectedTarget: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			lnd := mock_lnd.NewMockLnd()
			lnd.Channels = test.channels

			req := &looprpc.LoopOutRequest{
				Amt:               test.amount,
				MaxSwapRoutingFee: test.maxRoutingFee,
				OutgoingChanSet:   test.outgoingChanSet,
				Label:             test.label,
				SweepConfTarget:   test.confTarget,
			}

			logger := btclog.NewSLogger(
				btclog.NewDefaultHandler(os.Stdout),
			)
			setLogger(logger.SubSystem(Subsystem))

			conf, err := validateLoopOutRequest(
				ctx, lnd.Client, &test.chain, req,
				test.destAddr, test.maxParts,
			)
			require.ErrorIs(t, err, test.err)
			require.Equal(t, test.expectedTarget, conf)
		})
	}
}

// TestHasBandwidth tests that the hasBandwidth function correctly simulates
// the MPP logic used by LND.
func TestHasBandwidth(t *testing.T) {
	tests := []struct {
		name           string
		channels       []lndclient.ChannelInfo
		maxParts       int
		amt            btcutil.Amount
		expectedRes    bool
		expectedShards int
	}{
		{
			name: "can route due to high number of parts",
			channels: []lndclient.ChannelInfo{
				{
					LocalBalance: 100,
				},
				{
					LocalBalance: 10,
				},
			},
			maxParts:       11,
			amt:            110,
			expectedRes:    true,
			expectedShards: 8,
		},
		{
			name: "can't route due to low number of parts",
			channels: []lndclient.ChannelInfo{
				{
					LocalBalance: 100,
				},
				{
					LocalBalance: 10,
				},
			},
			maxParts:    5,
			amt:         110,
			expectedRes: false,
		},
		{
			name: "can route",
			channels: []lndclient.ChannelInfo{
				{
					LocalBalance: 1000,
				},
				{
					LocalBalance: 1000,
				},
			},
			maxParts:       5,
			amt:            2000,
			expectedRes:    true,
			expectedShards: 2,
		},
		{
			name: "can route",
			channels: []lndclient.ChannelInfo{
				{
					LocalBalance: 100,
				},
				{
					LocalBalance: 100,
				},
				{
					LocalBalance: 100,
				},
			},
			maxParts:       10,
			amt:            300,
			expectedRes:    true,
			expectedShards: 10,
		},
		{
			name:           "can't route due to empty channel set",
			maxParts:       10,
			amt:            300,
			expectedRes:    false,
			expectedShards: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			res, shards := hasBandwidth(test.channels, test.amt,
				test.maxParts)
			require.Equal(t, test.expectedRes, res)
			require.Equal(t, test.expectedShards, shards)
		})
	}
}

// TestListSwapsFilterAndPagination tests the filtering and
// paging of the ListSwaps command.
func TestListSwapsFilterAndPagination(t *testing.T) {
	unixTime := time.Unix(0, 0)
	firstSwapStartTime := unixTime.Add(10 * time.Minute)
	secondSwapStartTime := unixTime.Add(20 * time.Minute)
	thirdSwapStartTime := unixTime.Add(30 * time.Minute)

	// Create a set of test swaps of various types which contain the minimal
	// viable amount of info to successfully be run through marshallSwap.
	swapInOrder0 := loop.SwapInfo{
		SwapStateData: loopdb.SwapStateData{
			State: loopdb.StateInitiated,
			Cost:  loopdb.SwapCost{},
		},
		SwapContract: loopdb.SwapContract{
			InitiationTime: firstSwapStartTime,
		},
		LastUpdate:       time.Now(),
		SwapHash:         lntypes.Hash{1},
		SwapType:         swap.TypeIn,
		HtlcAddressP2WSH: testnetAddr,
		HtlcAddressP2TR:  testnetAddr,
	}

	swapOutOrder1 := loop.SwapInfo{
		SwapStateData: loopdb.SwapStateData{
			State: loopdb.StateInitiated,
			Cost:  loopdb.SwapCost{},
		},
		SwapContract: loopdb.SwapContract{
			InitiationTime: secondSwapStartTime,
		},
		LastUpdate:       time.Now(),
		SwapHash:         lntypes.Hash{2},
		SwapType:         swap.TypeOut,
		HtlcAddressP2WSH: testnetAddr,
		HtlcAddressP2TR:  testnetAddr,
	}

	swapOutOrder2 := loop.SwapInfo{
		SwapStateData: loopdb.SwapStateData{
			State: loopdb.StateInitiated,
			Cost:  loopdb.SwapCost{},
		},
		SwapContract: loopdb.SwapContract{
			InitiationTime: thirdSwapStartTime,
		},
		LastUpdate:       time.Now(),
		SwapHash:         lntypes.Hash{3},
		SwapType:         swap.TypeOut,
		HtlcAddressP2WSH: testnetAddr,
		HtlcAddressP2TR:  testnetAddr,
	}

	mockSwaps := []loop.SwapInfo{swapInOrder0, swapOutOrder1, swapOutOrder2}

	tests := []struct {
		name string
		// Define the mock swaps that will be stored in the mock client.
		mockSwaps []loop.SwapInfo
		req       *looprpc.ListSwapsRequest
		// These hashes must be in the correct return order as the response.
		expectedReturnedSwaps []lntypes.Hash
		expectedNextStartTime int64
	}{
		{
			name:      "fetch with defaults",
			mockSwaps: mockSwaps,
			req:       &looprpc.ListSwapsRequest{},
			expectedReturnedSwaps: []lntypes.Hash{
				swapInOrder0.SwapHash,
				swapOutOrder1.SwapHash,
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with swaptype=loopin filter",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					SwapType: looprpc.ListSwapsFilter_LOOP_IN},
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapInOrder0.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with swaptype=loopout filter",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					SwapType: looprpc.ListSwapsFilter_LOOP_OUT,
				},
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapOutOrder1.SwapHash,
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with limit",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				MaxSwaps: 2,
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapInOrder0.SwapHash,
				swapOutOrder1.SwapHash,
			},
			expectedNextStartTime: secondSwapStartTime.UnixNano() + 1,
		},
		{
			name:      "fetch with limit set to default",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				MaxSwaps: 0,
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapInOrder0.SwapHash,
				swapOutOrder1.SwapHash,
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with time filter #1",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					StartTimestampNs: unixTime.Add(25 * time.Minute).UnixNano(),
				},
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with time filter #2",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					StartTimestampNs: unixTime.Add(5 * time.Minute).UnixNano(),
				},
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapInOrder0.SwapHash,
				swapOutOrder1.SwapHash,
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with swaptype=loopout filter, time filter, limit set",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					SwapType:         looprpc.ListSwapsFilter_LOOP_OUT,
					StartTimestampNs: unixTime.Add(15 * time.Minute).UnixNano(),
				},
				MaxSwaps: 1,
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapOutOrder1.SwapHash,
			},
			expectedNextStartTime: secondSwapStartTime.UnixNano() + 1,
		},
		{
			name:      "fetch with time filter, limit set",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					StartTimestampNs: unixTime.UnixNano(),
				},
				MaxSwaps: 2,
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapInOrder0.SwapHash,
				swapOutOrder1.SwapHash,
			},
			expectedNextStartTime: secondSwapStartTime.UnixNano() + 1,
		},
		{
			name:      "fetch with time filter, limit set 2",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					StartTimestampNs: unixTime.UnixNano(),
				},
				MaxSwaps: 3,
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapInOrder0.SwapHash,
				swapOutOrder1.SwapHash,
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with time filter edge case 1",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					StartTimestampNs: secondSwapStartTime.UnixNano(),
				},
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapOutOrder1.SwapHash,
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with time filter edge case 2",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					StartTimestampNs: secondSwapStartTime.UnixNano() + 1,
				},
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
		{
			name:      "fetch with time filter edge case 3",
			mockSwaps: mockSwaps,
			req: &looprpc.ListSwapsRequest{
				ListSwapFilter: &looprpc.ListSwapsFilter{
					StartTimestampNs: secondSwapStartTime.UnixNano() - 1,
				},
			},
			expectedReturnedSwaps: []lntypes.Hash{
				swapOutOrder1.SwapHash,
				swapOutOrder2.SwapHash,
			},
			expectedNextStartTime: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Create the swap client server with our mock client.
			server := &swapClientServer{
				swaps: make(map[lntypes.Hash]loop.SwapInfo),
			}

			// Populate the server's swap cache with our mock swaps.
			for _, swap := range test.mockSwaps {
				server.swaps[swap.SwapHash] = swap
			}

			// Call the ListSwaps method.
			resp, err := server.ListSwaps(context.Background(), test.req)
			require.NoError(t, err)

			require.Len(
				t,
				resp.Swaps,
				len(test.expectedReturnedSwaps),
				"incorrect returned count",
			)

			// Check order of returned swaps is exactly as expected.
			for idx, aswap := range resp.Swaps {
				newhash, err := lntypes.MakeHash(aswap.GetIdBytes())
				require.NoError(t, err)
				require.Equal(
					t,
					test.expectedReturnedSwaps[idx],
					newhash,
					"iteration order mismatch",
				)
			}

			require.Equal(
				t,
				test.expectedNextStartTime,
				resp.NextStartTime,
				"incorrect next start time",
			)
		})
	}
}

// mockAddressStore is a minimal in-memory store for address parameters.
type mockAddressStore struct {
	params []*script.Parameters
}

func (s *mockAddressStore) CreateStaticAddress(_ context.Context,
	p *script.Parameters) error {

	if p.ID == 0 {
		p.ID = int32(len(s.params) + 1)
	}
	storedParams := *p
	s.params = append(s.params, &storedParams)

	return nil
}

func (s *mockAddressStore) GetStaticAddressID(_ context.Context,
	pkScript []byte) (int32, error) {

	for _, p := range s.params {
		if bytes.Equal(p.PkScript, pkScript) {
			return p.ID, nil
		}
	}

	return 0, sql.ErrNoRows
}

func (s *mockAddressStore) GetStaticAddress(_ context.Context, _ []byte) (
	*script.Parameters, error) {

	if len(s.params) == 0 {
		return nil, nil
	}

	return s.params[0], nil
}

// ListStaticAddresses pages through the persisted test addresses.
func (s *mockAddressStore) ListStaticAddresses(_ context.Context,
	afterID, limit int32) ([]*address.AddressParameters, error) {

	var page []*address.AddressParameters
	for i, p := range s.params {
		if p.ID == 0 {
			updated := *p
			updated.ID = int32(i + 1)
			s.params[i] = &updated
			p = &updated
		}
		if p.ID > afterID {
			page = append(page, p)
			if len(page) == int(limit) {
				break
			}
		}
	}
	return page, nil
}

func (s *mockAddressStore) GetAllStaticAddresses(_ context.Context) (
	[]*script.Parameters, error) {

	return s.params, nil
}

func (s *mockAddressStore) GetLegacyParameters(_ context.Context) (
	*address.AddressParameters, error) {

	if len(s.params) == 0 {
		return nil, sql.ErrNoRows
	}

	return s.params[0], nil
}

// GetMaxStaticAddressHtlcKeyIndex reports that no static loop-in HTLC keys
// exist.
func (s *mockAddressStore) GetMaxStaticAddressHtlcKeyIndex(_ context.Context,
	_ keychain.KeyFamily) (uint32, bool, error) {

	return 0, false, nil
}

// UpdateStaticAddressLabel replaces the stored record without mutating cached
// address parameters that the manager may have already published.
func (s *mockAddressStore) UpdateStaticAddressLabel(_ context.Context,
	pkScript []byte, label string) error {

	for i, params := range s.params {
		if bytes.Equal(params.PkScript, pkScript) {
			updated := *params
			updated.Label = label
			s.params[i] = &updated
			return nil
		}
	}

	return address.ErrStaticAddressNotFound
}

const testNewStaticAddressLabel = "new label"

// newStaticAddressLabelTestServer builds the smallest real RPC handler stack
// needed to prove labels round-trip as local static-address metadata.
func newStaticAddressLabelTestServer(t *testing.T, label string) (
	*swapClientServer, *mockAddressStore, string) {

	t.Helper()

	lnd := mock_lnd.NewMockLnd()
	_, clientPubkey := mock_lnd.CreateKey(1)
	_, serverPubkey := mock_lnd.CreateKey(2)

	addrMgr, err := address.NewManager(&address.ManagerConfig{
		ChainParams: lnd.ChainParams,
	}, 1)
	require.NoError(t, err)

	staticAddress, err := addrMgr.GetTaprootAddress(
		clientPubkey, serverPubkey, 10,
	)
	require.NoError(t, err)

	pkScript, err := txscript.PayToAddrScript(staticAddress)
	require.NoError(t, err)

	addrStore := &mockAddressStore{}
	err = addrStore.CreateStaticAddress(
		context.Background(), &script.Parameters{
			ClientPubkey: clientPubkey,
			ServerPubkey: serverPubkey,
			Expiry:       10,
			PkScript:     pkScript,
			Label:        label,
		},
	)
	require.NoError(t, err)

	addrMgr, err = address.NewManager(&address.ManagerConfig{
		Store:       addrStore,
		WalletKit:   lnd.WalletKit,
		ChainParams: lnd.ChainParams,
	}, 1)
	require.NoError(t, err)
	_, err = addrMgr.EnsureStaticAddressRoot(t.Context())
	require.NoError(t, err)

	depositMgr := deposit.NewManager(&deposit.ManagerConfig{
		Store: &mockDepositStore{
			byOutpoint: make(map[string]*deposit.Deposit),
		},
	})

	return &swapClientServer{
		lnd:                  &lnd.LndServices,
		staticAddressManager: addrMgr,
		depositManager:       depositMgr,
	}, addrStore, staticAddress.String()
}

// TestStaticAddressLabels covers the RPC boundary for local operator metadata:
// creation returns stored labels, updates mutate only local storage, and invalid
// labels are rejected before persistence changes.
func TestStaticAddressLabels(t *testing.T) {
	ctx := context.Background()

	t.Run("new static address stores its own label", func(t *testing.T) {
		server, store, _ := newStaticAddressLabelTestServer(
			t, "stored label",
		)

		resp, err := server.NewStaticAddress(
			ctx, &looprpc.NewStaticAddressRequest{Label: "requested"},
		)

		require.NoError(t, err)
		require.Equal(t, "requested", resp.Label)
		require.Len(t, store.params, 2)
		require.Equal(t, "stored label", store.params[0].Label)
		require.Equal(t, "requested", store.params[1].Label)
		require.NotEqual(t, store.params[0].PkScript,
			store.params[1].PkScript)
	})

	t.Run("new static address rejects invalid label", func(t *testing.T) {
		server, store, _ := newStaticAddressLabelTestServer(
			t, "stored label",
		)

		_, err := server.NewStaticAddress(
			ctx, &looprpc.NewStaticAddressRequest{
				Label: labels.Reserved + " static",
			},
		)

		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "invalid static address label")
		require.Len(t, store.params, 1)
		require.Equal(t, "stored label", store.params[0].Label)
	})

	t.Run("summary reports legacy address", func(t *testing.T) {
		server, _, legacyAddress := newStaticAddressLabelTestServer(
			t, "legacy label",
		)
		_, err := server.NewStaticAddress(ctx,
			&looprpc.NewStaticAddressRequest{Label: "receive label"})
		require.NoError(t, err)

		resp, err := server.GetStaticAddressSummary(
			ctx, &looprpc.StaticAddressSummaryRequest{},
		)

		require.NoError(t, err)
		// Field 1 retains the legacy address for wire compatibility.
		summary := resp.ProtoReflect()
		legacyField := summary.Descriptor().Fields().ByNumber(1)
		require.Equal(t, legacyAddress, summary.Get(legacyField).String())
	})

	t.Run("update changes stored label", func(t *testing.T) {
		server, store, staticAddress := newStaticAddressLabelTestServer(
			t, "old label",
		)

		resp, err := server.UpdateStaticAddressLabel(
			ctx, &looprpc.UpdateStaticAddressLabelRequest{
				StaticAddress: staticAddress,
				Label:         testNewStaticAddressLabel,
			},
		)

		require.NoError(t, err)
		require.Equal(t, staticAddress, resp.StaticAddress)
		require.Equal(t, testNewStaticAddressLabel, resp.Label)
		require.Len(t, store.params, 1)
		require.Equal(t, testNewStaticAddressLabel, store.params[0].Label)
		require.Equal(t, testNewStaticAddressLabel,
			server.staticAddressManager.GetParameters(
				store.params[0].PkScript).Label)
	})

	t.Run("update clears stored label", func(t *testing.T) {
		server, store, staticAddress := newStaticAddressLabelTestServer(
			t, "old label",
		)

		resp, err := server.UpdateStaticAddressLabel(
			ctx, &looprpc.UpdateStaticAddressLabelRequest{
				StaticAddress: staticAddress,
				Label:         "",
			},
		)

		require.NoError(t, err)
		require.Equal(t, staticAddress, resp.StaticAddress)
		require.Empty(t, resp.Label)
		require.Len(t, store.params, 1)
		require.Empty(t, store.params[0].Label)
		require.Empty(t, server.staticAddressManager.GetParameters(
			store.params[0].PkScript).Label)
	})

	t.Run("update unknown static address fails", func(t *testing.T) {
		server, _, _ := newStaticAddressLabelTestServer(t, "old label")

		unknownAddress, err := btcaddr.NewAddressScriptHash(
			[]byte{1}, server.lnd.ChainParams,
		)
		require.NoError(t, err)

		_, err = server.UpdateStaticAddressLabel(
			ctx, &looprpc.UpdateStaticAddressLabelRequest{
				StaticAddress: unknownAddress.String(),
				Label:         testNewStaticAddressLabel,
			},
		)

		require.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("update foreign static address fails", func(t *testing.T) {
		server, _, _ := newStaticAddressLabelTestServer(t, "old label")

		_, err := server.UpdateStaticAddressLabel(
			ctx, &looprpc.UpdateStaticAddressLabelRequest{
				StaticAddress: mainnetAddr.String(),
				Label:         testNewStaticAddressLabel,
			},
		)

		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "decode static address")
	})

	t.Run("update foreign network taproot address fails", func(t *testing.T) {
		server, store, staticAddress := newStaticAddressLabelTestServer(
			t, "old label",
		)

		// Encode the stored address's witness program for mainnet. It
		// maps to the same pkScript, so only the network check stops it.
		local, err := btcaddr.DecodeAddress(
			staticAddress, server.lnd.ChainParams,
		)
		require.NoError(t, err)
		foreign, err := btcaddr.NewAddressTaproot(
			local.ScriptAddress(), &chaincfg.MainNetParams,
		)
		require.NoError(t, err)

		_, err = server.UpdateStaticAddressLabel(
			ctx, &looprpc.UpdateStaticAddressLabelRequest{
				StaticAddress: foreign.String(),
				Label:         testNewStaticAddressLabel,
			},
		)

		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "is not for network")
		require.Len(t, store.params, 1)
		require.Equal(t, "old label", store.params[0].Label)
	})

	t.Run("update rejects invalid label", func(t *testing.T) {
		server, store, staticAddress := newStaticAddressLabelTestServer(
			t, "old label",
		)

		_, err := server.UpdateStaticAddressLabel(
			ctx, &looprpc.UpdateStaticAddressLabelRequest{
				StaticAddress: staticAddress,
				Label:         labels.Reserved + " static",
			},
		)

		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "invalid static address label")
		require.Len(t, store.params, 1)
		require.Equal(t, "old label", store.params[0].Label)
	})
}

// mockDepositStore implements deposit.Store minimally for DepositsForOutpoints.
type mockDepositStore struct {
	deposit.Store

	byOutpoint map[string]*deposit.Deposit
}

func (s *mockDepositStore) CreateDeposit(_ context.Context,
	_ *deposit.Deposit) error {

	return nil
}

func (s *mockDepositStore) UpdateDeposit(_ context.Context,
	_ *deposit.Deposit) error {

	return nil
}

func (s *mockDepositStore) GetDeposit(_ context.Context,
	_ deposit.ID) (*deposit.Deposit, error) {

	return nil, nil
}

func (s *mockDepositStore) DepositForOutpoint(_ context.Context,
	outpoint string) (*deposit.Deposit, error) {

	if d, ok := s.byOutpoint[outpoint]; ok {
		return d, nil
	}
	return nil, deposit.ErrDepositNotFound
}

func (s *mockDepositStore) AllDeposits(_ context.Context) ([]*deposit.Deposit,
	error) {

	deposits := make([]*deposit.Deposit, 0, len(s.byOutpoint))
	for _, d := range s.byOutpoint {
		deposits = append(deposits, d)
	}

	return deposits, nil
}

func (s *mockDepositStore) SetOnchainCosts(_ context.Context,
	_ map[deposit.ID]deposit.OnchainCost) error {

	return nil
}

// listUnspentDepositManager backs ListUnspentDeposits tests without requiring
// the full deposit manager event loop.
type listUnspentDepositManager struct {
	staticAddressDepositManager

	byOutpoint      map[string]*deposit.Deposit
	activeOutpoints map[wire.OutPoint]bool

	activeLookupCalls  int
	recordLookupCalls  int
	visibleLookupCalls int

	ensureDepositsFreshCalls int
	onEnsureDepositsFresh    func(*listUnspentDepositManager)
}

func (m *listUnspentDepositManager) EnsureDepositsFresh(
	context.Context) error {

	m.ensureDepositsFreshCalls++
	if m.onEnsureDepositsFresh != nil {
		m.onEnsureDepositsFresh(m)
	}

	return nil
}

func (m *listUnspentDepositManager) GetActiveDepositsInState(
	state fsm.StateType) ([]*deposit.Deposit, error) {

	deposits := make([]*deposit.Deposit, 0, len(m.byOutpoint))
	for _, d := range m.byOutpoint {
		if !d.IsInState(state) || (m.activeOutpoints != nil && !m.activeOutpoints[d.OutPoint]) {
			continue
		}

		deposits = append(deposits, d)
	}

	return deposits, nil
}

// AllStringOutpointsActiveDeposits models an exact lookup in the live set.
func (m *listUnspentDepositManager) AllStringOutpointsActiveDeposits(
	outpoints []string, state fsm.StateType) ([]*deposit.Deposit, bool) {

	m.activeLookupCalls++
	seen := make(map[wire.OutPoint]struct{}, len(outpoints))
	deposits := make([]*deposit.Deposit, 0, len(outpoints))
	for _, value := range outpoints {
		op, err := wire.NewOutPointFromString(value)
		if err != nil {
			return nil, false
		}
		if _, ok := seen[*op]; ok {
			return nil, false
		}
		seen[*op] = struct{}{}
		d, ok := m.byOutpoint[op.String()]
		if !ok || !d.IsInState(state) {
			return nil, false
		}
		deposits = append(deposits, d)
	}
	return deposits, true
}

func (m *listUnspentDepositManager) DepositsForOutpoints(
	_ context.Context, outpoints []string, ignoreUnknown bool) (
	[]*deposit.Deposit, error) {

	m.recordLookupCalls++

	deposits := make([]*deposit.Deposit, 0, len(outpoints))
	seen := make(map[string]struct{}, len(outpoints))
	for i, outpoint := range outpoints {
		if _, ok := seen[outpoint]; ok {
			return nil, fmt.Errorf("duplicate outpoint %s "+
				"at index %d", outpoint, i)
		}
		seen[outpoint] = struct{}{}

		d, ok := m.byOutpoint[outpoint]
		if !ok {
			if ignoreUnknown {
				continue
			}

			return nil, deposit.ErrDepositNotFound
		}

		deposits = append(deposits, d)
	}

	return deposits, nil
}

func (m *listUnspentDepositManager) GetVisibleDeposits(
	context.Context) ([]*deposit.Deposit, error) {

	m.visibleLookupCalls++

	return m.allDeposits(), nil
}

func (m *listUnspentDepositManager) GetAllDeposits(
	context.Context) ([]*deposit.Deposit, error) {

	return m.allDeposits(), nil
}

func (m *listUnspentDepositManager) allDeposits() []*deposit.Deposit {
	deposits := make([]*deposit.Deposit, 0, len(m.byOutpoint))
	for _, d := range m.byOutpoint {
		deposits = append(deposits, d)
	}

	return deposits
}

// TestListUnspentDeposits tests filtering behavior of ListUnspentDeposits.
func TestListUnspentDeposits(t *testing.T) {
	ctx := context.Background()
	mock := mock_lnd.NewMockLnd()

	// Prepare a single static address parameter set.
	_, client := mock_lnd.CreateKey(1)
	_, server := mock_lnd.CreateKey(2)
	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, 10, client, server,
	)
	require.NoError(t, err)
	pkScript, err := staticAddress.StaticAddressScript()
	require.NoError(t, err)
	addrMgr, err := address.NewManager(&address.ManagerConfig{
		ChainParams: mock.ChainParams,
	}, 1)
	require.NoError(t, err)
	encodedAddress, err := addrMgr.GetTaprootAddress(client, server, 10)
	require.NoError(t, err)
	addrParams := &script.Parameters{
		ClientPubkey: client,
		ServerPubkey: server,
		Expiry:       10,
		PkScript:     pkScript,
	}

	addrStore := &mockAddressStore{
		params: []*script.Parameters{addrParams},
	}
	addrParams.Label = "list label"

	// Build an address manager using our mock lnd and fake address store.
	addrMgr, err = address.NewManager(&address.ManagerConfig{
		Store:       addrStore,
		WalletKit:   mock.WalletKit,
		ChainParams: mock.ChainParams,
		// ChainNotifier and AddressClient are not needed for this test.
	}, 1)
	require.NoError(t, err)
	_, err = addrMgr.EnsureStaticAddressRoot(ctx)
	require.NoError(t, err)

	// Construct several UTXOs with different confirmation counts.
	makeUtxo := func(idx uint32, confs int64) *lnwallet.Utxo {
		return &lnwallet.Utxo{
			AddressType:   lnwallet.TaprootPubkey,
			Value:         btcutil.Amount(250_000 + int64(idx)),
			Confirmations: confs,
			PkScript:      pkScript,
			OutPoint: wire.OutPoint{
				Hash:  chainhash.Hash{byte(idx + 1)},
				Index: idx,
			},
		}
	}

	utxoUnknown := makeUtxo(0, 0)
	utxoDeposited := makeUtxo(1, 1)
	utxoWithdrawn := makeUtxo(2, 2)
	utxoLoopingIn := makeUtxo(3, 5)
	utxoConfirmedUnknown := makeUtxo(4, 3)

	// Helper to build the deposit manager with specific states.
	buildDepositMgr := func(
		states map[wire.OutPoint]fsm.StateType) *listUnspentDepositManager {

		depMgr := &listUnspentDepositManager{
			byOutpoint: make(map[string]*deposit.Deposit),
		}
		for op, state := range states {
			d := &deposit.Deposit{OutPoint: op}
			d.SetState(state)
			depMgr.byOutpoint[op.String()] = d
		}

		return depMgr
	}

	// Only known Deposited records are available. Unknown deposits and
	// known non-Deposited states are excluded.
	t.Run("only known Deposited included",
		func(t *testing.T) {
			mock.SetListUnspent([]*lnwallet.Utxo{
				utxoUnknown, utxoDeposited, utxoWithdrawn,
				utxoLoopingIn,
			})

			depMgr := buildDepositMgr(map[wire.OutPoint]fsm.StateType{
				utxoDeposited.OutPoint: deposit.Deposited,
				utxoWithdrawn.OutPoint: deposit.Withdrawn,
				utxoLoopingIn.OutPoint: deposit.LoopingIn,
			})

			server := &swapClientServer{
				network:              lndclient.NetworkTestnet,
				staticAddressManager: addrMgr,
				depositManager:       depMgr,
			}

			resp, err := server.ListUnspentDeposits(
				ctx, &looprpc.ListUnspentDepositsRequest{},
			)
			require.NoError(t, err)
			require.Equal(t, 1, depMgr.ensureDepositsFreshCalls)

			// Expect the Deposited utxo only.
			require.Len(t, resp.Utxos, 1)
			got := map[string]struct{}{}
			for _, u := range resp.Utxos {
				got[u.Outpoint] = struct{}{}
				// Confirm address string is non-empty and the
				// same across utxos.
				require.NotEmpty(t, u.StaticAddress)
				require.Equal(t, "list label", u.AddressLabel)
			}
			_, ok := got[utxoDeposited.OutPoint.String()]
			require.True(t, ok)
		})

	// Confirmation depth no longer changes availability; state does.
	t.Run("availability ignores conf depth once deposit state is known",
		func(t *testing.T) {
			mock.SetListUnspent(
				[]*lnwallet.Utxo{
					utxoUnknown, utxoDeposited,
					utxoWithdrawn, utxoLoopingIn,
				})

			depMgr := buildDepositMgr(map[wire.OutPoint]fsm.StateType{
				utxoDeposited.OutPoint: deposit.Deposited,
				utxoWithdrawn.OutPoint: deposit.Withdrawn,
				utxoLoopingIn.OutPoint: deposit.LoopingIn,
			})

			server := &swapClientServer{
				network:              lndclient.NetworkTestnet,
				staticAddressManager: addrMgr,
				depositManager:       depMgr,
			}

			resp, err := server.ListUnspentDeposits(
				ctx, &looprpc.ListUnspentDepositsRequest{},
			)
			require.NoError(t, err)
			require.Equal(t, 1, depMgr.ensureDepositsFreshCalls)

			require.Len(t, resp.Utxos, 1)
			got := map[string]struct{}{}
			for _, u := range resp.Utxos {
				got[u.Outpoint] = struct{}{}
				require.Equal(t, "list label", u.AddressLabel)
			}
			_, ok := got[utxoDeposited.OutPoint.String()]
			require.True(t, ok)
		})

	// An old DB row must not resurrect an output removed by reconciliation.
	t.Run("output disappears during refresh", func(t *testing.T) {
		mock.SetListUnspent([]*lnwallet.Utxo{utxoDeposited})
		depMgr := buildDepositMgr(map[wire.OutPoint]fsm.StateType{
			utxoDeposited.OutPoint: deposit.Deposited,
		})
		depMgr.onEnsureDepositsFresh = func(m *listUnspentDepositManager) {
			mock.SetListUnspent(nil)
			m.activeOutpoints = map[wire.OutPoint]bool{}
		}
		server := &swapClientServer{network: lndclient.NetworkTestnet, staticAddressManager: addrMgr, depositManager: depMgr}
		resp, err := server.ListUnspentDeposits(t.Context(), &looprpc.ListUnspentDepositsRequest{})
		require.NoError(t, err)
		require.Empty(t, resp.Utxos)
		require.Zero(t, depMgr.recordLookupCalls)
	})

	// Wallet visibility alone does not make a historical deposit active.
	t.Run("inactive stored deposit excluded", func(t *testing.T) {
		mock.SetListUnspent([]*lnwallet.Utxo{utxoDeposited})
		depMgr := buildDepositMgr(map[wire.OutPoint]fsm.StateType{
			utxoDeposited.OutPoint: deposit.Deposited,
		})
		depMgr.activeOutpoints = map[wire.OutPoint]bool{}
		server := &swapClientServer{network: lndclient.NetworkTestnet, staticAddressManager: addrMgr, depositManager: depMgr}
		resp, err := server.ListUnspentDeposits(t.Context(), &looprpc.ListUnspentDepositsRequest{})
		require.NoError(t, err)
		require.Empty(t, resp.Utxos)
	})

	// Confirmation counts in the response come from the post-refresh snapshot.
	t.Run("confirmation change during refresh", func(t *testing.T) {
		mock.SetListUnspent([]*lnwallet.Utxo{utxoDeposited})
		depMgr := buildDepositMgr(map[wire.OutPoint]fsm.StateType{
			utxoDeposited.OutPoint: deposit.Deposited,
		})
		depMgr.onEnsureDepositsFresh = func(_ *listUnspentDepositManager) {
			reorged := *utxoDeposited
			reorged.Confirmations = 0
			mock.SetListUnspent([]*lnwallet.Utxo{&reorged})
		}
		server := &swapClientServer{network: lndclient.NetworkTestnet, staticAddressManager: addrMgr, depositManager: depMgr}
		resp, err := server.ListUnspentDeposits(t.Context(), &looprpc.ListUnspentDepositsRequest{})
		require.NoError(t, err)
		require.Len(t, resp.Utxos, 1)
		require.Zero(t, resp.Utxos[0].Confirmations)
	})

	// A wallet-visible UTXO reconciled by EnsureDepositsFresh should be
	// returned in the same ListUnspentDeposits call.
	t.Run("freshly reconciled wallet utxo is included", func(t *testing.T) {
		mock.SetListUnspent([]*lnwallet.Utxo{utxoConfirmedUnknown})

		depMgr := buildDepositMgr(map[wire.OutPoint]fsm.StateType{})
		depMgr.onEnsureDepositsFresh = func(
			m *listUnspentDepositManager) {

			d := &deposit.Deposit{
				OutPoint: utxoConfirmedUnknown.OutPoint,
			}
			d.SetState(deposit.Deposited)
			m.byOutpoint[d.OutPoint.String()] = d
		}

		server := &swapClientServer{
			network:              lndclient.NetworkTestnet,
			staticAddressManager: addrMgr,
			depositManager:       depMgr,
		}

		resp, err := server.ListUnspentDeposits(
			ctx, &looprpc.ListUnspentDepositsRequest{},
		)
		require.NoError(t, err)
		require.Equal(t, 1, depMgr.ensureDepositsFreshCalls)

		require.Len(t, resp.Utxos, 1)
		require.Equal(
			t, utxoConfirmedUnknown.OutPoint.String(),
			resp.Utxos[0].Outpoint,
		)
		require.NotEmpty(t, resp.Utxos[0].StaticAddress)
		require.Equal(t, "list label", resp.Utxos[0].AddressLabel)
	})

	t.Run("responses retain per address metadata", func(t *testing.T) {
		secondAddress, _, err := addrMgr.NewAddress(ctx, "second label")
		require.NoError(t, err)

		secondPkScript, err := txscript.PayToAddrScript(secondAddress)
		require.NoError(t, err)

		secondUtxo := &lnwallet.Utxo{
			AddressType:   lnwallet.TaprootPubkey,
			Value:         250_001,
			Confirmations: 1,
			PkScript:      secondPkScript,
			Hash:          chainhash.Hash{9},
			Index:         9,
		}
		mock.SetListUnspent([]*lnwallet.Utxo{
			utxoDeposited, secondUtxo,
		})

		depMgr := buildDepositMgr(map[wire.OutPoint]fsm.StateType{
			utxoDeposited.OutPoint: deposit.Deposited,
			secondUtxo.OutPoint:    deposit.Deposited,
		})
		server := &swapClientServer{
			network:              lndclient.NetworkTestnet,
			staticAddressManager: addrMgr,
			depositManager:       depMgr,
		}

		resp, err := server.ListUnspentDeposits(
			ctx, &looprpc.ListUnspentDepositsRequest{},
		)
		require.NoError(t, err)
		require.Len(t, resp.Utxos, 2)

		got := make(map[string]*looprpc.Utxo, len(resp.Utxos))
		for _, utxo := range resp.Utxos {
			got[utxo.Outpoint] = utxo
		}
		require.Equal(
			t, encodedAddress.String(),
			got[utxoDeposited.OutPoint.String()].StaticAddress,
		)
		require.Equal(
			t, "list label", got[utxoDeposited.OutPoint.String()].AddressLabel,
		)
		require.Equal(
			t, secondAddress.String(),
			got[secondUtxo.OutPoint.String()].StaticAddress,
		)
		require.Equal(
			t, "second label", got[secondUtxo.OutPoint.String()].AddressLabel,
		)
	})

	for _, tc := range []struct {
		name  string
		label string
	}{
		{name: "updated label is visible", label: "renamed"},
		{name: "cleared label is visible", label: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock.SetListUnspent([]*lnwallet.Utxo{utxoDeposited})
			depMgr := buildDepositMgr(
				map[wire.OutPoint]fsm.StateType{
					utxoDeposited.OutPoint: deposit.Deposited,
				},
			)
			server := &swapClientServer{
				network:              lndclient.NetworkTestnet,
				staticAddressManager: addrMgr,
				depositManager:       depMgr,
				lnd:                  &mock.LndServices,
			}

			_, err := server.UpdateStaticAddressLabel(
				ctx, &looprpc.UpdateStaticAddressLabelRequest{
					StaticAddress: encodedAddress.String(),
					Label:         tc.label,
				},
			)
			require.NoError(t, err)

			resp, err := server.ListUnspentDeposits(
				ctx, &looprpc.ListUnspentDepositsRequest{},
			)
			require.NoError(t, err)
			require.Len(t, resp.Utxos, 1)
			require.Equal(t, tc.label, resp.Utxos[0].AddressLabel)
		})
	}

	t.Run("no static address returns an empty result", func(t *testing.T) {
		addrStore := &mockAddressStore{}
		addrMgr, err := address.NewManager(&address.ManagerConfig{
			Store:       addrStore,
			WalletKit:   mock.WalletKit,
			ChainParams: mock.ChainParams,
		}, 1)
		require.NoError(t, err)

		depMgr := &listUnspentDepositManager{}
		server := &swapClientServer{
			network:              lndclient.NetworkTestnet,
			staticAddressManager: addrMgr,
			depositManager:       depMgr,
		}

		resp, err := server.ListUnspentDeposits(
			ctx, &looprpc.ListUnspentDepositsRequest{},
		)

		require.NoError(t, err)
		require.Empty(t, resp.Utxos)
		require.Equal(t, 1, depMgr.ensureDepositsFreshCalls)
	})
}

// TestSuggestedLoopOutToRPC verifies that SuggestSwaps returns the fields of a
// suggested loop out, including the htlc confirmations that autoloop uses, so
// that the swap does not wait for fewer confirmations when it is dispatched
// by hand.
func TestSuggestedLoopOutToRPC(t *testing.T) {
	out := loop.OutRequest{
		Amount:              500_000,
		OutgoingChanSet:     loopdb.ChannelSet{1, 2},
		MaxSwapFee:          1_000,
		MaxMinerFee:         2_000,
		MaxPrepayAmount:     3_000,
		MaxSwapRoutingFee:   4_000,
		MaxPrepayRoutingFee: 5_000,
		SweepConfTarget:     100,
		HtlcConfirmations:   3,
	}

	rpcOut := suggestedLoopOutToRPC(out)
	require.EqualValues(t, out.Amount, rpcOut.Amt)
	require.Equal(t, []uint64(out.OutgoingChanSet), rpcOut.OutgoingChanSet)
	require.EqualValues(t, out.MaxSwapFee, rpcOut.MaxSwapFee)
	require.EqualValues(t, out.MaxMinerFee, rpcOut.MaxMinerFee)
	require.EqualValues(t, out.MaxPrepayAmount, rpcOut.MaxPrepayAmt)
	require.EqualValues(
		t, out.MaxSwapRoutingFee, rpcOut.MaxSwapRoutingFee,
	)
	require.EqualValues(
		t, out.MaxPrepayRoutingFee, rpcOut.MaxPrepayRoutingFee,
	)
	require.Equal(t, out.SweepConfTarget, rpcOut.SweepConfTarget)
	require.Equal(t, out.HtlcConfirmations, rpcOut.HtlcConfirmations)
}

type assetReservationRPCManager struct {
	record        *assetreservation.Reservation
	records       []*assetreservation.Reservation
	state         fsm.StateType
	activeOnly    bool
	approval      *looprpc.ApproveAssetReservationRequest
	approvalErr   error
	approvalState fsm.StateType
	buys          int
	skipProbe     bool
}

func (m *assetReservationRPCManager) DiscoverAssets(context.Context) (
	[]*looprpc.ClientReservationAsset, error) {

	return []*looprpc.ClientReservationAsset{{
		Name: "test", AssetId: m.record.AssetID[:],
	}}, nil
}

func TestDiscoverReservationAssets(t *testing.T) {
	s := &swapClientServer{}
	req := &looprpc.DiscoverClientAssetsRequest{}
	_, err := s.DiscoverAssets(t.Context(), req)
	require.Equal(t, codes.Unavailable, status.Code(err))

	m := &assetReservationRPCManager{
		record: &assetreservation.Reservation{
			Terms: assetreservation.Terms{AssetID: [32]byte{1}},
		},
	}
	s.assetReservationManager = m
	res, err := s.DiscoverAssets(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, res.Assets, 1)
	require.Equal(t, m.record.AssetID[:], res.Assets[0].AssetId)
	require.Zero(t, m.buys)
}

func (m *assetReservationRPCManager) NewPurchase(_ context.Context,
	_ assetreservation.ID, _ assetreservation.AssetSelector, _ uint64, skipProbe bool) (
	*assetreservation.Reservation, error) {

	m.buys++
	m.skipProbe = skipProbe
	return m.record, nil
}

func (m *assetReservationRPCManager) Get(context.Context, assetreservation.ID) (
	*assetreservation.Reservation, error) {

	return m.record, nil
}

func (m *assetReservationRPCManager) List(_ context.Context,
	filter assetreservation.StateFilter) (
	[]*assetreservation.Reservation, error) {

	m.state = filter.State
	m.activeOnly = filter.ActiveOnly
	records := m.records
	if records == nil {
		records = []*assetreservation.Reservation{m.record}
	}
	var matches []*assetreservation.Reservation
	for _, r := range records {
		if filter.ActiveOnly && assetreservation.IsFinal(r.State) {
			continue
		}
		if filter.State == "" || filter.State == r.State {
			matches = append(matches, r)
		}
	}
	return matches, nil
}

func TestAssetReservationRPCStateFilterPagination(t *testing.T) {
	m := &assetReservationRPCManager{}
	for i, state := range []fsm.StateType{
		assetreservation.Ready, assetreservation.Expired,
		assetreservation.AwaitApproval, assetreservation.Canceled,
		assetreservation.Ready,
	} {
		r := testRPCAssetReservation()
		r.ID, r.State = assetreservation.ID{byte(i + 1)}, state
		m.records = append(m.records, r)
	}
	s := &swapClientServer{assetReservationManager: m}
	req := &looprpc.ListClientAssetReservationsRequest{
		Limit: 1, State: "Ready",
	}
	for i, id := range []byte{1, 5} {
		page, err := s.List(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, assetreservation.Ready, m.state)
		require.Len(t, page.Reservations, 1)
		require.Equal(t, id, page.Reservations[0].ReservationId[0])
		if i == 0 {
			require.NotEmpty(t, page.NextAfterId)
		} else {
			require.Empty(t, page.NextAfterId)
		}
		req.AfterId = page.NextAfterId
	}
	page, err := s.List(t.Context(), &looprpc.ListClientAssetReservationsRequest{})
	require.NoError(t, err)
	require.Len(t, page.Reservations, 5)
	page, err = s.List(t.Context(), &looprpc.ListClientAssetReservationsRequest{
		State: "NeedAdminAttention",
	})
	require.NoError(t, err)
	require.Empty(t, page.Reservations)
	// State names are case-sensitive.
	_, err = s.List(t.Context(), &looprpc.ListClientAssetReservationsRequest{
		State: strings.ToLower(string(assetreservation.Ready)),
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = s.List(t.Context(), &looprpc.ListClientAssetReservationsRequest{
		State: "Ready", ActiveOnly: true,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Active-only filtering must survive pagination and retain reservations
	// awaiting administrative attention, as startup recovery does.
	admin := testRPCAssetReservation()
	admin.ID, admin.State = assetreservation.ID{6}, assetreservation.NeedAdminAttention
	m.records = append(m.records, admin)
	req = &looprpc.ListClientAssetReservationsRequest{
		Limit: 2, ActiveOnly: true,
	}
	var ids []byte
	for {
		page, err := s.List(t.Context(), req)
		require.NoError(t, err)
		require.True(t, m.activeOnly)
		require.Empty(t, m.state)
		for _, r := range page.Reservations {
			ids = append(ids, r.ReservationId[0])
		}
		if len(page.NextAfterId) == 0 {
			break
		}
		req.AfterId = page.NextAfterId
	}
	require.Equal(t, []byte{1, 3, 5, 6}, ids)
}

func (m *assetReservationRPCManager) Approve(_ context.Context,
	_ assetreservation.ID, a *looprpc.ApproveAssetReservationRequest) (
	*assetreservation.Reservation, error) {

	if err := m.record.CheckApproval(a); err != nil {
		return nil, err
	}
	m.approval = a
	if m.approvalState != "" {
		m.record.State = m.approvalState
	}
	return m.record, m.approvalErr
}

func TestAssetReservationRPCRequiresSeparateApproval(t *testing.T) {
	r := testRPCAssetReservation()
	r.FundingOutpoint = &wire.OutPoint{
		Index: 1,
	}
	r.Probes = assetreservation.ProbeResults{
		Main:          assetreservation.ProbeSucceeded,
		CheckedAt:     time.Now(),
		MainFeeMsat:   10_000,
		FeeKnown:      true,
		PrepayFeeMsat: 11,
	}
	m := &assetReservationRPCManager{
		record: r,
	}
	s := &swapClientServer{
		assetReservationManager: m,
	}
	got, err := s.Buy(t.Context(), &looprpc.BuyAssetReservationRequest{
		ReservationId: r.ID[:],
		AssetId:       r.AssetID[:],
		Amount:        r.Amount,
	})
	require.NoError(t, err)
	require.Equal(t, r.Fee, got.AssetFee)
	require.EqualValues(t, 10_000, got.MainProbeFeeMsat)
	require.True(t, got.ProbeFeeKnown)
	require.EqualValues(t, 11, got.EstimatedPrepayRouteFeeMsat)
	require.Nil(t, m.approval)
	selector := &looprpc.ClientAssetReservationSelector{
		Selector: &looprpc.ClientAssetReservationSelector_Outpoint{
			Outpoint: r.FundingOutpoint.String(),
		},
	}
	_, err = s.Get(t.Context(), selector)
	require.NoError(t, err)
	require.Equal(t, 1, m.buys)
	require.Nil(t, m.approval)

	a := &looprpc.ApproveAssetReservationRequest{
		Reservation:     selector,
		QuoteHash:       got.QuoteHash,
		MaxRouteFeeMsat: 1000,
	}
	a.QuoteHash[0] ^= 1
	_, err = s.Approve(t.Context(), a)
	require.Error(t, err)
	require.Nil(t, m.approval)
	a.QuoteHash[0] ^= 1
	_, err = s.Approve(t.Context(), a)
	require.NoError(t, err)
	require.NotNil(t, m.approval)
}

func TestAssetReservationRPCDisabled(t *testing.T) {
	s := &swapClientServer{}
	_, err := s.Buy(t.Context(), &looprpc.BuyAssetReservationRequest{})
	require.Error(t, err)
	_, err = s.List(t.Context(), &looprpc.ListClientAssetReservationsRequest{})
	require.Error(t, err)
}

func TestAssetReservationRPCSkipProbe(t *testing.T) {
	r := testRPCAssetReservation()
	r.SkipProbe = true
	m := &assetReservationRPCManager{
		record: r,
	}
	s := &swapClientServer{
		assetReservationManager: m,
	}
	got, err := s.Buy(t.Context(), &looprpc.BuyAssetReservationRequest{
		ReservationId: r.ID[:],
		AssetId:       r.AssetID[:],
		Amount:        r.Amount,
		SkipProbe:     true,
	})
	require.NoError(t, err)
	require.True(t, m.skipProbe)
	require.True(t, got.SkipProbe)
	require.Zero(t, got.MainProbe)
	require.Zero(t, got.ProbesCheckedAt)
	require.Nil(t, m.approval)

	a := &looprpc.ApproveAssetReservationRequest{
		Reservation: &looprpc.ClientAssetReservationSelector{
			Selector: &looprpc.ClientAssetReservationSelector_ReservationId{
				ReservationId: r.ID[:],
			},
		},
		QuoteHash:       got.QuoteHash,
		MaxRouteFeeMsat: 1000,
	}
	_, err = s.Approve(t.Context(), a)
	require.Error(t, err)
	require.Nil(t, m.approval)
	a.SkipProbe = true
	_, err = s.Approve(t.Context(), a)
	require.NoError(t, err)
	require.True(t, m.approval.SkipProbe)
}

// testRPCAssetReservation supplies the saved terms exposed by the RPC handlers.
func testRPCAssetReservation() *assetreservation.Reservation {
	return &assetreservation.Reservation{
		ID:                    assetreservation.ID{1},
		State:                 assetreservation.AwaitApproval,
		AssetID:               [32]byte{2},
		Amount:                10000,
		Fee:                   11,
		CSVDelay:              1440,
		RequiredConfirmations: 3,
		ExecutionDelta:        90,
		Quote: &swapserverrpc.AssetReservationQuote{
			ReservationId:           []byte{1},
			PrepayAmountMsat:        11000,
			EstimatedMainAmountMsat: 10000000,
			ExpiresAt:               1900000000,
		},
	}
}

func TestAssetReservationRPCReportsCommittedApproval(t *testing.T) {
	for _, state := range []fsm.StateType{
		assetreservation.PayPrepay, assetreservation.WaitForDelivery,
		assetreservation.VerifyReservation, assetreservation.Ready,
		assetreservation.AwaitApproval,
	} {
		t.Run(string(state), func(t *testing.T) {
			r := testRPCAssetReservation()
			m := &assetReservationRPCManager{
				record: r, approvalState: state,
				approvalErr: errors.New("lost payment reply"),
			}
			s := &swapClientServer{assetReservationManager: m}
			quoteHash, err := assetreservation.QuoteHash(r.Quote)
			require.NoError(t, err)
			got, err := s.Approve(t.Context(), &looprpc.ApproveAssetReservationRequest{
				Reservation: &looprpc.ClientAssetReservationSelector{
					Selector: &looprpc.ClientAssetReservationSelector_ReservationId{
						ReservationId: r.ID[:],
					},
				},
				QuoteHash: quoteHash[:], SkipProbe: true,
			})
			if state == assetreservation.AwaitApproval {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, string(state), got.State)
			}
		})
	}
}
