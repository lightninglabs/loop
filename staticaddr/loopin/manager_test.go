package loopin

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/labels"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/swap"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// TestManagerRunRejectsRequestsAfterShutdown verifies that requests fail when
// the manager exits even if the request's context is still active.
func TestManagerRunRejectsRequestsAfterShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mgr, err := NewManager(&Config{
		ChainNotifier:       &silentBlockChainNotifier{},
		DepositManager:      &mockDepositManager{},
		NotificationManager: &mockNotificationManager{},
		Store:               &mockStore{},
	}, 1)
	require.NoError(t, err)

	initChan := make(chan struct{})
	runErr := make(chan error, 1)
	go func() {
		runErr <- mgr.Run(ctx, initChan)
	}()
	receiveOrFail(t, initChan)

	cancel()
	require.ErrorIs(t, receiveOrFail(t, runErr), context.Canceled)

	// Keep the request context independent from the manager's cancellation.
	// The timeout bounds the test if shutdown fails to unblock the request.
	requestCtx, cancelRequest := context.WithTimeout(
		t.Context(), time.Second,
	)
	defer cancelRequest()

	_, err = mgr.DeliverLoopInRequest(
		requestCtx, &loop.StaticAddressLoopInRequest{},
	)
	require.ErrorContains(t, err, "loop-in manager has been canceled")
	require.NoError(t, requestCtx.Err())
}

