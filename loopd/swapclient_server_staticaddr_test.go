package loopd

import (
	"context"
	"math"
	"testing"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/lightninglabs/loop"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/loopin"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/staticaddr/withdraw"
	"github.com/lightninglabs/loop/swap"
	mock_lnd "github.com/lightninglabs/loop/test"
)

type staticAddrTestLightningClient struct {
	lndclient.LightningClient
}

func (c *staticAddrTestLightningClient) GetInfo(context.Context) (
	*lndclient.Info, error) {

	return &lndclient.Info{
		BlockHeight:   1,
		BestBlockHash: chainhash.Hash{1},
		SyncedToChain: true,
	}, nil
}

// staticAddrTestLoopInQuoter records the Loop In quote request it receives.
type staticAddrTestLoopInQuoter struct {
	request *loop.LoopInQuoteRequest
}

// LoopInQuote records the request and returns an empty quote.
func (q *staticAddrTestLoopInQuoter) LoopInQuote(_ context.Context,
	request *loop.LoopInQuoteRequest) (*loop.LoopInQuote, error) {

	q.request = request

	return &loop.LoopInQuote{}, nil
}

type staticAddrDepositStore struct {
	deposit.Store

	allDeposits []*deposit.Deposit
	byOutpoint  map[string]*deposit.Deposit
}

// CreateDeposit implements deposit.Store for static address server tests.
func (s *staticAddrDepositStore) CreateDeposit(context.Context,
	*deposit.Deposit) error {

	return nil
}

// UpdateDeposit implements deposit.Store for static address server tests.
func (s *staticAddrDepositStore) UpdateDeposit(context.Context,
	*deposit.Deposit) error {

	return nil
}

// GetDeposit implements deposit.Store for static address server tests.
func (s *staticAddrDepositStore) GetDeposit(context.Context,
	deposit.ID) (*deposit.Deposit, error) {

	return nil, nil
}

// DepositForOutpoint returns the deposit for the requested outpoint.
func (s *staticAddrDepositStore) DepositForOutpoint(_ context.Context,
	outpoint string) (*deposit.Deposit, error) {

	if deposit, ok := s.byOutpoint[outpoint]; ok {
		return deposit, nil
	}

	return nil, deposit.ErrDepositNotFound
}

// AllDeposits returns all deposits seeded into the test store.
func (s *staticAddrDepositStore) AllDeposits(context.Context) (
	[]*deposit.Deposit, error) {

	return s.allDeposits, nil
}

// SetOnchainCosts implements deposit.Store for static address server tests.
func (s *staticAddrDepositStore) SetOnchainCosts(context.Context,
	map[deposit.ID]deposit.OnchainCost) error {

	return nil
}

type staticAddrTestAddressManager struct {
	params *address.AddressParameters
}

func newStaticAddrTestAddressManager() *staticAddrTestAddressManager {
	_, client := mock_lnd.CreateKey(1)
	_, server := mock_lnd.CreateKey(2)

	return &staticAddrTestAddressManager{
		params: &address.AddressParameters{
			ID:           1,
			ClientPubkey: client,
			ServerPubkey: server,
			Expiry:       10,
			PkScript:     []byte("pkscript"),
		},
	}
}

func (s *staticAddrTestAddressManager) GetStaticAddressParameters(
	context.Context) (*script.Parameters, error) {

	return s.params, nil
}

func (s *staticAddrTestAddressManager) GetStaticAddressID(
	context.Context, []byte) (int32, error) {

	return s.params.ID, nil
}

func (s *staticAddrTestAddressManager) GetParameters(
	pkScript []byte) *address.AddressParameters {

	params := *s.params
	params.PkScript = pkScript

	return &params
}

func (s *staticAddrTestAddressManager) GetStaticAddress(
	context.Context) (*script.StaticAddress, error) {

	return nil, nil
}

func (s *staticAddrTestAddressManager) ListUnspent(context.Context,
	int32, int32) ([]*lnwallet.Utxo, error) {

	return nil, nil
}

func (s *staticAddrTestAddressManager) GetTaprootAddress(
	*btcec.PublicKey, *btcec.PublicKey, int64) (*btcaddr.AddressTaproot,
	error) {

	return nil, nil
}

