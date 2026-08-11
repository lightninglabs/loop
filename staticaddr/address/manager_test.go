package address

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

var (
	defaultServerPubkeyBytes, _ = hex.DecodeString("021c97a90a411ff2b10dc2a8e32de2f29d2fa49d41bfbb52bd416e460db0747d0d")

	defaultServerPubkey, _ = btcec.ParsePubKey(defaultServerPubkeyBytes)

	defaultExpiry = uint32(100)
)

// mockStaticAddressClient supplies configured responses for address RPCs.
type mockStaticAddressClient struct {
	mock.Mock
}

// blockingImportWallet pauses or fails wallet imports to exercise issuance
// concurrency and recovery without replacing other wallet operations.
type blockingImportWallet struct {
	lndclient.WalletKitClient

	started chan struct{}
	release chan struct{}
	result  error
}

// listAddressesClient records wallet enumeration calls and returns a fixed
// snapshot of imported addresses.
type listAddressesClient struct {
	walletrpc.WalletKitClient

	response *walletrpc.ListAddressesResponse
	err      error
	calls    int
}

// ListAddresses returns the configured snapshot and counts each wallet read.
func (c *listAddressesClient) ListAddresses(_ context.Context,
	_ *walletrpc.ListAddressesRequest, _ ...grpc.CallOption) (
	*walletrpc.ListAddressesResponse, error) {

	c.calls++
	return c.response, c.err
}

// addressListWallet counts imports while exposing a fixed wallet address list.
type addressListWallet struct {
	lndclient.WalletKitClient

	rawClient *listAddressesClient
	imports   int
}

// RawClientWithMacAuth exposes the mock wallet enumeration client.
func (w *addressListWallet) RawClientWithMacAuth(ctx context.Context) (
	context.Context, time.Duration, walletrpc.WalletKitClient) {

	return ctx, time.Second, w.rawClient
}

// ImportTaprootScript records a successful wallet import.
func (w *addressListWallet) ImportTaprootScript(_ context.Context,
	_ *waddrmgr.Tapscript) (btcaddr.Address, error) {

	w.imports++
	return nil, nil
}

// addressListStore supplies persisted addresses for startup reconciliation.
type addressListStore struct {
	Store

	addresses    []*AddressParameters
	pages        int
	failAfter    int32
	err          error
	htlcIndex    uint32
	hasHtlcIndex bool
	htlcErr      error
}

// ListStaticAddresses returns a bounded page from the test's sorted records.
func (s *addressListStore) ListStaticAddresses(_ context.Context,
	afterID, limit int32) ([]*AddressParameters, error) {

	s.pages++
	if s.failAfter > 0 && afterID >= s.failAfter {
		return nil, s.err
	}
	var page []*AddressParameters
	for _, p := range s.addresses {
		if p.ID > afterID {
			page = append(page, p)
			if len(page) == int(limit) {
				break
			}
		}
	}
	return page, nil
}

// GetAllStaticAddresses returns the configured persisted address records.
func (s *addressListStore) GetAllStaticAddresses(context.Context) (
	[]*AddressParameters, error) {

	return s.addresses, nil
}

// GetMaxStaticAddressHtlcKeyIndex returns the configured static loop-in HTLC
// key index.
func (s *addressListStore) GetMaxStaticAddressHtlcKeyIndex(context.Context,
	keychain.KeyFamily) (uint32, bool, error) {

	return s.htlcIndex, s.hasHtlcIndex, s.htlcErr
}