// TestManagerRunHandlesSweepRequestsConcurrently verifies that a blocked
// sweep request doesn't prevent other requests from being handled and that a
// request error doesn't stop notification intake.
func TestManagerRunHandlesSweepRequestsConcurrently(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	requests := make(
		chan *swapserverrpc.ServerStaticLoopInSweepNotification, 3,
	)
	requestStarted := make(chan byte, 3)
	firstRequestRelease := make(chan struct{})
	requestErr := errors.New("request failed")

	store := &sweepRequestStore{
		mockStore: &mockStore{},
		getLoopInByHash: func(ctx context.Context,
			swapHash lntypes.Hash) (*StaticAddressLoopIn, error) {

			requestStarted <- swapHash[0]
			if swapHash[0] == 1 {
				// Hold the first handler open while later requests
				// enter the store lookup.
				select {
				case <-firstRequestRelease:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			return nil, requestErr
		},
	}

	mgr, err := NewManager(&Config{
		ChainNotifier:  &silentBlockChainNotifier{},
		DepositManager: &mockDepositManager{},
		NotificationManager: &sweepRequestNotificationManager{
			requests: requests,
		},
		Store: store,
	}, 1)
	require.NoError(t, err)

	// Wait until Run has subscribed before publishing requests.
	initChan := make(chan struct{})
	runErr := make(chan error, 1)
	go func() {
		runErr <- mgr.Run(ctx, initChan)
	}()
	receiveOrFail(t, initChan)

	// Start and hold the first request in the store lookup.
	requests <- testSweepRequest(t, 1)
	require.Equal(t, byte(1), receiveOrFail(t, requestStarted))

	// The second request must enter while the first remains blocked.
	requests <- testSweepRequest(t, 2)
	require.Equal(t, byte(2), receiveOrFail(t, requestStarted))

	// A failed second request must not stop subsequent notification intake.
	requests <- testSweepRequest(t, 3)
	require.Equal(t, byte(3), receiveOrFail(t, requestStarted))

	// Release the blocked handler before stopping and draining the manager.
	close(firstRequestRelease)
	cancel()
	require.ErrorIs(t, receiveOrFail(t, runErr), context.Canceled)
}

// TestManagerRunWaitsForSweepRequestHandlers verifies that all active sweep
// request handlers are canceled and drained before the manager exits.
func TestManagerRunWaitsForSweepRequestHandlers(t *testing.T) {
	requests := make(
		chan *swapserverrpc.ServerStaticLoopInSweepNotification, 1,
	)
	handlerStarted := make(chan struct{})
	handlerCanceled := make(chan struct{})
	handlerRelease := make(chan struct{})

	store := &sweepRequestStore{
		mockStore: &mockStore{},
		getLoopInByHash: func(ctx context.Context,
			_ lntypes.Hash) (*StaticAddressLoopIn, error) {

			close(handlerStarted)
			<-ctx.Done()

			// Report cancellation before holding the handler open so
			// the test can distinguish cancellation from draining.
			close(handlerCanceled)
			<-handlerRelease

			return nil, ctx.Err()
		},
	}

	mgr, err := NewManager(&Config{
		ChainNotifier:  &silentBlockChainNotifier{},
		DepositManager: &mockDepositManager{},
		NotificationManager: &sweepRequestNotificationManager{
			requests: requests,
		},
		Store: store,
	}, 1)
	require.NoError(t, err)

	// Wait until Run has subscribed before publishing the request.
	initChan := make(chan struct{})
	runErr := make(chan error, 1)
	go func() {
		runErr <- mgr.Run(t.Context(), initChan)
	}()
	receiveOrFail(t, initChan)

	// Closing the subscription makes Run cancel the active handler.
	requests <- testSweepRequest(t, 1)
	receiveOrFail(t, handlerStarted)
	close(requests)
	receiveOrFail(t, handlerCanceled)

	// Run must wait until the canceled handler is allowed to return.
	require.Never(t, func() bool {
		select {
		case <-runErr:
			return true
		default:
			return false
		}
	}, 100*time.Millisecond, 10*time.Millisecond)

	// Releasing the handler lets Run finish its deferred drain.
	close(handlerRelease)
	require.ErrorContains(t, receiveOrFail(t, runErr), "ntfnChan closed")
}

// TestManagerRunBoundsSweepRequestConcurrency verifies that the worker pool
// applies backpressure instead of creating an unbounded goroutine per request.
func TestManagerRunBoundsSweepRequestConcurrency(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	requests := make(
		chan *swapserverrpc.ServerStaticLoopInSweepNotification, 3,
	)
	requestStarted := make(chan byte, 3)
	releaseRequest := make(chan struct{})

	store := &sweepRequestStore{
		mockStore: &mockStore{},
		getLoopInByHash: func(ctx context.Context,
			swapHash lntypes.Hash) (*StaticAddressLoopIn, error) {

			requestStarted <- swapHash[0]
			select {
			case <-releaseRequest:
				return nil, errors.New("released request")

			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	mgr, err := NewManager(&Config{
		ChainNotifier:  &silentBlockChainNotifier{},
		DepositManager: &mockDepositManager{},
		NotificationManager: &sweepRequestNotificationManager{
			requests: requests,
		},
		Store: store,
	}, 1)
	require.NoError(t, err)
	mgr.sweepRequestConcurrency = 2

	initChan := make(chan struct{})
	runErr := make(chan error, 1)
	go func() {
		runErr <- mgr.Run(ctx, initChan)
	}()
	receiveOrFail(t, initChan)

	// Fill both worker slots and leave a third request queued.
	requests <- testSweepRequest(t, 1)
	requests <- testSweepRequest(t, 2)
	requests <- testSweepRequest(t, 3)
	receiveOrFail(t, requestStarted)
	receiveOrFail(t, requestStarted)

	// The third store lookup cannot begin until one bounded worker exits.
	require.Never(t, func() bool {
		return len(requestStarted) != 0
	}, 100*time.Millisecond, 10*time.Millisecond)

	releaseRequest <- struct{}{}
	require.Equal(t, byte(3), receiveOrFail(t, requestStarted))

	cancel()
	require.ErrorIs(t, receiveOrFail(t, runErr), context.Canceled)
}

// TestHandleLoopInSweepReqReachesPushConcurrently verifies that two complete
// signing flows overlap at the final response RPC.
func TestHandleLoopInSweepReqReachesPushConcurrently(t *testing.T) {
	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	staticAddress, err := script.NewStaticAddress(
		input.MuSig2Version100RC2, 1_000, clientKey.PubKey(),
		serverKey.PubKey(),
	)
	require.NoError(t, err)
	depositPkScript, err := staticAddress.StaticAddressScript()
	require.NoError(t, err)
	addressParams := &script.Parameters{
		ClientPubkey: clientKey.PubKey(),
		ServerPubkey: serverKey.PubKey(),
		PkScript:     depositPkScript,
		Expiry:       1_000,
	}

	const confirmationHeight = 1
	currentDeposit := makeDeposit(1, 0, 10_000, confirmationHeight)
	currentDeposit.AddressParams = addressParams
	depositOutpoint := currentDeposit.OutPoint.String()
	swapHash := lntypes.Hash{1}
	loopIn := &StaticAddressLoopIn{
		SwapHash:         swapHash,
		DepositOutpoints: []string{depositOutpoint},
		Deposits:         []*deposit.Deposit{currentDeposit},
		SelectedAmount:   currentDeposit.Value,
	}
	loopIn.SetState(Succeeded)

	pushStarted := make(chan *swapserverrpc.PushStaticAddressSweeplessSigsRequest,
		2)
	releasePushes := make(chan struct{})
	mgr := &Manager{
		cfg: &Config{
			Server: &blockingSweepResponseServer{
				pushStarted: pushStarted,
				release:     releasePushes,
			},
			AddressManager: &mockAddressManager{
				params: addressParams,
			},
			DepositManager: &mockDepositManager{
				byOutpoint: map[string]*deposit.Deposit{
					depositOutpoint: currentDeposit,
				},
			},
			Signer: &sweepRequestSigner{},
			Store: &mockStore{
				loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
					swapHash: loopIn,
				},
				mapIDs: map[lntypes.Hash][]deposit.ID{
					swapHash: {currentDeposit.ID},
				},
			},
		},
	}

	firstReq := successfulSweepRequest(
		t, swapHash, currentDeposit, depositPkScript, 9_000,
	)
	secondReq := successfulSweepRequest(
		t, swapHash, currentDeposit, depositPkScript, 8_000,
	)

	handlerErr := make(chan error, 2)
	go func() {
		handlerErr <- mgr.handleLoopInSweepReq(t.Context(), firstReq)
	}()
	go func() {
		handlerErr <- mgr.handleLoopInSweepReq(t.Context(), secondReq)
	}()

	// Both responses must reach Push while neither RPC has returned. This
	// covers validation, sighash construction, MuSig2 signing and response
	// assembly rather than only the initial store lookup.
	firstPush := receiveOrFail(t, pushStarted)
	secondPush := receiveOrFail(t, pushStarted)
	require.NotEqual(t, firstPush.Txid, secondPush.Txid)
	require.Contains(t, firstPush.SigningInfo, depositOutpoint)
	require.Contains(t, secondPush.SigningInfo, depositOutpoint)

	close(releasePushes)
	require.NoError(t, receiveOrFail(t, handlerErr))
	require.NoError(t, receiveOrFail(t, handlerErr))
}

// TestValidateSweepPrevoutsRejectsMalformedMappings verifies malformed server
// prevout lists fail before btcd's sighash constructor can dereference them.
func TestValidateSweepPrevoutsRejectsMalformedMappings(t *testing.T) {
	firstOutpoint := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0}
	secondOutpoint := wire.OutPoint{Hash: chainhash.Hash{2}, Index: 1}
	validScript := []byte{0x51}

	testCases := []struct {
		name        string
		tx          *wire.MsgTx
		prevouts    []*swapserverrpc.PrevoutInfo
		expectedErr string
	}{
		{
			name: "exact mapping",
			tx: makeSweepTx(
				[]wire.OutPoint{firstOutpoint}, nil,
			),
			prevouts: []*swapserverrpc.PrevoutInfo{
				testPrevoutInfo(firstOutpoint, 1_000, validScript),
			},
		},
		{
			name: "missing transaction input",
			tx: makeSweepTx(
				[]wire.OutPoint{firstOutpoint}, nil,
			),
			prevouts: []*swapserverrpc.PrevoutInfo{
				testPrevoutInfo(secondOutpoint, 1_000, validScript),
			},
			expectedErr: "missing prevout",
		},
		{
			name: "duplicate prevout",
			tx: makeSweepTx(
				[]wire.OutPoint{firstOutpoint, secondOutpoint}, nil,
			),
			prevouts: []*swapserverrpc.PrevoutInfo{
				testPrevoutInfo(firstOutpoint, 1_000, validScript),
				testPrevoutInfo(firstOutpoint, 1_000, validScript),
			},
			expectedErr: "duplicate prevout",
		},
		{
			name: "nil prevout",
			tx: makeSweepTx(
				[]wire.OutPoint{firstOutpoint}, nil,
			),
			prevouts:    []*swapserverrpc.PrevoutInfo{nil},
			expectedErr: "prevout 0 is nil",
		},
		{
			name: "value overflow",
			tx: makeSweepTx(
				[]wire.OutPoint{firstOutpoint}, nil,
			),
			prevouts: []*swapserverrpc.PrevoutInfo{
				testPrevoutInfo(
					firstOutpoint, math.MaxInt64+1, validScript,
				),
			},
			expectedErr: "value overflows int64",
		},
		{
			name: "duplicate transaction input",
			tx: makeSweepTx(
				[]wire.OutPoint{firstOutpoint, firstOutpoint}, nil,
			),
			prevouts: []*swapserverrpc.PrevoutInfo{
				testPrevoutInfo(firstOutpoint, 1_000, validScript),
				testPrevoutInfo(secondOutpoint, 1_000, validScript),
			},
			expectedErr: "duplicate transaction input",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var err error
			var prevoutMap map[wire.OutPoint]*wire.TxOut

			// In particular, an exact-length but mismatched mapping must
			// return an error instead of reaching the prior nil dereference.
			require.NotPanics(t, func() {
				prevoutMap, err = validateSweepPrevouts(
					testCase.tx, testCase.prevouts,
				)
			})
			if testCase.expectedErr == "" {
				require.NoError(t, err)
				require.Len(t, prevoutMap, len(testCase.prevouts))

				return
			}

			require.ErrorContains(t, err, testCase.expectedErr)
		})
	}
}

// TestValidateSigningPrevoutsChecksLocalDeposit verifies that owned inputs use
// locally known values and scripts rather than trusting the server's prevouts.
func TestValidateSigningPrevoutsChecksLocalDeposit(t *testing.T) {
	currentDeposit := makeDeposit(1, 0, 10_000, 1)
	depositOutpoint := currentDeposit.OutPoint.String()
	depositScript := []byte{0x51, 0x20}
	currentDeposit.AddressParams = &script.Parameters{PkScript: depositScript}

	testCases := []struct {
		name        string
		nonces      map[string][]byte
		prevout     *wire.TxOut
		expectedErr string
	}{
		{
			name:   "local value and script",
			nonces: map[string][]byte{depositOutpoint: nil},
			prevout: &wire.TxOut{
				Value:    int64(currentDeposit.Value),
				PkScript: bytes.Clone(depositScript),
			},
		},
		{
			name:   "server value mismatch",
			nonces: map[string][]byte{depositOutpoint: nil},
			prevout: &wire.TxOut{
				Value:    int64(currentDeposit.Value) - 1,
				PkScript: bytes.Clone(depositScript),
			},
			expectedErr: "value mismatch",
		},
		{
			name:   "server script mismatch",
			nonces: map[string][]byte{depositOutpoint: nil},
			prevout: &wire.TxOut{
				Value:    int64(currentDeposit.Value),
				PkScript: []byte{0x52},
			},
			expectedErr: "script mismatch",
		},
		{
			name: "unknown signing deposit",
			nonces: map[string][]byte{
				wire.OutPoint{Hash: chainhash.Hash{2}}.String(): nil,
			},
			prevout: &wire.TxOut{
				Value:    int64(currentDeposit.Value),
				PkScript: bytes.Clone(depositScript),
			},
			expectedErr: "no local deposit",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			prevoutMap := map[wire.OutPoint]*wire.TxOut{
				currentDeposit.OutPoint: testCase.prevout,
			}

			// These comparisons are the final trusted-data boundary
			// before constructing the Taproot signature hash.
			err := validateSigningPrevouts(
				testCase.nonces, []*deposit.Deposit{currentDeposit},
				prevoutMap,
			)
			if testCase.expectedErr == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, testCase.expectedErr)
		})
	}
}