// newTestDepositManager creates a deposit manager backed by seeded deposits.
func newTestDepositManager(
	deposits ...*deposit.Deposit) *deposit.Manager {

	byOutpoint := make(map[string]*deposit.Deposit, len(deposits))
	for _, deposit := range deposits {
		byOutpoint[deposit.OutPoint.String()] = deposit
	}

	return deposit.NewManager(&deposit.ManagerConfig{
		LightningClient: &staticAddrTestLightningClient{},
		AddressManager:  newStaticAddrTestAddressManager(),
		Store: &staticAddrDepositStore{
			allDeposits: deposits,
			byOutpoint:  byOutpoint,
		},
	})
}

// newTestStaticAddressContext creates static address test dependencies.
func newTestStaticAddressContext(t *testing.T, expiry uint32) (*address.Manager,
	*mock_lnd.LndMockServices) {

	t.Helper()
	return newTestStaticAddressContextWithStore(t, expiry, &mockAddressStore{})
}

func newTestStaticAddressContextWithStore(t *testing.T, expiry uint32,
	addrStore address.Store) (*address.Manager, *mock_lnd.LndMockServices) {

	t.Helper()
	mock := mock_lnd.NewMockLnd()
	// Seed the first legacy key so the manager can reconcile the mock
	// wallet counter before it issues receive and change addresses.
	_, client := mock_lnd.CreateKey(0)
	_, server := mock_lnd.CreateKey(2)
	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, int64(expiry), client, server,
	)
	require.NoError(t, err)
	pkScript, err := staticAddress.StaticAddressScript()
	require.NoError(t, err)

	err = addrStore.CreateStaticAddress(t.Context(), &script.Parameters{
		ClientPubkey: client, ServerPubkey: server, Expiry: expiry,
		PkScript: pkScript,
		KeyLocator: keychain.KeyLocator{
			Family: keychain.KeyFamily(swap.StaticSingleAddressKeyFamily),
		},
	})
	require.NoError(t, err)

	addrMgr, err := address.NewManager(&address.ManagerConfig{
		Store:         addrStore,
		WalletKit:     mock.WalletKit,
		ChainParams:   mock.ChainParams,
		ChainNotifier: mock.ChainNotifier,
	}, 1)
	require.NoError(t, err)

	initChan := make(chan struct{})
	go func() {
		_ = addrMgr.Run(t.Context(), initChan)
	}()
	select {
	case <-initChan:
	case <-t.Context().Done():
		t.Fatal("address manager initialization canceled")
	}

	return addrMgr, mock
}

// TestNewStaticAddressDoesNotFund verifies address creation never invokes the
// wallet's SendCoins method, even with the removed funding field on the wire.
func TestNewStaticAddressDoesNotFund(t *testing.T) {
	t.Parallel()

	addrMgr, _ := newTestStaticAddressContext(t, 10)
	// Leave the wallet dependency nil so any funding access fails the test.
	server := &swapClientServer{staticAddressManager: addrMgr}

	// An old experimental client could still serialize funding as field 2.
	// Protobuf preserves it as unknown data, but the address RPC cannot spend.
	funding, err := proto.Marshal(&lnrpc.SendCoinsRequest{SendAll: true})
	require.NoError(t, err)
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, funding)
	req := &looprpc.NewStaticAddressRequest{}
	require.NoError(t, proto.Unmarshal(encoded, req))

	first, err := server.NewStaticAddress(t.Context(), req)
	require.NoError(t, err)
	second, err := server.NewStaticAddress(
		t.Context(), &looprpc.NewStaticAddressRequest{},
	)
	require.NoError(t, err)
	require.NotEmpty(t, first.Address)
	require.NotEqual(t, first.Address, second.Address)
	require.EqualValues(t, 10, first.Expiry)
}

// TestListStaticAddressDepositsReturnsVisibleDeposits verifies normal deposit
// listings include visible deposit records.
func TestListStaticAddressDepositsReturnsVisibleDeposits(t *testing.T) {
	t.Parallel()

	available := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{2},
			Index: 2,
		},
	}
	available.SetState(deposit.Deposited)

	addrMgr, lnd := newTestStaticAddressContext(t, 10)
	addresses, err := addrMgr.GetAllAddresses(context.Background())
	require.NoError(t, err)
	require.Len(t, addresses, 1)
	available.AddressParams = addresses[0]

	expectedAddr, err := addrMgr.GetTaprootAddress(
		addresses[0].ClientPubkey, addresses[0].ServerPubkey,
		int64(addresses[0].Expiry),
	)
	require.NoError(t, err)

	server := &swapClientServer{
		network:              lndclient.NetworkTestnet,
		depositManager:       newTestDepositManager(available),
		staticAddressManager: addrMgr,
		lnd:                  &lnd.LndServices,
	}

	resp, err := server.ListStaticAddressDeposits(
		context.Background(), &looprpc.ListStaticAddressDepositsRequest{},
	)
	require.NoError(t, err)
	require.Len(t, resp.FilteredDeposits, 1)
	require.Equal(
		t, available.OutPoint.String(),
		resp.FilteredDeposits[0].Outpoint,
	)
	require.Equal(
		t, expectedAddr.String(),
		resp.FilteredDeposits[0].StaticAddress,
	)
}