// ImportTaprootScript signals entry, waits for release or cancellation, and
// returns the configured import result.
func (w *blockingImportWallet) ImportTaprootScript(ctx context.Context,
	_ *waddrmgr.Tapscript) (btcaddr.Address, error) {

	if w.started != nil {
		close(w.started)
	}
	if w.release != nil {
		select {
		case <-w.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	return nil, w.result
}

// ServerStaticAddressLoopIn returns the configured loop-in response.
func (m *mockStaticAddressClient) ServerStaticAddressLoopIn(ctx context.Context,
	in *swapserverrpc.ServerStaticAddressLoopInRequest,
	opts ...grpc.CallOption) (
	*swapserverrpc.ServerStaticAddressLoopInResponse, error) {

	args := m.Called(ctx, in, opts)

	return args.Get(0).(*swapserverrpc.ServerStaticAddressLoopInResponse),
		args.Error(1)
}

// PushStaticAddressSweeplessSigs returns the configured signing response.
func (m *mockStaticAddressClient) PushStaticAddressSweeplessSigs(ctx context.Context,
	in *swapserverrpc.PushStaticAddressSweeplessSigsRequest,
	opts ...grpc.CallOption) (
	*swapserverrpc.PushStaticAddressSweeplessSigsResponse, error) {

	args := m.Called(ctx, in, opts)

	return args.Get(0).(*swapserverrpc.PushStaticAddressSweeplessSigsResponse),
		args.Error(1)
}

func (m *mockStaticAddressClient) PushStaticAddressHtlcSigs(ctx context.Context,
	in *swapserverrpc.PushStaticAddressHtlcSigsRequest,
	opts ...grpc.CallOption) (
	*swapserverrpc.PushStaticAddressHtlcSigsResponse, error) {

	args := m.Called(ctx, in, opts)

	return args.Get(0).(*swapserverrpc.PushStaticAddressHtlcSigsResponse),
		args.Error(1)
}

// ServerWithdrawDeposits implements the deprecated RPC required by the
// generated client interface. Production code uses ServerPsbtWithdrawDeposits.
//
//nolint:staticcheck
func (m *mockStaticAddressClient) ServerWithdrawDeposits(ctx context.Context,
	in *swapserverrpc.ServerWithdrawRequest,
	opts ...grpc.CallOption) (*swapserverrpc.ServerWithdrawResponse,
	error) {

	args := m.Called(ctx, in, opts)

	return args.Get(0).(*swapserverrpc.ServerWithdrawResponse),
		args.Error(1)
}

// ServerPsbtWithdrawDeposits returns the configured PSBT withdrawal response.
func (m *mockStaticAddressClient) ServerPsbtWithdrawDeposits(ctx context.Context,
	in *swapserverrpc.ServerPsbtWithdrawRequest,
	opts ...grpc.CallOption) (*swapserverrpc.ServerPsbtWithdrawResponse,
	error) {

	args := m.Called(ctx, in, opts)

	return args.Get(0).(*swapserverrpc.ServerPsbtWithdrawResponse),
		args.Error(1)
}

// ServerNewAddress returns the configured root-address response, including nil
// responses used to exercise validation.
func (m *mockStaticAddressClient) ServerNewAddress(ctx context.Context,
	in *swapserverrpc.ServerNewAddressRequest, opts ...grpc.CallOption) (
	*swapserverrpc.ServerNewAddressResponse, error) {

	args := m.Called(ctx, in, opts)

	resp, _ := args.Get(0).(*swapserverrpc.ServerNewAddressResponse)

	return resp, args.Error(1)
}

// TestManager tests the static address manager generates the correct static
// taproot address from the given test parameters.
func TestManager(t *testing.T) {
	ctxb := t.Context()

	testContext := NewAddressManagerTestContext(t)

	// Start the manager.
	initChan := make(chan struct{})
	go func() {
		err := testContext.manager.Run(ctxb, initChan)
		require.ErrorIs(t, err, context.Canceled)
	}()

	<-initChan

	// Create the expected static address.
	expectedAddress, err := GenerateExpectedTaprootAddress(testContext)
	require.NoError(t, err)

	// Create a new static address.
	taprootAddress, expiry, err := testContext.manager.NewAddress(ctxb, "")
	require.NoError(t, err)

	// The addresses have to match.
	require.Equal(t, expectedAddress.String(), taprootAddress.String())

	// The expiry has to match.
	require.EqualValues(t, defaultExpiry, expiry)

	storedParams, err := testContext.manager.GetStaticAddressParameters(ctxb)
	require.NoError(t, err)
	require.EqualValues(
		t, swap.StaticSingleAddressKeyFamily, storedParams.KeyLocator.Family,
	)

	addresses, err := testContext.manager.GetAllAddresses(ctxb)
	require.NoError(t, err)
	require.Len(t, addresses, 2)
	require.EqualValues(
		t, swap.StaticMultiAddressKeyFamily,
		addresses[1].KeyLocator.Family,
	)
}

// TestAddressIssuanceDoesNotBlockAddressReads verifies that a slow wallet import
// does not prevent lookups of an already active address.
func TestAddressIssuanceDoesNotBlockAddressReads(t *testing.T) {
	testContext := NewAddressManagerTestContext(t)
	root, err := testContext.manager.EnsureStaticAddressRoot(t.Context())
	require.NoError(t, err)

	// Stall issuance inside the wallet RPC, after the root is active.
	started := make(chan struct{})
	release := make(chan struct{})
	testContext.manager.cfg.WalletKit = &blockingImportWallet{
		WalletKitClient: testContext.mockLnd.WalletKit,
		started:         started,
		release:         release,
	}

	issuanceDone := make(chan error, 1)
	go func() {
		_, err := testContext.manager.NewReceiveAddress(t.Context(), "")
		issuanceDone <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("address import did not start")
	}

	// A lookup must finish while the new address import is still blocked.
	lookupDone := make(chan *AddressParameters, 1)
	go func() {
		lookupDone <- testContext.manager.GetParameters(root.PkScript)
	}()

	select {
	case params := <-lookupDone:
		require.Same(t, root, params)
	case <-time.After(time.Second):
		t.Fatal("address lookup blocked on address issuance")
	}

	close(release)
	require.NoError(t, <-issuanceDone)
}

// TestRootImportFailureRetainsDerivedKey verifies that retrying a failed root
// import reuses the persisted key and does not request another server address.
func TestRootImportFailureRetainsDerivedKey(t *testing.T) {
	testContext := NewAddressManagerTestContext(t)
	importErr := errors.New("wallet import failed")
	originalWallet := testContext.manager.cfg.WalletKit
	testContext.manager.cfg.WalletKit = &blockingImportWallet{
		WalletKitClient: originalWallet,
		result:          importErr,
	}

	_, err := testContext.manager.EnsureStaticAddressRoot(t.Context())
	require.ErrorIs(t, err, importErr)

	// Persistence must survive the import failure so a retry keeps the key
	// that was already registered with the server.
	addresses, err := testContext.manager.GetAllAddresses(t.Context())
	require.NoError(t, err)
	require.Len(t, addresses, 1)
	persisted := addresses[0]
	require.EqualValues(
		t, swap.StaticSingleAddressKeyFamily, persisted.KeyLocator.Family,
	)

	// A failed import must not populate the active root cache. Retrying
	// while the wallet is still unavailable must fail again.
	_, err = testContext.manager.EnsureStaticAddressRoot(t.Context())
	require.ErrorIs(t, err, importErr)

	// Restore the wallet and repair the import using the persisted root.
	testContext.manager.cfg.WalletKit = originalWallet
	root, err := testContext.manager.EnsureStaticAddressRoot(t.Context())
	require.NoError(t, err)
	require.Equal(t, persisted.KeyLocator, root.KeyLocator)
	require.True(t, persisted.ClientPubkey.IsEqual(root.ClientPubkey))
	testContext.mockStaticAddressClient.AssertNumberOfCalls(
		t, "ServerNewAddress", 1,
	)
}

// TestLoadActiveAddressesUsesSingleWalletRead verifies that startup reconciles
// already watched addresses with one wallet read and no duplicate imports.
func TestLoadActiveAddressesUsesSingleWalletRead(t *testing.T) {
	const addressCount = 1000

	// Match every stored script with an existing imported wallet address.
	params := make([]*AddressParameters, 0, addressCount)
	properties := make([]*walletrpc.AddressProperty, 0, addressCount)
	for i := range addressCount {
		keyBytes := make([]byte, btcec.PrivKeyBytesLen)
		binary.BigEndian.PutUint32(
			keyBytes[btcec.PrivKeyBytesLen-4:], uint32(i+1),
		)
		_, pubKey := btcec.PrivKeyFromBytes(keyBytes)
		addr, err := btcaddr.NewAddressTaproot(
			schnorr.SerializePubKey(pubKey),
			&chaincfg.RegressionNetParams,
		)
		require.NoError(t, err)

		pkScript, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)

		params = append(params, &AddressParameters{ID: int32(i + 1), PkScript: pkScript})
		properties = append(properties, &walletrpc.AddressProperty{
			Address: addr.EncodeAddress(),
		})
	}

	rawClient := &listAddressesClient{
		response: &walletrpc.ListAddressesResponse{
			AccountWithAddresses: []*walletrpc.AccountWithAddresses{{
				Name:      waddrmgr.ImportedAddrAccountName,
				Addresses: properties,
			}},
		},
	}
	wallet := &addressListWallet{rawClient: rawClient}
	manager, err := NewManager(&ManagerConfig{
		Store:       &addressListStore{addresses: params},
		WalletKit:   wallet,
		ChainParams: &chaincfg.RegressionNetParams,
	}, 1)
	require.NoError(t, err)

	require.NoError(t, manager.loadActiveAddresses(t.Context()))
	require.Equal(t, 1, rawClient.calls)
	require.Zero(t, wallet.imports)
	require.Len(t, manager.activeStaticAddresses, addressCount)
	store := manager.cfg.Store.(*addressListStore)
	require.Equal(t, 4, store.pages)
	previousRoot := manager.rootAddress
	previousAddress := manager.GetParameters(params[0].PkScript)
	store.failAfter = addressPageSize
	store.err = errors.New("page read failed")
	require.ErrorIs(t, manager.loadActiveAddresses(t.Context()), store.err)
	require.Same(t, previousRoot, manager.rootAddress)
	require.Same(t, previousAddress, manager.GetParameters(params[0].PkScript))
	require.Len(t, manager.activeStaticAddresses, addressCount)
	store.failAfter = 0
	require.NoError(t, manager.loadActiveAddresses(t.Context()))
	require.Len(t, manager.activeStaticAddresses, addressCount)
}

// BenchmarkLoadActiveAddresses measures rebuilding the active index for
// different numbers of addresses already watched by the wallet.
func BenchmarkLoadActiveAddresses(b *testing.B) {
	for _, addressCount := range []int{0, 100, 1000} {
		b.Run(fmt.Sprintf("addresses_%d", addressCount), func(b *testing.B) {
			params := make([]*AddressParameters, 0, addressCount)
			properties := make(
				[]*walletrpc.AddressProperty, 0, addressCount,
			)
			for i := range addressCount {
				keyBytes := make([]byte, btcec.PrivKeyBytesLen)
				binary.BigEndian.PutUint32(
					keyBytes[btcec.PrivKeyBytesLen-4:], uint32(i+1),
				)
				_, pubKey := btcec.PrivKeyFromBytes(keyBytes)
				addr, err := btcaddr.NewAddressTaproot(
					schnorr.SerializePubKey(pubKey),
					&chaincfg.RegressionNetParams,
				)
				require.NoError(b, err)

				pkScript, err := txscript.PayToAddrScript(addr)
				require.NoError(b, err)
				params = append(
					params, &AddressParameters{ID: int32(i + 1), PkScript: pkScript},
				)
				properties = append(
					properties, &walletrpc.AddressProperty{
						Address: addr.EncodeAddress(),
					},
				)
			}

			rawClient := &listAddressesClient{
				response: &walletrpc.ListAddressesResponse{
					AccountWithAddresses: []*walletrpc.AccountWithAddresses{{
						Name:      waddrmgr.ImportedAddrAccountName,
						Addresses: properties,
					}},
				},
			}
			wallet := &addressListWallet{rawClient: rawClient}
			manager, err := NewManager(&ManagerConfig{
				Store: &addressListStore{
					addresses: params,
				},
				WalletKit:   wallet,
				ChainParams: &chaincfg.RegressionNetParams,
			}, 1)
			require.NoError(b, err)

			// Exclude fixture construction from the reconciliation measurement.
			for b.Loop() {
				if err := manager.loadActiveAddresses(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
			require.Zero(b, wallet.imports)
		})
	}
}

// TestLoadActiveAddressesImportsOnlyMissing verifies that startup restores a
// missing wallet watch before activating the persisted address.
func TestLoadActiveAddressesImportsOnlyMissing(t *testing.T) {
	_, clientPubKey := test.CreateKey(5000)
	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, int64(defaultExpiry), clientPubKey,
		defaultServerPubkey,
	)
	require.NoError(t, err)
	pkScript, err := staticAddress.StaticAddressScript()
	require.NoError(t, err)

	// The address is persisted, but the wallet has no watch for it yet.
	rawClient := &listAddressesClient{
		response: &walletrpc.ListAddressesResponse{},
	}
	wallet := &addressListWallet{rawClient: rawClient}
	params := &AddressParameters{
		ID:           1,
		ClientPubkey: clientPubKey,
		ServerPubkey: defaultServerPubkey,
		PkScript:     pkScript,
		Expiry:       defaultExpiry,
	}
	manager, err := NewManager(&ManagerConfig{
		Store: &addressListStore{
			addresses: []*AddressParameters{params},
		},
		WalletKit:   wallet,
		ChainParams: &chaincfg.RegressionNetParams,
	}, 1)
	require.NoError(t, err)

	require.NoError(t, manager.loadActiveAddresses(t.Context()))
	require.Equal(t, 1, rawClient.calls)
	require.Equal(t, 1, wallet.imports)
	require.Same(t, params, manager.GetParameters(pkScript))
}

// TestMultiAddressRestartRecovery verifies that startup restores root, receive
// and change address ownership without adding duplicate wallet watches.
func TestMultiAddressRestartRecovery(t *testing.T) {
	testContext := NewAddressManagerTestContext(t)

	_, _, err := testContext.manager.NewAddress(t.Context(), "")
	require.NoError(t, err)
	changeParams, err := testContext.manager.NewChangeAddress(
		t.Context(), nil,
	)
	require.NoError(t, err)

	addresses, err := testContext.manager.GetAllAddresses(t.Context())
	require.NoError(t, err)
	require.Len(t, addresses, 3)
	require.EqualValues(
		t, swap.StaticSingleAddressKeyFamily,
		addresses[0].KeyLocator.Family,
	)
	require.EqualValues(
		t, swap.StaticMultiAddressKeyFamily,
		addresses[1].KeyLocator.Family,
	)
	require.EqualValues(
		t, swap.StaticAddressChangeKeyFamily,
		changeParams.KeyLocator.Family,
	)

	rpcCtx, _, rawWallet :=
		testContext.manager.cfg.WalletKit.RawClientWithMacAuth(t.Context())
	walletBeforeRestart, err := rawWallet.ListAddresses(
		rpcCtx, &walletrpc.ListAddressesRequest{
			AccountName: waddrmgr.ImportedAddrAccountName,
		},
	)
	require.NoError(t, err)
	require.Len(
		t, walletBeforeRestart.GetAccountWithAddresses()[0].GetAddresses(),
		3,
	)

	// Rebuild runtime state against the same database and wallet.
	restarted, err := NewManager(
		testContext.manager.cfg, testContext.manager.currentHeight.Load(),
	)
	require.NoError(t, err)
	require.NoError(t, restarted.loadActiveAddresses(t.Context()))

	walletAfterRestart, err := rawWallet.ListAddresses(
		rpcCtx, &walletrpc.ListAddressesRequest{
			AccountName: waddrmgr.ImportedAddrAccountName,
		},
	)
	require.NoError(t, err)
	require.Len(
		t, walletAfterRestart.GetAccountWithAddresses()[0].GetAddresses(),
		3,
	)

	recoveredRoot, err := restarted.EnsureStaticAddressRoot(t.Context())
	require.NoError(t, err)
	require.Equal(t, addresses[0].ID, recoveredRoot.ID)
	require.Equal(t, addresses[0].KeyLocator, recoveredRoot.KeyLocator)

	// Each script must recover its original database identity and key locator.
	for _, params := range addresses {
		recovered := restarted.GetParameters(params.PkScript)
		require.NotNil(t, recovered)
		require.Equal(t, params.ID, recovered.ID)
		require.Equal(t, params.KeyLocator, recovered.KeyLocator)
	}
}

// TestImportAddressTapscriptDuplicateMatching verifies that only a duplicate
// import naming the expected Taproot output key is treated as success.
func TestImportAddressTapscriptDuplicateMatching(t *testing.T) {
	t.Parallel()

	_, clientPubKey := test.CreateKey(20)
	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, int64(defaultExpiry), clientPubKey,
		defaultServerPubkey,
	)
	require.NoError(t, err)

	// Similar wallet errors and duplicates for another output key must still
	// propagate to the caller.
	duplicateErr := fmt.Sprintf(
		"rpc error: address for script hash/key %x already exists",
		schnorr.SerializePubKey(staticAddress.TaprootKey),
	)
	tests := []struct {
		name    string
		result  error
		wantErr bool
	}{
		{
			name:   "matching duplicate",
			result: errors.New(duplicateErr),
		},
		{
			name:    "unrelated already exists",
			result:  errors.New("wallet database already exists"),
			wantErr: true,
		},
		{
			name: "different output key",
			result: errors.New("address for script hash/key " +
				"000000000000000000000000000000000000000000000000" +
				"0000000000000000 already exists"),
			wantErr: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			manager := &Manager{cfg: &ManagerConfig{
				WalletKit: &blockingImportWallet{
					result: testCase.result,
				},
			}}
			err := manager.importAddressTapscript(
				t.Context(), staticAddress,
			)
			if testCase.wantErr {
				require.ErrorIs(t, err, testCase.result)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestNewAddressValidatesServerResponse tests that the untrusted
// ServerNewAddress response is validated before the address script is created.
func TestNewAddressValidatesServerResponse(t *testing.T) {
	tests := []struct {
		name     string
		resp     *swapserverrpc.ServerNewAddressResponse
		expected string
	}{
		{
			name:     "nil response",
			expected: "missing server new address response",
		},
		{
			name:     "nil params",
			resp:     &swapserverrpc.ServerNewAddressResponse{},
			expected: "missing server address parameters",
		},
		{
			name: "missing server key",
			resp: &swapserverrpc.ServerNewAddressResponse{
				Params: &swapserverrpc.ServerAddressParameters{
					Expiry: defaultExpiry,
				},
			},
			expected: "missing server public key",
		},
		{
			name: "uncompressed server key",
			resp: &swapserverrpc.ServerNewAddressResponse{
				Params: &swapserverrpc.ServerAddressParameters{
					ServerKey: []byte{0x04},
					Expiry:    defaultExpiry,
				},
			},
			expected: "server public key is not a compressed",
		},
		{
			name:     "zero expiry",
			resp:     newServerNewAddressResponse(0),
			expected: "static address CSV expiry must be non-zero",
		},
		{
			name: "seconds flag",
			resp: newServerNewAddressResponse(
				wire.SequenceLockTimeIsSeconds | 1,
			),
			expected: "static address expiry does not fit into CSV",
		},
		{
			name: "disabled flag",
			resp: newServerNewAddressResponse(
				wire.SequenceLockTimeDisabled | 1,
			),
			expected: "static address expiry does not fit into CSV",
		},
		{
			name: "reserved flag",
			resp: newServerNewAddressResponse(
				wire.SequenceLockTimeMask + 1,
			),
			expected: "static address expiry does not fit into CSV",
		},
		{
			name: "too large",
			resp: newServerNewAddressResponse(
				maxStaticAddressCSVExpiry + 1,
			),
			expected: "exceeds maximum",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testContext := NewAddressManagerTestContextWithResponse(
				t, test.resp,
			)

			_, _, err := testContext.manager.NewAddress(t.Context(), "")
			require.ErrorContains(t, err, test.expected)
		})
	}
}

// TestNewAddressAcceptsMaxCSVExpiry tests the upper valid CSV boundary.
func TestNewAddressAcceptsMaxCSVExpiry(t *testing.T) {
	testContext := NewAddressManagerTestContextWithResponse(
		t, newServerNewAddressResponse(maxStaticAddressCSVExpiry),
	)

	_, expiry, err := testContext.manager.NewAddress(t.Context(), "")
	require.NoError(t, err)
	require.EqualValues(t, maxStaticAddressCSVExpiry, expiry)
}

// GenerateExpectedTaprootAddress generates the expected taproot address that
// the predefined parameters are supposed to generate.
func GenerateExpectedTaprootAddress(t *ManagerTestContext) (
	*btcaddr.AddressTaproot, error) {

	keyIndex := int32(1)
	_, pubKey := test.CreateKey(keyIndex)

	keyDescriptor := &keychain.KeyDescriptor{
		KeyLocator: keychain.KeyLocator{
			Family: keychain.KeyFamily(swap.StaticMultiAddressKeyFamily),
			Index:  uint32(keyIndex),
		},
		PubKey: pubKey,
	}

	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, int64(defaultExpiry),
		keyDescriptor.PubKey, defaultServerPubkey,
	)
	if err != nil {
		return nil, err
	}

	return btcaddr.NewAddressTaproot(
		schnorr.SerializePubKey(staticAddress.TaprootKey),
		t.manager.cfg.ChainParams,
	)
}

// ManagerTestContext is a helper struct that contains all the necessary
// components to test the static address manager.
type ManagerTestContext struct {
	manager                 *Manager
	context                 test.Context
	mockLnd                 *test.LndMockServices
	mockStaticAddressClient *mockStaticAddressClient
}

// NewAddressManagerTestContext creates a new test context for the static
// address manager.
func NewAddressManagerTestContext(t *testing.T) *ManagerTestContext {
	return NewAddressManagerTestContextWithResponse(
		t, newServerNewAddressResponse(defaultExpiry),
	)
}

// NewAddressManagerTestContextWithResponse creates a new test context with a
// custom ServerNewAddress response.
func NewAddressManagerTestContextWithResponse(t *testing.T,
	resp *swapserverrpc.ServerNewAddressResponse) *ManagerTestContext {

	ctxb, cancel := context.WithCancel(context.Background())
	defer cancel()

	mockLnd := test.NewMockLnd()
	lndContext := test.NewContext(t, mockLnd)

	dbFixture := loopdb.NewTestDB(t)

	store := NewSqlStore(dbFixture.BaseDB)

	mockStaticAddressClient := new(mockStaticAddressClient)

	mockStaticAddressClient.On(
		"ServerNewAddress", mock.Anything, mock.Anything, mock.Anything,
	).Return(resp, nil)

	cfg := &ManagerConfig{
		Store:         store,
		WalletKit:     mockLnd.WalletKit,
		ChainParams:   mockLnd.ChainParams,
		AddressClient: mockStaticAddressClient,
		ChainNotifier: mockLnd.ChainNotifier,
		FetchL402:     func(context.Context) error { return nil },
	}

	getInfo, err := mockLnd.Client.GetInfo(ctxb)
	require.NoError(t, err)

	manager, err := NewManager(cfg, int32(getInfo.BlockHeight))
	require.NoError(t, err)

	return &ManagerTestContext{
		manager:                 manager,
		context:                 lndContext,
		mockLnd:                 mockLnd,
		mockStaticAddressClient: mockStaticAddressClient,
	}
}

// newServerNewAddressResponse returns a valid server response with the given
// CSV expiry.
func newServerNewAddressResponse(expiry uint32) *swapserverrpc.ServerNewAddressResponse {
	return &swapserverrpc.ServerNewAddressResponse{
		Params: &swapserverrpc.ServerAddressParameters{
			ServerKey: defaultServerPubkeyBytes,
			Expiry:    expiry,
		},
	}
}