// TestValidateSigningPrevoutsUsesEachAddress verifies mixed-address inputs
// keep their own scripts at the signing boundary.
func TestValidateSigningPrevoutsUsesEachAddress(t *testing.T) {
	first := makeDeposit(1, 0, 10_000, 1)
	first.AddressParams = &script.Parameters{PkScript: []byte{0x51, 0x20, 1}}
	second := makeDeposit(2, 0, 20_000, 1)
	second.AddressParams = &script.Parameters{PkScript: []byte{0x51, 0x20, 2}}
	deposits := []*deposit.Deposit{first, second}
	nonces := map[string][]byte{
		first.OutPoint.String():  nil,
		second.OutPoint.String(): nil,
	}

	for _, testCase := range []struct {
		name         string
		secondScript []byte
		expectedErr  string
	}{
		{
			name:         "each deposit keeps its script",
			secondScript: second.AddressParams.PkScript,
		},
		{
			name:         "another owned address is rejected",
			secondScript: first.AddressParams.PkScript,
			expectedErr:  "script mismatch",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			prevouts := map[wire.OutPoint]*wire.TxOut{
				first.OutPoint: {
					Value:    int64(first.Value),
					PkScript: bytes.Clone(first.AddressParams.PkScript),
				},
				second.OutPoint: {
					Value:    int64(second.Value),
					PkScript: bytes.Clone(testCase.secondScript),
				},
			}

			err := validateSigningPrevouts(nonces, deposits, prevouts)
			if testCase.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, testCase.expectedErr)
			}
		})
	}
}

// testSweepRequest returns a parseable sweep request identified by id.
func testSweepRequest(t *testing.T,
	id byte) *swapserverrpc.ServerStaticLoopInSweepNotification {

	t.Helper()

	swapHash := lntypes.Hash{id}
	sweepTx := makeSweepTx(
		[]wire.OutPoint{{Hash: chainhash.Hash{id}}},
		[]*wire.TxOut{{Value: int64(id) + 1}},
	)
	sweepPacket, err := psbt.NewFromUnsignedTx(sweepTx)
	require.NoError(t, err)

	var psbtBuffer bytes.Buffer
	require.NoError(t, sweepPacket.Serialize(&psbtBuffer))

	return &swapserverrpc.ServerStaticLoopInSweepNotification{
		SwapHash:    swapHash[:],
		SweepTxPsbt: psbtBuffer.Bytes(),
	}
}

// receiveOrFail returns the next channel value or fails after one second.
func receiveOrFail[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case value := <-ch:
		return value

	case <-time.After(time.Second):
		var zero T
		t.Fatal("timed out waiting for test value")

		return zero
	}
}

// successfulSweepRequest creates a complete sweepless request for one deposit
// and varies the output value to produce distinct transaction IDs.
func successfulSweepRequest(t *testing.T, swapHash lntypes.Hash,
	currentDeposit *deposit.Deposit, depositPkScript []byte,
	outputValue int64) *swapserverrpc.ServerStaticLoopInSweepNotification {

	t.Helper()

	sweepTx := makeSweepTx(
		[]wire.OutPoint{currentDeposit.OutPoint},
		[]*wire.TxOut{{Value: outputValue, PkScript: []byte{0x51}}},
	)
	sweepPacket, err := psbt.NewFromUnsignedTx(sweepTx)
	require.NoError(t, err)

	var psbtBuffer bytes.Buffer
	require.NoError(t, sweepPacket.Serialize(&psbtBuffer))

	depositOutpoint := currentDeposit.OutPoint.String()

	return &swapserverrpc.ServerStaticLoopInSweepNotification{
		SwapHash:    swapHash[:],
		SweepTxPsbt: psbtBuffer.Bytes(),
		DepositToNonces: map[string][]byte{
			depositOutpoint: make([]byte, musig2.PubNonceSize),
		},
		PrevoutInfo: []*swapserverrpc.PrevoutInfo{
			testPrevoutInfo(
				currentDeposit.OutPoint, uint64(currentDeposit.Value),
				depositPkScript,
			),
		},
	}
}

// testPrevoutInfo returns protobuf prevout information for one transaction
// outpoint.
func testPrevoutInfo(outpoint wire.OutPoint, value uint64,
	pkScript []byte) *swapserverrpc.PrevoutInfo {

	return &swapserverrpc.PrevoutInfo{
		Value:       value,
		PkScript:    bytes.Clone(pkScript),
		TxidBytes:   outpoint.Hash[:],
		OutputIndex: outpoint.Index,
	}
}

// blockingSweepResponseServer records response RPCs and blocks them until the
// test releases all calls.
type blockingSweepResponseServer struct {
	// StaticAddressServerClient supplies methods unused by the test.
	swapserverrpc.StaticAddressServerClient

	// pushStarted receives each response that reaches the RPC boundary.
	pushStarted chan<- *swapserverrpc.PushStaticAddressSweeplessSigsRequest

	// release blocks response RPCs so their overlap can be observed.
	release <-chan struct{}
}