// TestListStaticAddressDepositsIncludesLabels verifies deposit listings carry
// the current address label and the lnd label of the funding transaction.
func TestListStaticAddressDepositsIncludesLabels(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	ctx := context.Background()
	addrMgr, lnd := newTestStaticAddressContext(t, 10)
	addresses, err := addrMgr.GetAllAddresses(ctx)
	require.NoError(t, err)
	require.Len(t, addresses, 1)

	// Relabel after the deposit captured its address parameters, so the
	// listing must read the label from the manager's active snapshot.
	params := addresses[0]
	err = addrMgr.UpdateStaticAddressLabel(ctx, params.PkScript, "treasury")
	require.NoError(t, err)

	fundingTx := wire.NewMsgTx(2)
	fundingTx.AddTxOut(wire.NewTxOut(100_000, params.PkScript))
	lnd.Transactions = append(lnd.Transactions, lndclient.Transaction{
		Tx:    fundingTx,
		Label: "September top-up",
	})

	labeled := &deposit.Deposit{
		Hash:          fundingTx.TxHash(),
		Index:         0,
		AddressParams: params,
	}
	labeled.SetState(deposit.Deposited)

	// lnd doesn't know this deposit's transaction, so its funding label
	// stays empty without failing the listing.
	unknown := &deposit.Deposit{
		Hash:          chainhash.Hash{4},
		Index:         1,
		AddressParams: params,
	}
	unknown.SetState(deposit.Deposited)

	walletKit := &txLookupCountingWalletKit{WalletKitClient: lnd.WalletKit}
	lndServices := lnd.LndServices
	lndServices.WalletKit = walletKit
	server := &swapClientServer{
		network:              lndclient.NetworkTestnet,
		depositManager:       newTestDepositManager(labeled, unknown),
		staticAddressManager: addrMgr,
		lnd:                  &lndServices,
	}

	resp, err := server.ListStaticAddressDeposits(
		ctx, &looprpc.ListStaticAddressDepositsRequest{},
	)
	require.NoError(t, err)
	require.Len(t, resp.FilteredDeposits, 2)
	require.Equal(t, 2, walletKit.lookups)

	byOutpoint := make(map[string]*looprpc.Deposit)
	for _, d := range resp.FilteredDeposits {
		byOutpoint[d.Outpoint] = d
	}

	got := byOutpoint[labeled.OutPoint.String()]
	require.NotNil(t, got)
	require.Equal(t, "treasury", got.AddressLabel)
	require.Equal(t, "September top-up", got.FundingTxLabel)

	got = byOutpoint[unknown.OutPoint.String()]
	require.NotNil(t, got)
	require.Equal(t, "treasury", got.AddressLabel)
	require.Empty(t, got.FundingTxLabel)

	// Callers that only select deposits can skip the wallet lookups. Address
	// labels are local and still returned.
	walletKit.lookups = 0
	resp, err = server.ListStaticAddressDeposits(
		ctx, &looprpc.ListStaticAddressDepositsRequest{
			SkipFundingTxLabels: true,
		},
	)
	require.NoError(t, err)
	require.Len(t, resp.FilteredDeposits, 2)
	require.Zero(t, walletKit.lookups)
	for _, d := range resp.FilteredDeposits {
		require.Equal(t, "treasury", d.AddressLabel)
		require.Empty(t, d.FundingTxLabel)
	}
}