// PushStaticAddressSweeplessSigs records a response and waits for the test to
// release it.
func (s *blockingSweepResponseServer) PushStaticAddressSweeplessSigs(
	ctx context.Context,
	req *swapserverrpc.PushStaticAddressSweeplessSigsRequest,
	_ ...grpc.CallOption) (*swapserverrpc.PushStaticAddressSweeplessSigsResponse,
	error) {

	select {
	case s.pushStarted <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	select {
	case <-s.release:
		return &swapserverrpc.PushStaticAddressSweeplessSigsResponse{}, nil

	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// sweepRequestSigner supplies deterministic MuSig2 session data for complete
// sweep-request tests.
type sweepRequestSigner struct {
	// SignerClient supplies signer methods unused by the test.
	lndclient.SignerClient

	// nextSession gives concurrent signing flows distinct session IDs.
	nextSession atomic.Uint32
}

// MuSig2CreateSession returns a deterministic, size-correct session.
func (s *sweepRequestSigner) MuSig2CreateSession(context.Context,
	input.MuSig2Version, *keychain.KeyLocator, [][]byte,
	...lndclient.MuSig2SessionOpts) (*input.MuSig2SessionInfo, error) {

	sessionNumber := s.nextSession.Add(1)
	var sessionID [32]byte
	sessionID[0] = byte(sessionNumber)
	var publicNonce [musig2.PubNonceSize]byte
	publicNonce[0] = byte(sessionNumber)

	return &input.MuSig2SessionInfo{
		SessionID:   sessionID,
		PublicNonce: publicNonce,
	}, nil
}

// MuSig2RegisterNonces reports that the deterministic session has all nonces.
func (*sweepRequestSigner) MuSig2RegisterNonces(context.Context, [32]byte,
	[][musig2.PubNonceSize]byte) (bool, error) {

	return true, nil
}

// MuSig2Sign returns a deterministic size-correct partial signature.
func (*sweepRequestSigner) MuSig2Sign(context.Context, [32]byte, [32]byte,
	bool) ([]byte, error) {

	return make([]byte, 32), nil
}

// MuSig2Cleanup accepts cleanup of the deterministic session.
func (*sweepRequestSigner) MuSig2Cleanup(context.Context, [32]byte) error {
	return nil
}

// sweepRequestStore lets manager tests control loop-in lookups.
type sweepRequestStore struct {
	// mockStore supplies the remaining store methods.
	*mockStore

	// getLoopInByHash handles loop-in lookups for each test.
	getLoopInByHash func(context.Context, lntypes.Hash) (
		*StaticAddressLoopIn, error)
}

// GetLoopInByHash delegates the lookup to the test's configured function.
func (s *sweepRequestStore) GetLoopInByHash(ctx context.Context,
	swapHash lntypes.Hash) (*StaticAddressLoopIn, error) {

	return s.getLoopInByHash(ctx, swapHash)
}

// sweepRequestNotificationManager supplies sweep requests to manager tests.
type sweepRequestNotificationManager struct {
	// requests is the test-controlled sweep request stream.
	requests chan *swapserverrpc.ServerStaticLoopInSweepNotification
}

// SubscribeStaticLoopInSweepRequests returns the test sweep request stream.
func (m *sweepRequestNotificationManager) SubscribeStaticLoopInSweepRequests(
	context.Context,
) <-chan *swapserverrpc.ServerStaticLoopInSweepNotification {

	return m.requests
}

// SubscribeStaticLoopInRiskAccepted is unused by these manager tests.
func (*sweepRequestNotificationManager) SubscribeStaticLoopInRiskAccepted(
	context.Context, lntypes.Hash,
) <-chan *swapserverrpc.ServerStaticLoopInRiskAcceptedNotification {

	return nil
}

// SubscribeStaticLoopInRiskRejected is unused by these manager tests.
func (*sweepRequestNotificationManager) SubscribeStaticLoopInRiskRejected(
	context.Context, lntypes.Hash,
) <-chan *swapserverrpc.ServerStaticLoopInRiskRejectedNotification {

	return nil
}

type testCase struct {
	name        string
	deposits    []*deposit.Deposit
	targetValue btcutil.Amount
	csvExpiry   uint32
	blockHeight uint32
	expected    []*deposit.Deposit
	expectedErr string
}

// TestSelectDeposits tests the selectDeposits function, which selects
// deposits that can cover a target value while respecting the dust limit.
func TestSelectDeposits(t *testing.T) {
	d1, d2, d3, d4 := &deposit.Deposit{
		Value:              1_000_000,
		ConfirmationHeight: 5_000,
	}, &deposit.Deposit{
		Value:              2_000_000,
		ConfirmationHeight: 5_001,
	}, &deposit.Deposit{
		Value:              3_000_000,
		ConfirmationHeight: 5_002,
	}, &deposit.Deposit{
		Value:              3_000_000,
		ConfirmationHeight: 5_003,
	}
	d1.Hash = chainhash.Hash{1}
	d1.Index = 0
	d2.Hash = chainhash.Hash{2}
	d2.Index = 0
	d3.Hash = chainhash.Hash{3}
	d3.Index = 0
	d4.Hash = chainhash.Hash{4}
	d4.Index = 0

	testCases := []testCase{
		{
			name:        "single deposit exact target",
			deposits:    []*deposit.Deposit{d1},
			targetValue: 1_000_000,
			expected:    []*deposit.Deposit{d1},
			expectedErr: "",
		},
		{
			name:        "prefer larger deposit when both cover",
			deposits:    []*deposit.Deposit{d1, d2},
			targetValue: 1_000_000,
			expected:    []*deposit.Deposit{d2},
			expectedErr: "",
		},
		{
			name:        "prefer largest among three when one is enough",
			deposits:    []*deposit.Deposit{d1, d2, d3},
			targetValue: 1_000_000,
			expected:    []*deposit.Deposit{d3},
			expectedErr: "",
		},
		{
			name: "prefer confirmed deposit over larger unconfirmed one",
			deposits: []*deposit.Deposit{
				{
					Value:              2_000_000,
					ConfirmationHeight: 0,
				},
				{
					Value:              1_500_000,
					ConfirmationHeight: 5_004,
				},
			},
			targetValue: 1_000_000,
			expected: []*deposit.Deposit{
				{
					Value:              1_500_000,
					ConfirmationHeight: 5_004,
				},
			},
			expectedErr: "",
		},
		{
			name:        "single deposit insufficient by 1",
			deposits:    []*deposit.Deposit{d1},
			targetValue: 1_000_001,
			expected:    []*deposit.Deposit{},
			expectedErr: "not enough deposits to cover",
		},
		{
			name:        "target leaves exact dust limit change",
			deposits:    []*deposit.Deposit{d1},
			targetValue: 1_000_000 - dustLimit,
			expected:    []*deposit.Deposit{d1},
			expectedErr: "",
		},
		{
			name:        "target leaves dust change (just over)",
			deposits:    []*deposit.Deposit{d1},
			targetValue: 1_000_000 - dustLimit + 1,
			expected:    []*deposit.Deposit{},
			expectedErr: "not enough deposits to cover",
		},
		{
			name:        "all deposits exactly match target",
			deposits:    []*deposit.Deposit{d1, d2, d3},
			targetValue: d1.Value + d2.Value + d3.Value,
			expected:    []*deposit.Deposit{d1, d2, d3},
			expectedErr: "",
		},
		{
			name:        "sum minus dust limit is allowed (change == dust)",
			deposits:    []*deposit.Deposit{d1, d2, d3},
			targetValue: d1.Value + d2.Value + d3.Value - dustLimit,
			expected:    []*deposit.Deposit{d1, d2, d3},
			expectedErr: "",
		},
		{
			name:        "sum minus dust limit plus 1 is not allowed (dust change)",
			deposits:    []*deposit.Deposit{d1, d2, d3},
			targetValue: d1.Value + d2.Value + d3.Value - dustLimit + 1,
			expected:    []*deposit.Deposit{},
			expectedErr: "not enough deposits to cover",
		},
		{
			name:        "tie by value, prefer earlier expiry",
			deposits:    []*deposit.Deposit{d3, d4},
			targetValue: d4.Value - dustLimit, // d3/d4 have the
			// same value but different expiration.
			expected:    []*deposit.Deposit{d3},
			expectedErr: "",
		},
		{
			name: "prefilter filters deposits close to expiry",
			deposits: func() []*deposit.Deposit {
				// dClose expires before
				// htlcExpiry+DepositHtlcDelta and must be
				// filtered out. dOK expires exactly at the
				// threshold and must be eligible.
				dClose := &deposit.Deposit{
					Value:              3_000_000,
					ConfirmationHeight: 3000,
				}
				dClose.Hash = chainhash.Hash{5}
				dClose.Index = 0
				dOK := &deposit.Deposit{
					Value:              2_000_000,
					ConfirmationHeight: 3050,
				}
				dOK.Hash = chainhash.Hash{6}
				dOK.Index = 0
				return []*deposit.Deposit{dClose, dOK}
			}(),
			targetValue: 1_000_000,
			csvExpiry:   1000,
			blockHeight: 3000,
			expected: func() []*deposit.Deposit {
				// Only dOK should be considered.
				// dClose is filtered.
				dOK := &deposit.Deposit{
					Value:              2_000_000,
					ConfirmationHeight: 3050,
				}
				dOK.Hash = chainhash.Hash{6}
				dOK.Index = 0
				return []*deposit.Deposit{dOK}
			}(),
			expectedErr: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			setTestDepositParams(tc.deposits, tc.csvExpiry)
			setTestDepositParams(tc.expected, tc.csvExpiry)

			selectedDeposits, err := SelectDeposits(
				tc.targetValue, tc.deposits, tc.blockHeight,
			)
			if tc.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.expectedErr)
			}
			require.ElementsMatch(t, tc.expected, selectedDeposits)
		})
	}
}

// TestSelectDepositsUsesPerDepositExpiry verifies that deposit filtering and
// tie-breaking use the expiry of the address that owns each deposit.
func TestSelectDepositsUsesPerDepositExpiry(t *testing.T) {
	const (
		blockHeight        = uint32(2_000)
		confirmationHeight = int64(1_000)
	)

	newDeposit := func(id byte, value btcutil.Amount,
		expiry uint32) *deposit.Deposit {

		return &deposit.Deposit{
			Hash:               chainhash.Hash{id},
			Value:              value,
			ConfirmationHeight: confirmationHeight,
			AddressParams: &address.AddressParameters{
				Expiry: expiry,
			},
		}
	}

	t.Run("filter", func(t *testing.T) {
		// The larger deposit has only 1,000 blocks left and is not
		// swappable. The smaller deposit has 1,050 blocks left and is
		// exactly at the loop-in CLTV delta plus its safety buffer.
		tooClose := newDeposit(1, 3_000_000, 2_000)
		eligible := newDeposit(2, 2_000_000, 2_050)

		selected, err := SelectDeposits(
			1_000_000, []*deposit.Deposit{tooClose, eligible},
			blockHeight,
		)
		require.NoError(t, err)
		require.Equal(t, []*deposit.Deposit{eligible}, selected)
	})

	t.Run("tie break", func(t *testing.T) {
		laterExpiry := newDeposit(3, 3_000_000, 2_200)
		earlierExpiry := newDeposit(4, 3_000_000, 2_100)

		selected, err := SelectDeposits(
			1_000_000,
			[]*deposit.Deposit{laterExpiry, earlierExpiry},
			blockHeight,
		)
		require.NoError(t, err)
		require.Equal(t, []*deposit.Deposit{earlierExpiry}, selected)
	})
}

// TestInitiateLoopInAllowsReservedAutoloopLabel verifies that the internal
// loop-in manager path does not reject reserved autoloop labels. The RPC
// boundary owns that validation, while internal autoloop dispatch must be able
// to reuse the reserved labels directly.
func TestInitiateLoopInAllowsReservedAutoloopLabel(t *testing.T) {
	ctx := t.Context()

	const confirmationHeight = 0
	selectedDeposit := makeDeposit(1, 0, 9_000, confirmationHeight)
	selectedDeposit.AddressParams = &script.Parameters{Expiry: 10_000}
	selectedOutpoint := selectedDeposit.OutPoint.String()
	quoteErr := errors.New("quote failed")
	quoteGetter := &mockQuoteGetter{
		err: quoteErr,
	}

	manager, err := NewManager(&Config{
		AddressManager: &mockAddressManager{
			params: &script.Parameters{Expiry: 10_000},
		},
		DepositManager: &mockDepositManager{
			byOutpoint: map[string]*deposit.Deposit{
				selectedOutpoint: selectedDeposit,
			},
		},
		QuoteGetter: quoteGetter,
		NodePubkey:  route.Vertex{2},
	}, 200)
	require.NoError(t, err)

	_, err = manager.initiateLoopIn(ctx, &loop.StaticAddressLoopInRequest{
		DepositOutpoints: []string{selectedOutpoint},
		SelectedAmount:   selectedDeposit.Value,
		MaxSwapFee:       1_000,
		Label:            labels.AutoloopLabel(swap.TypeIn),
		Initiator:        "autoloop",
	})
	require.ErrorIs(t, err, quoteErr)
	require.NotContains(t, err.Error(), labels.ErrReservedPrefix.Error())
	require.Equal(t, selectedDeposit.Value, quoteGetter.amount)
}

// TestInitiateLoopInRejectsExpiringSelectedDeposit verifies manually selected
// outpoints use the same expiry runway check as automatic selection.
func TestInitiateLoopInRejectsExpiringSelectedDeposit(t *testing.T) {
	ctx := t.Context()

	const (
		blockHeight        = 3_000
		csvExpiry          = 1_000
		confirmationHeight = 2_000
	)

	selectedDeposit := makeDeposit(
		2, 0, 9_000, confirmationHeight,
	)
	selectedDeposit.AddressParams = &script.Parameters{Expiry: csvExpiry}
	selectedOutpoint := selectedDeposit.OutPoint.String()
	quoteGetter := &mockQuoteGetter{
		err: errors.New("quote should not be reached"),
	}

	manager, err := NewManager(&Config{
		AddressManager: &mockAddressManager{
			// A global expiry would make this deposit look fresh. The
			// deposit's owning address must take precedence.
			params: &script.Parameters{Expiry: csvExpiry * 2},
		},
		DepositManager: &mockDepositManager{
			byOutpoint: map[string]*deposit.Deposit{
				selectedOutpoint: selectedDeposit,
			},
		},
		QuoteGetter: quoteGetter,
		NodePubkey:  route.Vertex{2},
	}, blockHeight)
	require.NoError(t, err)

	_, err = manager.initiateLoopIn(ctx, &loop.StaticAddressLoopInRequest{
		DepositOutpoints: []string{selectedOutpoint},
		SelectedAmount:   selectedDeposit.Value,
		MaxSwapFee:       1_000,
		Initiator:        "test",
	})
	require.ErrorContains(t, err, "expires before htlc")
	require.Zero(t, quoteGetter.amount)
}

// TestInitiateLoopInAllowsFreshSelectedDeposit verifies the static address
// expiry and current height are passed to manual initiation validation in the
// correct order.
func TestInitiateLoopInAllowsFreshSelectedDeposit(t *testing.T) {
	ctx := t.Context()

	const (
		blockHeight        = 600
		csvExpiry          = 2_000
		confirmationHeight = 500
	)

	selectedDeposit := makeDeposit(
		3, 0, 9_000, confirmationHeight,
	)
	selectedDeposit.AddressParams = &script.Parameters{Expiry: csvExpiry}
	selectedOutpoint := selectedDeposit.OutPoint.String()
	quoteErr := errors.New("quote reached")
	quoteGetter := &mockQuoteGetter{err: quoteErr}

	manager, err := NewManager(&Config{
		AddressManager: &mockAddressManager{
			// A global expiry would reject this deposit. The deposit's
			// owning address must take precedence.
			params: &script.Parameters{Expiry: 10},
		},
		DepositManager: &mockDepositManager{
			byOutpoint: map[string]*deposit.Deposit{
				selectedOutpoint: selectedDeposit,
			},
		},
		QuoteGetter: quoteGetter,
		NodePubkey:  route.Vertex{2},
	}, blockHeight)
	require.NoError(t, err)

	_, err = manager.initiateLoopIn(ctx, &loop.StaticAddressLoopInRequest{
		DepositOutpoints: []string{selectedOutpoint},
		SelectedAmount:   selectedDeposit.Value,
		MaxSwapFee:       1_000,
		Initiator:        "test",
	})
	require.ErrorIs(t, err, quoteErr)
	require.Equal(t, selectedDeposit.Value, quoteGetter.amount)

	// Direct dispatch also validates fast mode before requesting a quote.
	for _, amount := range []btcutil.Amount{0, selectedDeposit.Value} {
		_, err = manager.initiateLoopIn(ctx, &loop.StaticAddressLoopInRequest{
			DepositOutpoints: []string{selectedOutpoint},
			SelectedAmount:   amount,
			Fast:             true,
		})
		require.ErrorIs(t, err, ErrFastRequiresChange)
	}
}