func TestListStaticAddresses(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	ctx := t.Context()
	db := loopdb.NewTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	addrMgr, lnd := newTestStaticAddressContextWithStore(
		t, 10, address.NewSqlStore(db.BaseDB),
	)
	newAddress := func(label string) *address.AddressParameters {
		t.Helper()
		params, err := addrMgr.NewReceiveAddress(ctx, label)
		require.NoError(t, err)
		return params
	}
	funded := newAddress("old label")
	unfunded := newAddress("treasury")
	combined := newAddress("treasury, ops")
	ops := newAddress("ops")
	mixedCase := newAddress("Treasury")
	change, err := addrMgr.NewChangeAddress(
		ctx, [][]byte{mixedCase.PkScript},
	)
	require.NoError(t, err)
	err = addrMgr.UpdateStaticAddressLabel(ctx, funded.PkScript, "treasury")
	require.NoError(t, err)

	first := &deposit.Deposit{Index: 1, AddressParams: funded}
	second := &deposit.Deposit{Index: 2, AddressParams: funded}
	third := &deposit.Deposit{Index: 3, AddressParams: ops}
	other := &deposit.Deposit{Hash: chainhash.Hash{1}, AddressParams: combined}
	first.SetState(deposit.Deposited)
	second.SetState(deposit.Deposited)
	third.SetState(deposit.Withdrawn)
	other.SetState(deposit.Deposited)

	store := deposit.NewSqlStore(db.BaseDB)
	for _, d := range []*deposit.Deposit{first, second, third, other} {
		d.ID, err = deposit.GetRandomDepositID()
		require.NoError(t, err)
		d.TimeOutSweepPkScript = funded.PkScript
		require.NoError(t, store.CreateDeposit(ctx, d))
	}
	// Only the latest state is visible after the second deposit is spent.
	second.SetState(deposit.Withdrawn)
	second.Lock()
	err = store.UpdateDeposit(ctx, second)
	second.Unlock()
	require.NoError(t, err)

	wallet := &txLookupCountingWalletKit{WalletKitClient: lnd.WalletKit}
	lndServices := lnd.LndServices
	lndServices.WalletKit = wallet
	server := &swapClientServer{
		network:              lndclient.NetworkTestnet,
		staticAddressManager: addrMgr,
		depositManager:       deposit.NewManager(&deposit.ManagerConfig{Store: store}),
		lnd:                  &lndServices,
	}
	search := func(state looprpc.DepositState,
		labels ...string) []*looprpc.StaticAddressInfo {

		t.Helper()
		wallet.lookups = 0
		resp, err := server.ListStaticAddresses(
			ctx, &looprpc.ListStaticAddressesRequest{
				Labels:          labels,
				StateFilter:     state,
				IncludeDeposits: true,
			},
		)
		require.NoError(t, err)
		return resp.Addresses
	}
	addrString := func(params *address.AddressParameters) string {
		t.Helper()
		addr, err := address.GetTaprootAddressFromScript(
			params.PkScript, lnd.ChainParams,
		)
		require.NoError(t, err)
		return addr.String()
	}

	groups := search(looprpc.DepositState_UNKNOWN_STATE, "treasury", "ops", "ops")
	require.Len(t, groups, 3)
	require.Equal(t, addrString(funded), groups[0].StaticAddress)
	require.Equal(t, "treasury", groups[0].AddressLabel)
	require.Len(t, groups[0].Deposits, 2)
	require.Equal(t, first.OutPoint.String(), groups[0].Deposits[0].Outpoint)
	require.Equal(t, second.OutPoint.String(), groups[0].Deposits[1].Outpoint)
	require.Equal(t, "treasury", groups[0].Deposits[0].AddressLabel)
	require.Equal(t, addrString(unfunded), groups[1].StaticAddress)
	require.Empty(t, groups[1].Deposits)
	require.Equal(t, addrString(ops), groups[2].StaticAddress)
	require.Len(t, groups[2].Deposits, 1)
	require.Equal(t, third.OutPoint.String(), groups[2].Deposits[0].Outpoint)
	require.Equal(t, 1, wallet.lookups)

	// Paging by address must leave the complete deposit group intact,
	// including when an address has more deposits than the page size.
	pageReq := &looprpc.ListStaticAddressesRequest{
		Labels:          []string{"treasury", "ops"},
		IncludeDeposits: true,
		PageSize:        1,
	}
	for i, want := range groups {
		page, err := server.ListStaticAddresses(ctx, pageReq)
		require.NoError(t, err)
		require.Len(t, page.Addresses, 1)
		require.True(t, proto.Equal(want, page.Addresses[0]))
		if i == len(groups)-1 {
			require.Zero(t, page.NextAfterId)
		} else {
			require.Greater(t, page.NextAfterId, pageReq.AfterId)
		}
		pageReq.AfterId = page.NextAfterId
	}

	// A state filter leaves out the addresses that have no deposit in that
	// state: the unfunded address and the one whose deposit is in another
	// state.
	groups = search(looprpc.DepositState_DEPOSITED, "treasury", "ops")
	require.Len(t, groups, 1)
	require.Equal(t, addrString(funded), groups[0].StaticAddress)
	require.Len(t, groups[0].Deposits, 1)
	require.Equal(t, first.OutPoint.String(), groups[0].Deposits[0].Outpoint)

	// No address has a deposit in this state.
	require.Empty(t, search(
		looprpc.DepositState_EXPIRED, "treasury", "ops",
	))

	// A page whose addresses are all left out is empty, but still points
	// at the next page, so paging reaches every matching address.
	pageReq = &looprpc.ListStaticAddressesRequest{
		Labels:          []string{"treasury", "ops"},
		IncludeDeposits: true,
		StateFilter:     looprpc.DepositState_DEPOSITED,
		PageSize:        1,
	}
	var paged []*looprpc.StaticAddressInfo
	emptyPages := 0
	for {
		page, err := server.ListStaticAddresses(ctx, pageReq)
		require.NoError(t, err)
		if len(page.Addresses) == 0 && page.NextAfterId != 0 {
			emptyPages++
		}
		paged = append(paged, page.Addresses...)
		if page.NextAfterId == 0 {
			break
		}
		require.Greater(t, page.NextAfterId, pageReq.AfterId)
		pageReq.AfterId = page.NextAfterId
	}
	require.Len(t, paged, 1)
	require.True(t, proto.Equal(groups[0], paged[0]))
	require.Positive(t, emptyPages)

	groups = search(looprpc.DepositState_UNKNOWN_STATE, "treasury, ops")
	require.Len(t, groups, 1)
	require.Equal(t, addrString(combined), groups[0].StaticAddress)

	require.Empty(t, search(looprpc.DepositState_UNKNOWN_STATE, "old label"))
	require.Zero(t, wallet.lookups)
	require.Len(t, search(looprpc.DepositState_UNKNOWN_STATE, ""), 1)
	require.Zero(t, wallet.lookups)

	// The default lists all saved addresses, even without an lnd connection.
	server.lnd = nil
	all, err := server.ListStaticAddresses(
		ctx, &looprpc.ListStaticAddressesRequest{},
	)
	require.NoError(t, err)
	require.Len(t, all.Addresses, 7)
	require.Zero(t, all.NextAfterId)
	for _, addr := range all.Addresses {
		require.Empty(t, addr.Deposits)
	}
	require.Equal(t, looprpc.StaticAddressType_STATIC_ADDRESS_TYPE_LEGACY,
		all.Addresses[0].Type)
	receive := all.Addresses[1]
	require.Equal(t, addrString(funded), receive.StaticAddress)
	require.Equal(t, looprpc.StaticAddressType_STATIC_ADDRESS_TYPE_RECEIVE,
		receive.Type)
	require.EqualValues(t, funded.KeyLocator.Family, receive.KeyFamily)
	require.Equal(t, funded.KeyLocator.Index, receive.KeyIndex)
	require.Equal(t, funded.Expiry, receive.Expiry)
	require.Equal(t, funded.InitiationHeight, receive.InitiationHeight)
	require.EqualValues(t, funded.ProtocolVersion, receive.ProtocolVersion)
	require.Equal(t, addrString(change), all.Addresses[6].StaticAddress)
	require.Equal(t, looprpc.StaticAddressType_STATIC_ADDRESS_TYPE_CHANGE,
		all.Addresses[6].Type)

	lastPage, err := server.ListStaticAddresses(
		ctx, &looprpc.ListStaticAddressesRequest{
			AfterId:  math.MaxInt32,
			PageSize: maxStaticAddressPageSize,
		},
	)
	require.NoError(t, err)
	require.Empty(t, lastPage.Addresses)
	require.Zero(t, lastPage.NextAfterId)

	for _, req := range []*looprpc.ListStaticAddressesRequest{
		{AfterId: math.MaxInt32 + 1}, {AfterId: math.MaxUint32},
		{PageSize: maxStaticAddressPageSize + 1}, {PageSize: math.MaxUint32},
		{StateFilter: looprpc.DepositState_DEPOSITED},
		{StateFilter: 100, IncludeDeposits: true},
	} {
		_, err := server.ListStaticAddresses(ctx, req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

// txLookupCountingWalletKit counts funding transaction lookups.
type txLookupCountingWalletKit struct {
	lndclient.WalletKitClient

	lookups int
}

// GetTransaction records the lookup and delegates to the wrapped wallet.
func (w *txLookupCountingWalletKit) GetTransaction(ctx context.Context,
	txid chainhash.Hash) (lndclient.Transaction, error) {

	w.lookups++

	return w.WalletKitClient.GetTransaction(ctx, txid)
}

// TestStaticAddressWithdrawalIncludesDepositAddress verifies withdrawal
// listings use the common deposit conversion path, including the address that
// received each deposit.
func TestStaticAddressWithdrawalIncludesDepositAddress(t *testing.T) {
	t.Parallel()

	addrMgr, _ := newTestStaticAddressContext(t, 10)
	addresses, err := addrMgr.GetAllAddresses(context.Background())
	require.NoError(t, err)
	require.Len(t, addresses, 1)

	expectedAddr, err := addrMgr.GetTaprootAddress(
		addresses[0].ClientPubkey, addresses[0].ServerPubkey,
		int64(addresses[0].Expiry),
	)
	require.NoError(t, err)

	d := &deposit.Deposit{
		Hash:          chainhash.Hash{3},
		Index:         3,
		AddressParams: addresses[0],
	}
	d.SetState(deposit.Withdrawn)

	server := &swapClientServer{
		network: lndclient.NetworkTestnet,
	}
	rpcWithdrawal, err := server.rpcStaticAddressWithdrawal(
		withdraw.Withdrawal{
			Deposits: []*deposit.Deposit{d},
		},
	)
	require.NoError(t, err)
	require.Len(t, rpcWithdrawal.Deposits, 1)
	require.Equal(
		t, expectedAddr.String(),
		rpcWithdrawal.Deposits[0].StaticAddress,
	)
}

func TestRPCDepositRequiresAddressParams(t *testing.T) {
	t.Parallel()

	d := &deposit.Deposit{
		Hash:  chainhash.Hash{7},
		Index: 7,
	}

	server := &swapClientServer{}
	rpcDeposit, err := server.rpcDeposit(d)
	require.Nil(t, rpcDeposit)
	require.ErrorContains(
		t, err, "missing static address parameters for deposit "+
			d.OutPoint.String(),
	)
}

func TestPopulateBlocksUntilExpiryUsesOwningAddress(t *testing.T) {
	t.Parallel()

	const confirmationHeight = int64(590)
	first := &deposit.Deposit{
		Hash:               chainhash.Hash{8},
		Index:              8,
		ConfirmationHeight: confirmationHeight,
		AddressParams: &script.Parameters{
			Expiry: 20,
		},
	}
	second := &deposit.Deposit{
		Hash:               chainhash.Hash{9},
		Index:              9,
		ConfirmationHeight: confirmationHeight,
		AddressParams: &script.Parameters{
			Expiry: 40,
		},
	}
	rpcDeposits := []*looprpc.Deposit{
		{
			Outpoint:           first.OutPoint.String(),
			ConfirmationHeight: confirmationHeight,
		},
		{
			Outpoint:           second.OutPoint.String(),
			ConfirmationHeight: confirmationHeight,
		},
	}

	lnd := mock_lnd.NewMockLnd()
	server := &swapClientServer{lnd: &lnd.LndServices}
	err := server.populateBlocksUntilExpiry(
		t.Context(), []*deposit.Deposit{first, second}, rpcDeposits,
	)
	require.NoError(t, err)
	require.EqualValues(t, 10, rpcDeposits[0].BlocksUntilExpiry)
	require.EqualValues(t, 30, rpcDeposits[1].BlocksUntilExpiry)
}

func TestStaticAddressLoopInResponseIncludesDepositAddress(t *testing.T) {
	t.Parallel()

	addrMgr, lnd := newTestStaticAddressContext(t, 10)
	addresses, err := addrMgr.GetAllAddresses(t.Context())
	require.NoError(t, err)
	require.Len(t, addresses, 1)

	d := &deposit.Deposit{
		Hash:               chainhash.Hash{10},
		Index:              10,
		Value:              100_000,
		ConfirmationHeight: 590,
		AddressParams:      addresses[0],
	}
	d.SetState(deposit.LoopingIn)
	loopIn := &loopin.StaticAddressLoopIn{
		SwapHash: lntypes.Hash{10},
		Deposits: []*deposit.Deposit{d},
	}

	server := &swapClientServer{
		network:              lndclient.NetworkTestnet,
		staticAddressManager: addrMgr,
		lnd:                  &lnd.LndServices,
	}
	resp, err := server.rpcStaticAddressLoopInResponse(
		t.Context(), loopIn,
	)
	require.NoError(t, err)
	require.Len(t, resp.UsedDeposits, 1)

	expectedAddr, err := addrMgr.GetTaprootAddress(
		addresses[0].ClientPubkey, addresses[0].ServerPubkey,
		int64(addresses[0].Expiry),
	)
	require.NoError(t, err)
	require.Equal(
		t, expectedAddr.String(), resp.UsedDeposits[0].StaticAddress,
	)
}

// TestGetStaticAddressSummaryTotalsDeposits verifies visible deposits are
// included in static address summary totals.
func TestGetStaticAddressSummaryTotalsDeposits(t *testing.T) {
	t.Parallel()

	unconfirmed := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{4},
			Index: 4,
		},
		Value:              btcutil.Amount(2_000),
		ConfirmationHeight: 0,
	}
	unconfirmed.SetState(deposit.Deposited)

	confirmed := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{5},
			Index: 5,
		},
		Value:              btcutil.Amount(3_000),
		ConfirmationHeight: 123,
	}
	confirmed.SetState(deposit.Deposited)

	addrMgr, _ := newTestStaticAddressContext(t, 10)
	server := &swapClientServer{
		depositManager: newTestDepositManager(
			unconfirmed, confirmed,
		),
		staticAddressManager: addrMgr,
	}

	resp, err := server.GetStaticAddressSummary(
		context.Background(), &looprpc.StaticAddressSummaryRequest{},
	)
	require.NoError(t, err)
	require.EqualValues(t, 2, resp.TotalNumDeposits)
	require.EqualValues(t, 2_000, resp.ValueUnconfirmedSatoshis)
	require.EqualValues(t, 3_000, resp.ValueDepositedSatoshis)
}