// TestUpdateLoopInSendsUpdateAfterSuccessfulStoreUpdate protects the
// notification contract: after a successful database update, the manager must
// publish the stored loop-in state to listeners.
func TestUpdateLoopInSendsUpdateAfterSuccessfulStoreUpdate(t *testing.T) {
	ctx := t.Context()
	swapHash := lntypes.Hash{1, 2, 3}
	updates := make(chan *StaticAddressLoopIn, 1)
	loopIn := &StaticAddressLoopIn{SwapHash: swapHash}
	loopIn.SetState(SignHtlcTx)

	loopInFsm := &FSM{
		cfg: &Config{
			Store: &mockStore{stored: true},
			SendUpdate: func(_ context.Context,
				updated *StaticAddressLoopIn) error {

				updates <- updated

				return nil
			},
		},
		loopIn: loopIn,
	}

	loopInFsm.updateLoopIn(ctx, fsm.Notification{
		PreviousState: SignHtlcTx,
		NextState:     MonitorInvoiceAndHtlcTx,
	})

	select {
	case updated := <-updates:
		require.Equal(t, swapHash, updated.SwapHash)
		require.Equal(t, MonitorInvoiceAndHtlcTx, updated.GetState())

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// TestHandleLoopInSweepReqRejectsInvalidServerNonce ensures that a malformed
// MuSig2 nonce returned by the server is rejected before it reaches the signer.
func TestHandleLoopInSweepReqRejectsInvalidServerNonce(t *testing.T) {
	ctx := t.Context()

	changeAddr := &script.Parameters{
		PkScript: []byte{0xaa, 0xbb},
	}

	const confirmationHeight = 0
	dep := makeDeposit(7, 0, 10_000, confirmationHeight)
	dep.AddressParams = changeAddr
	depOutpoint := outpointString(dep)

	swapHash := lntypes.Hash{9}
	loopIn := &StaticAddressLoopIn{
		SwapHash:         swapHash,
		DepositOutpoints: []string{depOutpoint},
		Deposits:         []*deposit.Deposit{dep},
		SelectedAmount:   dep.Value,
	}
	loopIn.SetState(Succeeded)

	sweepTx := makeSweepTx(
		[]wire.OutPoint{dep.OutPoint},
		[]*wire.TxOut{{
			Value:    int64(dep.Value),
			PkScript: []byte{0xcc, 0xdd},
		}},
	)
	sweepPacket, err := psbt.NewFromUnsignedTx(sweepTx)
	require.NoError(t, err)

	var psbtBuf bytes.Buffer
	require.NoError(t, sweepPacket.Serialize(&psbtBuf))

	addressMgr := &mockAddressManager{
		getParamsErr: errors.New("legacy address parameters unavailable"),
	}
	mgr := &Manager{
		cfg: &Config{
			AddressManager: addressMgr,
			DepositManager: &mockDepositManager{
				byOutpoint: map[string]*deposit.Deposit{
					depOutpoint: dep,
				},
			},
			Store: &mockStore{
				loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
					swapHash: loopIn,
				},
				mapIDs: map[lntypes.Hash][]deposit.ID{
					swapHash: {dep.ID},
				},
			},
		},
	}

	req := &swapserverrpc.ServerStaticLoopInSweepNotification{
		SweepTxPsbt: psbtBuf.Bytes(),
		SwapHash:    swapHash[:],
		DepositToNonces: map[string][]byte{
			depOutpoint: make([]byte, musig2.PubNonceSize-1),
		},
		PrevoutInfo: []*swapserverrpc.PrevoutInfo{{
			Value:       uint64(dep.Value),
			PkScript:    changeAddr.PkScript,
			TxidBytes:   dep.Hash[:],
			OutputIndex: dep.Index,
		}},
	}

	err = mgr.handleLoopInSweepReq(ctx, req)
	require.ErrorContains(t, err, "invalid server nonce")
	require.ErrorContains(t, err, depOutpoint)
	require.Zero(t, addressMgr.getParamsCalls.Load())
}

// TestHandleLoopInSweepReqRejectsMalformedPrevouts verifies that a sweep
// request whose prevout list matches the input count, but doesn't provide
// exactly one prevout per sweep input, is rejected before the sighash
// computation instead of panicking on a missing prevout.
func TestHandleLoopInSweepReqRejectsMalformedPrevouts(t *testing.T) {
	ctx := t.Context()

	const confirmationHeight = 0
	dep := makeDeposit(7, 0, 10_000, confirmationHeight)
	depOutpoint := outpointString(dep)

	// The sweep also spends an input that isn't one of our deposits, as is
	// the case for sweeps batched across clients.
	foreignOutpoint := wire.OutPoint{Hash: chainhash.Hash{8}, Index: 1}

	swapHash := lntypes.Hash{9}
	loopIn := &StaticAddressLoopIn{
		SwapHash:         swapHash,
		DepositOutpoints: []string{depOutpoint},
		Deposits:         []*deposit.Deposit{dep},
		SelectedAmount:   dep.Value,
	}
	loopIn.SetState(Succeeded)

	sweepTx := makeSweepTx(
		[]wire.OutPoint{dep.OutPoint, foreignOutpoint},
		[]*wire.TxOut{{
			Value:    int64(dep.Value),
			PkScript: []byte{0xcc, 0xdd},
		}},
	)
	sweepPacket, err := psbt.NewFromUnsignedTx(sweepTx)
	require.NoError(t, err)

	var psbtBuf bytes.Buffer
	require.NoError(t, sweepPacket.Serialize(&psbtBuf))

	mgr := &Manager{
		cfg: &Config{
			AddressManager: &mockAddressManager{},
			DepositManager: &mockDepositManager{
				byOutpoint: map[string]*deposit.Deposit{
					depOutpoint: dep,
				},
			},
			Store: &mockStore{
				loopIns: map[lntypes.Hash]*StaticAddressLoopIn{
					swapHash: loopIn,
				},
				mapIDs: map[lntypes.Hash][]deposit.ID{
					swapHash: {dep.ID},
				},
			},
		},
	}

	depositPrevout := &swapserverrpc.PrevoutInfo{
		Value:       uint64(dep.Value),
		PkScript:    []byte{0xaa, 0xbb},
		TxidBytes:   dep.Hash[:],
		OutputIndex: dep.Index,
	}
	unrelatedHash := chainhash.Hash{5}

	tests := []struct {
		name     string
		prevouts []*swapserverrpc.PrevoutInfo
		wantErr  string
	}{
		{
			// The deposit prevout is listed twice while the foreign
			// input has none.
			name: "duplicate prevout",
			prevouts: []*swapserverrpc.PrevoutInfo{
				depositPrevout, depositPrevout,
			},
			wantErr: "duplicate prevout",
		},
		{
			// The second prevout references an outpoint that the
			// sweep doesn't spend.
			name: "missing prevout",
			prevouts: []*swapserverrpc.PrevoutInfo{
				depositPrevout,
				{
					Value:       1_000,
					PkScript:    []byte{0xaa, 0xbb},
					TxidBytes:   unrelatedHash[:],
					OutputIndex: 0,
				},
			},
			wantErr: "missing prevout for transaction input " +
				foreignOutpoint.String(),
		},
	}

	for _, tc := range tests {
		req := &swapserverrpc.ServerStaticLoopInSweepNotification{
			SweepTxPsbt: psbtBuf.Bytes(),
			SwapHash:    swapHash[:],
			DepositToNonces: map[string][]byte{
				depOutpoint: make([]byte, musig2.PubNonceSize),
			},
			PrevoutInfo: tc.prevouts,
		}

		t.Run(tc.name, func(t *testing.T) {
			err := mgr.handleLoopInSweepReq(ctx, req)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// TestActiveDepositsForLoopInUsesCurrentDepositOutpoints verifies that
// recovery checks the current deposit outpoints reconstructed by the store
// rather than the original outpoint snapshot persisted on the swap.
func TestActiveDepositsForLoopInUsesCurrentDepositOutpoints(t *testing.T) {
	oldOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{0xaa},
		Index: 0,
	}
	currentDeposit := makeDeposit(0xbb, 1, 10_000, 42)

	manager := &Manager{
		cfg: &Config{
			DepositManager: &mockDepositManager{
				byOutpoint: map[string]*deposit.Deposit{
					currentDeposit.OutPoint.String(): currentDeposit,
				},
			},
		},
	}

	deposits, allActive := manager.activeDepositsForLoopIn(
		&StaticAddressLoopIn{
			DepositOutpoints: []string{oldOutpoint.String()},
			Deposits:         []*deposit.Deposit{currentDeposit},
		},
	)
	require.True(t, allActive)
	require.Equal(t, []*deposit.Deposit{currentDeposit}, deposits)
}

// TestGetAllSwapsPreservesStoreDeposits verifies that list responses keep the
// store's swap_hash/deposit-id reconstruction even when DepositOutpoints is an
// original input snapshot and the deposit's current outpoint has changed.
func TestGetAllSwapsPreservesStoreDeposits(t *testing.T) {
	oldOutpoint := wire.OutPoint{
		Hash:  chainhash.Hash{0xcc},
		Index: 0,
	}
	currentDeposit := makeDeposit(0xdd, 1, 10_000, 42)
	swap := &StaticAddressLoopIn{
		DepositOutpoints: []string{oldOutpoint.String()},
		Deposits:         []*deposit.Deposit{currentDeposit},
	}

	manager := &Manager{
		cfg: &Config{
			Store: &mockStore{
				swaps: []*StaticAddressLoopIn{swap},
			},
		},
	}

	swaps, err := manager.GetAllSwaps(t.Context())
	require.NoError(t, err)
	require.Len(t, swaps, 1)
	require.Equal(t, []string{oldOutpoint.String()}, swaps[0].DepositOutpoints)
	require.Equal(t, []*deposit.Deposit{currentDeposit}, swaps[0].Deposits)
}

func setTestDepositParams(deposits []*deposit.Deposit, expiry uint32) {
	for _, d := range deposits {
		d.AddressParams = &address.AddressParameters{
			Expiry: expiry,
		}
	}
}

// TestIsSwappableUnconfirmed checks that an unconfirmed deposit is considered
// swappable because its CSV timeout has not started yet.
func TestIsSwappableUnconfirmed(t *testing.T) {
	require.True(t, IsSwappable(0, 5000, 1000))
}

// mockDepositManager implements DepositManager for tests.
type mockDepositManager struct {
	// activeDeposits is the set returned by GetActiveDepositsInState.
	activeDeposits []*deposit.Deposit

	// byOutpoint maps outpoint strings to deposits for direct lookups.
	byOutpoint map[string]*deposit.Deposit
}

func (m *mockDepositManager) EnsureDepositsFresh(context.Context) error {
	return nil
}

func (m *mockDepositManager) GetAllDeposits(_ context.Context) (
	[]*deposit.Deposit, error) {

	return nil, nil
}

func (m *mockDepositManager) AllStringOutpointsActiveDeposits(outpoints []string,
	state fsm.StateType) ([]*deposit.Deposit, bool) {

	if state != deposit.Deposited && state != fsm.EmptyState {
		return nil, false
	}

	if m.byOutpoint == nil {
		return nil, false
	}

	res := make([]*deposit.Deposit, 0, len(outpoints))
	for _, outpoint := range outpoints {
		selectedDeposit, ok := m.byOutpoint[outpoint]
		if !ok {
			return nil, false
		}

		res = append(res, selectedDeposit)
	}

	return res, true
}

func (m *mockDepositManager) TransitionDeposits(_ context.Context,
	_ []*deposit.Deposit, _ fsm.EventType, _ fsm.StateType) error {

	return nil
}

func (m *mockDepositManager) LockDepositsForSwap(ctx context.Context,
	deposits []*deposit.Deposit, _ lntypes.Hash) error {

	return m.TransitionDeposits(ctx, deposits,
		deposit.OnLoopInInitiated, deposit.LoopingIn)
}

func (m *mockDepositManager) ReleaseDepositsForSwap(ctx context.Context,
	deposits []*deposit.Deposit, _ lntypes.Hash) error {

	return m.TransitionDeposits(ctx, deposits, fsm.OnError, deposit.Deposited)
}

func (m *mockDepositManager) RestoreLoopInClaim(context.Context,
	[]*deposit.Deposit, lntypes.Hash) error {

	return nil
}

// ClaimHtlcTimeoutDeposits implements DepositManager with a no-op.
func (m *mockDepositManager) ClaimHtlcTimeoutDeposits(context.Context,
	[]*deposit.Deposit, lntypes.Hash) error {

	return nil
}

func (m *mockDepositManager) GetLoopInClaim(wire.OutPoint) (lntypes.Hash, bool) {
	return lntypes.Hash{}, false
}

func (m *mockDepositManager) ClearLoopInClaim(wire.OutPoint) {}

func (m *mockDepositManager) DepositsForOutpoints(_ context.Context,
	outpoints []string, ignoreUnknown bool) ([]*deposit.Deposit, error) {

	res := make([]*deposit.Deposit, 0, len(outpoints))
	for _, op := range outpoints {
		if d, ok := m.byOutpoint[op]; ok {
			res = append(res, d)
		}
	}
	return res, nil
}

func (m *mockDepositManager) GetActiveDepositsInState(_ fsm.StateType) (
	[]*deposit.Deposit, error) {

	return m.activeDeposits, nil
}

// mockQuoteGetter records the inputs to quote requests and returns a fixed
// loop-in quote.
type mockQuoteGetter struct {
	// quote is the response returned from GetLoopInQuote.
	quote *loop.LoopInQuote

	// err is the optional error returned from GetLoopInQuote.
	err error

	// amount records the quoted amount.
	amount btcutil.Amount

	// lastHop records the quoted last hop.
	lastHop *route.Vertex

	// initiator records the quoted initiator string.
	initiator string

	// numDeposits records the quoted deposit count.
	numDeposits uint32

	// fast records the quoted fast flag.
	fast bool
}

// GetLoopInQuote returns the configured quote and records the request
// parameters for assertions.
func (m *mockQuoteGetter) GetLoopInQuote(_ context.Context,
	amt btcutil.Amount, _ route.Vertex, lastHop *route.Vertex,
	_ [][]zpay32.HopHint, initiator string, numDeposits uint32,
	fast bool) (*loop.LoopInQuote, error) {

	m.amount = amt
	m.lastHop = lastHop
	m.initiator = initiator
	m.numDeposits = numDeposits
	m.fast = fast

	if m.err != nil {
		return nil, m.err
	}

	return m.quote, nil
}

// mockStore implements StaticAddressLoopInStore for tests.
type mockStore struct {
	swaps   []*StaticAddressLoopIn
	loopIns map[lntypes.Hash]*StaticAddressLoopIn
	mapIDs  map[lntypes.Hash][]deposit.ID
	stored  bool
}

func (s *mockStore) CreateLoopIn(_ context.Context,
	_ *StaticAddressLoopIn) error {

	return nil
}

func (s *mockStore) UpdateLoopIn(_ context.Context,
	_ *StaticAddressLoopIn) error {

	return nil
}

func (s *mockStore) GetStaticAddressLoopInSwapsByStates(_ context.Context,
	_ []fsm.StateType) ([]*StaticAddressLoopIn, error) {

	return s.swaps, nil
}

func (s *mockStore) GetPaidStaticAddressLoopInClaims(_ context.Context,
	afterID int32) (
	[]LoopInClaim, error) {

	var claims []LoopInClaim
	for _, swap := range s.loopIns {
		if swap.ID > afterID && (swap.GetState() == Succeeded ||
			swap.GetState() == SucceededTransitioningFailed) {

			claims = append(claims, LoopInClaim{
				ID: swap.ID, SwapHash: swap.SwapHash, State: swap.GetState(),
				DepositOutpoints: swap.DepositOutpoints,
			})
		}
	}
	return claims, nil
}
func (s *mockStore) IsStored(_ context.Context, _ lntypes.Hash) (bool, error) {
	return s.stored, nil
}

// RecordStaticAddressRiskDecision implements Store for manager tests.
func (s *mockStore) RecordStaticAddressRiskDecision(context.Context,
	lntypes.Hash, ConfirmationRiskDecision) error {

	return nil
}

func (s *mockStore) GetLoopInByHash(_ context.Context,
	swapHash lntypes.Hash) (*StaticAddressLoopIn, error) {

	li, ok := s.loopIns[swapHash]
	if !ok {
		return nil, nil
	}
	return li, nil
}

// BatchMapDepositsToSwapHashes implements Store for manager tests.
func (s *mockStore) BatchMapDepositsToSwapHashes(context.Context,
	map[deposit.ID]lntypes.Hash) error {

	return nil
}

func (s *mockStore) SwapHashesForDepositIDs(_ context.Context,
	depositIDs []deposit.ID) (map[lntypes.Hash][]deposit.ID, error) {

	// Filter the prepared mapping to only include hashes that reference
	// any of the provided deposit IDs.
	idSet := make(map[deposit.ID]struct{}, len(depositIDs))
	for _, id := range depositIDs {
		idSet[id] = struct{}{}
	}
	res := make(map[lntypes.Hash][]deposit.ID)
	for h, ids := range s.mapIDs {
		for _, id := range ids {
			if _, ok := idSet[id]; ok {
				res[h] = ids
				break
			}
		}
	}

	return res, nil
}

// helper to create a deposit with specific outpoint and value.
func makeDeposit(h byte, index uint32, value btcutil.Amount,
	confirmationHeight int64) *deposit.Deposit {

	d := &deposit.Deposit{
		Value:              value,
		ConfirmationHeight: confirmationHeight,
	}

	d.Hash = chainhash.Hash{h}
	d.Index = index
	var id deposit.ID
	id[0] = h
	d.ID = id

	return d
}

// helper to outpoint string as used by txin.PreviousOutPoint.String().
func outpointString(d *deposit.Deposit) string {
	return wire.OutPoint{Hash: d.Hash, Index: d.Index}.String()
}

// build a sweep tx with given inputs and outputs.
func makeSweepTx(inputs []wire.OutPoint, outputs []*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	for _, in := range inputs {
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: in})
	}
	for _, out := range outputs {
		tx.AddTxOut(out)
	}

	return tx
}

// TestCheckChange exercises all relevant scenarios for checkChange.
func TestCheckChange(t *testing.T) {
	const missingExpectedChange = "couldn't find expected change"

	ctx := t.Context()

	// Prepare shared and per-swap change addresses, plus unrelated outputs.
	changeAddr := &script.Parameters{PkScript: []byte{0xaa, 0xbb}}
	freshChangeAddr := &script.Parameters{PkScript: []byte{0xab, 0xcd}}
	otherAddr := &script.Parameters{PkScript: []byte{0xcc, 0xdd}}
	serverAddr := &script.Parameters{PkScript: []byte{0xee, 0xff}}

	// Prepare swaps (loop-ins) with varying deposit totals and selections.
	// Helper to make a swap with deposits and selected amount.
	makeSwap := func(h byte, deposits []*deposit.Deposit,
		selected btcutil.Amount,
		changeAddress *script.Parameters) (lntypes.Hash,
		*StaticAddressLoopIn) {

		var hash lntypes.Hash
		hash[0] = h
		outpoints := make([]string, len(deposits))
		for i, d := range deposits {
			outpoints[i] = d.String()
		}
		li := &StaticAddressLoopIn{
			DepositOutpoints:    outpoints,
			Deposits:            deposits,
			SelectedAmount:      selected,
			ChangeAddressParams: changeAddress,
		}
		return hash, li
	}

	// Deposits belonging to different swaps.
	const confirmationHeight = 0
	s1d1 := makeDeposit(1, 0, 1000, confirmationHeight)
	s1d2 := makeDeposit(1, 1, 2000, confirmationHeight)
	s2d1 := makeDeposit(2, 0, 1500, confirmationHeight)
	s3d1 := makeDeposit(3, 0, 800, confirmationHeight)
	s4d1 := makeDeposit(4, 0, 900, confirmationHeight)
	s5d1 := makeDeposit(5, 0, 700, confirmationHeight)

	// Swaps:
	// A: total 3000, selected 3000 => no change.
	hA, liA := makeSwap(
		10, []*deposit.Deposit{s1d1, s1d2}, 3000, changeAddr,
	)
	// B: total 1500, selected 1000 => change 500.
	hB, liB := makeSwap(11, []*deposit.Deposit{s2d1}, 1000, changeAddr)
	// C: total 800, selected 400 => change 400.
	hC, liC := makeSwap(12, []*deposit.Deposit{s3d1}, 400, changeAddr)
	// D: total 900, selected 500 => change 400.
	hD, liD := makeSwap(13, []*deposit.Deposit{s4d1}, 500, changeAddr)
	// E: total 700, selected 400 => change 300 to a fresh address.
	hE, liE := makeSwap(
		14, []*deposit.Deposit{s5d1}, 400, freshChangeAddr,
	)

	// Mapping deposits -> swaps (by deposit IDs).
	mapIDs := map[lntypes.Hash][]deposit.ID{
		hA: {s1d1.ID, s1d2.ID},
		hB: {s2d1.ID},
		hC: {s3d1.ID},
		hD: {s4d1.ID},
		hE: {s5d1.ID},
	}

	loopIns := map[lntypes.Hash]*StaticAddressLoopIn{
		hA: liA,
		hB: liB,
		hC: liC,
		hD: liD,
		hE: liE,
	}

	// Common manager with mocked dependencies; will change inputs per test.
	mgr := &Manager{
		cfg: &Config{
			DepositManager: &mockDepositManager{
				byOutpoint: map[string]*deposit.Deposit{},
			},
			Store: &mockStore{
				loopIns: loopIns,
				mapIDs:  mapIDs,
			},
		},
	}

	type testCase struct {
		name           string
		inDeps         []*deposit.Deposit // deposits referenced by tx inputs
		outputs        []*wire.TxOut      // outputs in sweep tx
		expectErr      bool
		expectedErrMsg string
	}

	cases := []testCase{
		{
			name:   "no change expected (selected == total)",
			inDeps: []*deposit.Deposit{s1d1, s1d2},
			// No change output required.
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
			},
		},
		{
			name:   "single swap change present",
			inDeps: []*deposit.Deposit{s2d1}, // B -> change 500
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
				{
					Value:    500,
					PkScript: changeAddr.PkScript,
				},
			},
		},
		{
			name:   "shared script changes aggregated",
			inDeps: []*deposit.Deposit{s2d1, s3d1}, // B(500)+C(400)
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
				{
					Value:    900,
					PkScript: changeAddr.PkScript,
				},
			},
		},
		{
			name:   "identical shared script changes aggregated",
			inDeps: []*deposit.Deposit{s3d1, s4d1}, // C(400)+D(400)
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
				{
					Value:    800,
					PkScript: changeAddr.PkScript,
				},
			},
		},
		{
			name:   "split shared script changes rejected",
			inDeps: []*deposit.Deposit{s3d1, s4d1}, // C(400)+D(400)
			outputs: []*wire.TxOut{
				{
					Value:    400,
					PkScript: changeAddr.PkScript,
				},
				{
					Value:    400,
					PkScript: changeAddr.PkScript,
				},
			},
			expectErr:      true,
			expectedErrMsg: missingExpectedChange,
		},
		{
			name:   "distinct change scripts remain separate",
			inDeps: []*deposit.Deposit{s2d1, s5d1}, // B(500)+E(300)
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
				{
					Value:    500,
					PkScript: changeAddr.PkScript,
				},
				{
					Value:    300,
					PkScript: freshChangeAddr.PkScript,
				},
			},
		},
		{
			name:           "missing change output results in error",
			inDeps:         []*deposit.Deposit{s2d1}, // expect 500
			outputs:        []*wire.TxOut{},
			expectErr:      true,
			expectedErrMsg: missingExpectedChange,
		},
		{
			name:   "wrong address for change output",
			inDeps: []*deposit.Deposit{s2d1}, // expect 500
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
				{
					Value:    500,
					PkScript: otherAddr.PkScript,
				},
			},
			expectErr:      true,
			expectedErrMsg: missingExpectedChange,
		},
		{
			name:   "wrong amount for change output",
			inDeps: []*deposit.Deposit{s2d1}, // expect 500
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
				{
					Value:    400,
					PkScript: changeAddr.PkScript,
				},
			},
			expectErr:      true,
			expectedErrMsg: missingExpectedChange,
		},
		{
			name:   "mixed swaps some with change some without",
			inDeps: []*deposit.Deposit{s1d1, s1d2, s3d1}, // A(0)+C(400)=400
			outputs: []*wire.TxOut{
				{
					Value:    1337,
					PkScript: serverAddr.PkScript,
				},
				{
					Value:    400,
					PkScript: changeAddr.PkScript,
				},
				{
					Value:    1000,
					PkScript: otherAddr.PkScript,
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Prepare inputs mapping for deposit manager.
			mdm := &mockDepositManager{
				byOutpoint: map[string]*deposit.Deposit{},
			}
			inputs := make([]wire.OutPoint, 0, len(tc.inDeps))
			for _, d := range tc.inDeps {
				mdm.byOutpoint[outpointString(d)] = d
				inputs = append(
					inputs, wire.OutPoint{
						Hash:  d.Hash,
						Index: d.Index,
					},
				)
			}
			mgr.cfg.DepositManager = mdm

			tx := makeSweepTx(inputs, tc.outputs)
			err := mgr.checkChange(ctx, tx)
			if tc.expectErr {
				require.Error(t, err)
				if tc.expectedErrMsg != "" {
					require.ErrorContains(
						t, err, tc.expectedErrMsg,
					)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}