// TestGetStaticAddressSummaryNoAddress verifies a missing static address root
// is exposed as a durable gRPC status instead of an application error encoded
// in an Unknown status.
func TestGetStaticAddressSummaryNoAddress(t *testing.T) {
	t.Parallel()

	addrMgr, err := address.NewManager(&address.ManagerConfig{
		Store: &mockAddressStore{},
	}, 1)
	require.NoError(t, err)

	server := &swapClientServer{
		depositManager:       newTestDepositManager(),
		staticAddressManager: addrMgr,
	}

	_, err = server.GetStaticAddressSummary(
		context.Background(), &looprpc.StaticAddressSummaryRequest{},
	)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Equal(
		t, address.ErrNoStaticAddress.Error(),
		status.Convert(err).Message(),
	)
}

// TestGetLoopInQuoteRejectsUnavailableSelectedDeposit verifies manual quote
// requests fail for selected deposits that are no longer available.
func TestGetLoopInQuoteRejectsUnavailableSelectedDeposit(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	locked := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{6},
			Index: 6,
		},
		Value: btcutil.Amount(5_000),
	}
	locked.SetState(deposit.LoopingIn)

	addrMgr, lnd := newTestStaticAddressContext(t, 10)
	addresses, err := addrMgr.GetAllAddresses(t.Context())
	require.NoError(t, err)
	require.Len(t, addresses, 1)
	locked.AddressParams = addresses[0]

	server := &swapClientServer{
		depositManager: &listUnspentDepositManager{
			byOutpoint: map[string]*deposit.Deposit{
				locked.OutPoint.String(): locked,
			},
		},
		staticAddressManager: addrMgr,
		lnd:                  &lnd.LndServices,
	}

	_, err = server.GetLoopInQuote(context.Background(), &looprpc.QuoteRequest{
		DepositOutpoints: []string{locked.OutPoint.String()},
	})
	require.ErrorContains(t, err, "is not currently available")
	require.ErrorContains(t, err, locked.OutPoint.String())
}

// TestGetLoopInQuoteRejectsExpiringSelectedDeposit verifies manual quote
// requests fail before server quote retrieval when a selected deposit no longer
// has enough timeout runway for a static-address loop-in HTLC.
func TestGetLoopInQuoteRejectsExpiringSelectedDeposit(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	expiring := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{7},
			Index: 7,
		},
		Value:              btcutil.Amount(5_000),
		ConfirmationHeight: 500,
	}
	expiring.SetState(deposit.Deposited)

	addrMgr, lnd := newTestStaticAddressContext(t, 10)
	addresses, err := addrMgr.GetAllAddresses(t.Context())
	require.NoError(t, err)
	require.Len(t, addresses, 1)
	expiring.AddressParams = addresses[0]
	server := &swapClientServer{
		depositManager: &listUnspentDepositManager{
			byOutpoint: map[string]*deposit.Deposit{
				expiring.OutPoint.String(): expiring,
			},
		},
		staticAddressManager: addrMgr,
		lnd:                  &lnd.LndServices,
	}

	_, err = server.GetLoopInQuote(t.Context(), &looprpc.QuoteRequest{
		DepositOutpoints: []string{expiring.OutPoint.String()},
	})
	require.ErrorContains(t, err, "expires before htlc")
}

// TestGetLoopInQuoteAllowsFreshSelectedDeposit verifies the static address
// expiry and current height are passed to manual quote validation in the
// correct order.
func TestGetLoopInQuoteAllowsFreshSelectedDeposit(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	const (
		confirmationHeight = 500
		staticAddrExpiry   = 2_000
	)

	fresh := &deposit.Deposit{
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash{8},
			Index: 8,
		},
		Value:              btcutil.Amount(5_000),
		ConfirmationHeight: confirmationHeight,
	}
	fresh.SetState(deposit.Deposited)

	quoter := &staticAddrTestLoopInQuoter{}
	addrMgr, lnd := newTestStaticAddressContext(t, staticAddrExpiry)
	depMgr := &listUnspentDepositManager{byOutpoint: map[string]*deposit.Deposit{
		fresh.OutPoint.String(): fresh,
	}}
	addresses, err := addrMgr.GetAllAddresses(t.Context())
	require.NoError(t, err)
	require.Len(t, addresses, 1)
	fresh.AddressParams = addresses[0]
	server := &swapClientServer{
		depositManager:       depMgr,
		staticAddressManager: addrMgr,
		loopInQuoter:         quoter,
		lnd:                  &lnd.LndServices,
	}

	response, err := server.GetLoopInQuote(t.Context(), &looprpc.QuoteRequest{
		DepositOutpoints: []string{fresh.OutPoint.String()},
	})
	require.NoError(t, err)
	require.NotNil(t, response)
	require.NotNil(t, quoter.request)
	require.Equal(t, fresh.Value, quoter.request.Amount)
	require.EqualValues(t, 1, quoter.request.NumDeposits)
	require.Equal(t, 1, depMgr.activeLookupCalls)
	require.Zero(t, depMgr.recordLookupCalls)
	require.Zero(t, depMgr.visibleLookupCalls)

	// Both explicit and automatic selection can spend the exact amount.
	for _, auto := range []bool{false, true} {
		req := &looprpc.QuoteRequest{
			Amt:                int64(fresh.Value),
			AutoSelectDeposits: auto,
			Fast:               true,
		}
		if !auto {
			req.DepositOutpoints = []string{fresh.OutPoint.String()}
		}
		quoter.request = nil
		_, err := server.GetLoopInQuote(t.Context(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Equal(t, "--fast requires a change output",
			status.Convert(err).Message(),
		)
		require.Nil(t, quoter.request)

		req.Amt -= 1_000
		_, err = server.GetLoopInQuote(t.Context(), req)
		require.NoError(t, err)
		require.True(t, quoter.request.Fast)
	}

	// A rejected selection names the deposit that is not available. A
	// duplicate selection only fails as a whole.
	unknown := wire.OutPoint{Hash: chainhash.Hash{99}}.String()
	duplicate := []string{fresh.OutPoint.String(), fresh.OutPoint.String()}
	for _, invalid := range []struct {
		outpoints []string
		err       string
	}{
		{outpoints: duplicate, err: "outpoints must be unique"},
		{outpoints: []string{unknown}, err: "deposit " + unknown},
		{outpoints: []string{"invalid"}, err: "deposit invalid"},
	} {
		quoter.request = nil
		_, err := server.GetLoopInQuote(t.Context(), &looprpc.QuoteRequest{
			DepositOutpoints: invalid.outpoints,
		})
		require.ErrorContains(t, err, invalid.err)
		require.Nil(t, quoter.request)
	}
}
