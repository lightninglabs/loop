package loopd

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/looprpc"
	"github.com/lightninglabs/loop/staticaddr/deposit"
	"github.com/lightninglabs/loop/staticaddr/loopin"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type depositEstimateWallet struct {
	lnrpc.LightningClient

	request  *lnrpc.EstimateFeeRequest
	response *lnrpc.EstimateFeeResponse
	err      error
}

func (w *depositEstimateWallet) EstimateFee(_ context.Context,
	req *lnrpc.EstimateFeeRequest, _ ...grpc.CallOption) (
	*lnrpc.EstimateFeeResponse, error) {

	w.request = req
	return w.response, w.err
}

type depositEstimateClient struct {
	lndclient.LightningClient

	wallet *depositEstimateWallet
}

func (c *depositEstimateClient) RawClientWithMacAuth(ctx context.Context) (
	context.Context, time.Duration, lnrpc.LightningClient) {

	return ctx, time.Second, c.wallet
}

// TestWalletFundedStaticQuote checks both halves of the quote before any
// deposit exists. Only the wallet estimator and swap quoter are available.
func TestWalletFundedStaticQuote(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	const amount = 100_000
	quoter := &staticAddrTestLoopInQuoter{}
	wallet := &depositEstimateWallet{
		response: &lnrpc.EstimateFeeResponse{FeeSat: 300, SatPerVbyte: 2},
	}
	server := &swapClientServer{
		loopInQuoter: quoter,
		lnd: &lndclient.LndServices{
			Client:      &depositEstimateClient{wallet: wallet},
			WalletKit:   &fundingWallet{feeRate: 625},
			ChainParams: &chaincfg.RegressionNetParams,
		},
	}
	req := &looprpc.QuoteRequest{
		Amt:  amount,
		Fast: true,
	}
	resp, err := server.GetLoopInQuote(t.Context(), req)
	require.NoError(t, err)
	require.EqualValues(t, 1, quoter.request.NumDeposits)
	require.EqualValues(t, amount, quoter.request.Amount)
	require.True(t, quoter.request.Fast)
	require.EqualValues(t, 300, resp.HtlcPublishFeeSat)
	require.EqualValues(t, loop.DefaultHtlcConfTarget, wallet.request.TargetConf)
	require.Len(t, wallet.request.AddrToAmount, 1)
	for dest, sat := range wallet.request.AddrToAmount {
		addr, err := btcutil.DecodeAddress(dest, server.lnd.ChainParams)
		require.NoError(t, err)
		require.IsType(t, (*btcutil.AddressTaproot)(nil), addr)
		require.EqualValues(t, amount, sat)
	}

	req.ConfTarget = 12
	_, err = server.GetLoopInQuote(t.Context(), req)
	require.NoError(t, err)
	require.EqualValues(t, 12, wallet.request.TargetConf)
	wallet.response.SatPerVbyte = 101
	_, err = server.GetLoopInQuote(t.Context(), req)
	require.NoError(t, err)
	wallet.err = errors.New("insufficient funds")
	_, err = server.GetLoopInQuote(t.Context(), req)
	require.ErrorIs(t, err, wallet.err)

	for _, invalid := range []*looprpc.QuoteRequest{
		{Amt: amount, ExternalHtlc: true},
		{Amt: 329},
		{Amt: btcutil.MaxSatoshi + 1},
		{Amt: amount, ConfTarget: 1},
	} {
		wallet.request = nil
		quoter.request = nil
		_, err := server.GetLoopInQuote(t.Context(), invalid)
		require.Error(t, err)
		require.Nil(t, wallet.request)
		require.Nil(t, quoter.request)
	}
}

// TestLoopInFundingLimits checks the public RPC before it has access to a
// funding wallet. An external request or a fee above the cap must stop here.
func TestLoopInFundingLimits(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)
	quoter := &staticAddrTestLoopInQuoter{}
	wallet := &depositEstimateWallet{
		response: &lnrpc.EstimateFeeResponse{FeeSat: 300, SatPerVbyte: 2},
	}
	funds := &fundingWallet{feeRate: 625}
	server := &swapClientServer{
		loopInQuoter: quoter,
		lnd: &lndclient.LndServices{
			Client:      &depositEstimateClient{wallet: wallet},
			WalletKit:   funds,
			ChainParams: &chaincfg.RegressionNetParams,
		},
	}
	req := &looprpc.LoopInRequest{Amt: 100_000, ExternalHtlc: true}
	_, err := server.LoopIn(t.Context(), req)
	require.ErrorContains(t, err, "use NewStaticAddress and StaticAddressLoopIn")
	_, quoteErr := server.GetLoopInQuote(t.Context(), &looprpc.QuoteRequest{
		Amt: req.Amt, ExternalHtlc: true,
	})
	require.EqualError(t, quoteErr, err.Error())
	require.Nil(t, quoter.request)
	req.ExternalHtlc = false
	req.MaxMinerFee = 299
	_, err = server.LoopIn(t.Context(), req)
	require.ErrorContains(t, err, "exceeds the requested limit")
	require.EqualValues(t, 1, quoter.request.NumDeposits)
	require.Zero(t, funds.sends)
}

type discoveredFunding struct {
	staticAddressDepositManager

	wallet *fundingWallet
}

// Match the actual wallet transaction, whose first output is change.
func (d discoveredFunding) AllStringOutpointsActiveDeposits(ops []string,
	state fsm.StateType) ([]*deposit.Deposit, bool) {

	want := wire.OutPoint{Hash: d.wallet.tx.TxHash(), Index: 1}
	return nil, state == deposit.Deposited && slices.Equal(ops, []string{want.String()})
}

// EnsureDepositsFresh accepts the refresh that precedes each lookup.
func (d discoveredFunding) EnsureDepositsFresh(context.Context) error {
	return nil
}

// waitingDeposits reports the funded deposit once activeAfter refreshes were
// requested, or never if activeAfter is zero. Each refresh runs onRefresh and
// returns refreshErr.
type waitingDeposits struct {
	staticAddressDepositManager

	activeAfter int
	refreshErr  error
	onRefresh   func(refreshes int)

	refreshes int
	lookups   int
}

func (d *waitingDeposits) EnsureDepositsFresh(context.Context) error {
	d.refreshes++
	if d.onRefresh != nil {
		d.onRefresh(d.refreshes)
	}

	return d.refreshErr
}

func (d *waitingDeposits) AllStringOutpointsActiveDeposits(_ []string,
	state fsm.StateType) ([]*deposit.Deposit, bool) {

	d.lookups++
	active := state == deposit.Deposited && d.activeAfter > 0 &&
		d.refreshes >= d.activeAfter

	return nil, active
}

// TestWaitForStaticDeposit checks how long the wait for a funded deposit
// lasts, that it refreshes the deposit manager before each lookup, and which
// error it reports when the deposit does not appear.
func TestWaitForStaticDeposit(t *testing.T) {
	t.Parallel()

	const (
		interval = staticDepositWaitInterval
		timeout  = staticDepositWaitTimeout
		maxPolls = int(timeout / interval)
	)
	errLnd := errors.New("lnd unavailable")

	tests := []struct {
		name string

		// activeAfter is the refresh that discovers the deposit.
		activeAfter int

		// refreshErr is returned by every refresh.
		refreshErr error

		// cancelAt is the refresh during which the caller goes away.
		cancelAt int

		// wantErrs are the errors that the wait must wrap.
		wantErrs []error

		// wantRefreshes lists the allowed refresh counts. The deadline
		// and the last tick fire at the same instant, so a wait that
		// times out may poll once more.
		wantRefreshes []int

		wantElapsed time.Duration
	}{{
		name:          "found by the first refresh",
		activeAfter:   1,
		wantRefreshes: []int{1},
	}, {
		name:          "found after polling",
		activeAfter:   4,
		wantRefreshes: []int{4},
		wantElapsed:   3 * interval,
	}, {
		name:          "found by a refresh that failed",
		activeAfter:   2,
		refreshErr:    deposit.ErrConfirmationSnapshotUnavailable,
		wantRefreshes: []int{2},
		wantElapsed:   interval,
	}, {
		name:          "never found",
		wantErrs:      []error{context.DeadlineExceeded},
		wantRefreshes: []int{maxPolls, maxPolls + 1},
		wantElapsed:   timeout,
	}, {
		name:          "never found and refresh fails",
		refreshErr:    errLnd,
		wantErrs:      []error{context.DeadlineExceeded, errLnd},
		wantRefreshes: []int{maxPolls, maxPolls + 1},
		wantElapsed:   timeout,
	}, {
		name:          "caller canceled",
		cancelAt:      2,
		wantErrs:      []error{context.Canceled},
		wantRefreshes: []int{2},
		wantElapsed:   interval,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// The bubble's fake clock makes the wait instant and
			// its duration exact.
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				deposits := &waitingDeposits{
					activeAfter: tc.activeAfter,
					refreshErr:  tc.refreshErr,
					onRefresh: func(refreshes int) {
						if refreshes == tc.cancelAt {
							cancel()
						}
					},
				}
				server := &swapClientServer{
					depositManager: deposits,
				}

				start := time.Now()
				err := server.waitForStaticDeposit(
					ctx, []string{"txid:0"},
				)
				require.Equal(
					t, tc.wantElapsed, time.Since(start),
				)
				require.Contains(
					t, tc.wantRefreshes, deposits.refreshes,
				)

				// Every lookup follows a refresh of its own.
				require.Equal(
					t, deposits.refreshes, deposits.lookups,
				)

				if len(tc.wantErrs) == 0 {
					require.NoError(t, err)
					return
				}
				for _, wantErr := range tc.wantErrs {
					require.ErrorIs(t, err, wantErr)
				}
			})
		})
	}
}

type fundedSwapBackend struct {
	staticSwapManager

	request *loop.StaticAddressLoopInRequest
	err     error

	// requestCtxErr is the state of the context that the request was
	// delivered with.
	requestCtxErr error
}

func (b *fundedSwapBackend) DeliverLoopInRequest(ctx context.Context,
	req *loop.StaticAddressLoopInRequest) (*loopin.StaticAddressLoopIn, error) {

	b.request = req
	b.requestCtxErr = ctx.Err()
	return &loopin.StaticAddressLoopIn{SwapHash: lntypes.Hash{1}}, b.err
}

// TestLoopInUsesFundedOutput drives the public method from quote through
// wallet publication, exact-output discovery, and static manager dispatch.
func TestLoopInUsesFundedOutput(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)
	for _, fail := range []bool{false, true} {
		addrMgr, mock := newTestStaticAddressContext(t, 14400)

		// The wallet estimates 2.5 sat/vbyte, a rate that the whole
		// sat/vbyte field of the dry run cannot express.
		wallet := &fundingWallet{
			WalletKitClient: mock.WalletKit,
			feeRate:         625,
		}
		backend := &fundedSwapBackend{}
		if fail {
			backend.err = errors.New("swap refused")
		}
		server := &swapClientServer{
			loopInQuoter:         &staticAddrTestLoopInQuoter{},
			staticAddressManager: addrMgr,
			depositManager:       discoveredFunding{wallet: wallet},
			staticLoopInManager:  backend,
			lnd: &lndclient.LndServices{
				WalletKit: wallet, ChainParams: mock.ChainParams,
				Client: &depositEstimateClient{wallet: &depositEstimateWallet{
					response: &lnrpc.EstimateFeeResponse{FeeSat: 300, SatPerVbyte: 2},
				}},
			},
		}
		req := &looprpc.LoopInRequest{Amt: 100000, MaxMinerFee: 300,
			MaxSwapFee: 500, Label: "manual", Private: true}
		resp, err := server.LoopIn(t.Context(), req)
		require.NotNil(t, wallet.tx)
		require.EqualValues(t, 625, wallet.rate)
		op := wire.OutPoint{Hash: wallet.tx.TxHash(), Index: 1}
		require.NotNil(t, backend.request)
		require.Equal(t, []string{op.String()}, backend.request.DepositOutpoints)
		require.EqualValues(t, req.MaxSwapFee, backend.request.MaxSwapFee)
		require.Equal(t, req.Label, backend.request.Label)
		require.True(t, backend.request.Private)
		if fail {
			require.ErrorIs(t, err, backend.err)
			require.ErrorContains(t, err, op.String())
			continue
		}
		require.NoError(t, err)
		hash := lntypes.Hash{1}
		require.Equal(t, hash[:], resp.IdBytes)
	}
}

// newFundedLoopInServer returns a server whose LoopIn funds a deposit from the
// given wallet and looks it up in the given deposit manager.
func newFundedLoopInServer(t *testing.T, wallet *fundingWallet,
	deposits staticAddressDepositManager,
	backend *fundedSwapBackend) *swapClientServer {

	t.Helper()

	addrMgr, mock := newTestStaticAddressContext(t, 14400)
	wallet.WalletKitClient = mock.WalletKit
	estimate := &lnrpc.EstimateFeeResponse{FeeSat: 300, SatPerVbyte: 2}

	return &swapClientServer{
		loopInQuoter:         &staticAddrTestLoopInQuoter{},
		staticAddressManager: addrMgr,
		depositManager:       deposits,
		staticLoopInManager:  backend,
		lnd: &lndclient.LndServices{
			WalletKit:   wallet,
			ChainParams: mock.ChainParams,
			Client: &depositEstimateClient{
				wallet: &depositEstimateWallet{
					response: estimate,
				},
			},
		},
	}
}

// TestLoopInCallerGoneAfterFunding checks the public method when the caller
// goes away once the wallet was asked to pay. The request must not stop
// halfway: the wallet is asked to pay once and the swap for the funded
// deposit is still dispatched.
func TestLoopInCallerGoneAfterFunding(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	tests := []struct {
		name string

		// duringSend cancels while the wallet handles the payment.
		// Otherwise the caller goes away during the first refresh,
		// which follows the payment.
		duringSend bool
	}{{
		name:       "during the wallet payment",
		duringSend: true,
	}, {
		name: "while waiting for the deposit",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			wallet := &fundingWallet{feeRate: 625}
			deposits := &waitingDeposits{activeAfter: 1}
			if tc.duringSend {
				wallet.onSend = cancel
			} else {
				deposits.onRefresh = func(int) {
					cancel()
				}
			}
			backend := &fundedSwapBackend{}
			server := newFundedLoopInServer(
				t, wallet, deposits, backend,
			)

			resp, err := server.LoopIn(ctx, &looprpc.LoopInRequest{
				Amt:         100_000,
				MaxMinerFee: 300,
				MaxSwapFee:  500,
			})
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.NoError(t, err)

			// The wallet did not see the cancellation and was
			// asked to pay once.
			require.Equal(t, 1, wallet.sends)
			require.NoError(t, wallet.sendCtxErr)

			// Neither did the swap manager, which received the
			// funded deposit.
			op := wire.OutPoint{Hash: wallet.tx.TxHash(), Index: 1}
			require.NotNil(t, backend.request)
			require.NoError(t, backend.requestCtxErr)
			require.Equal(
				t, []string{op.String()},
				backend.request.DepositOutpoints,
			)
			hash := lntypes.Hash{1}
			require.Equal(t, hash[:], resp.IdBytes)
		})
	}
}

// TestLoopInFundedDepositNotFound checks the public method when the funded
// deposit never becomes available. No swap is dispatched, and the error names
// the outpoint that the caller needs to resume.
func TestLoopInFundedDepositNotFound(t *testing.T) {
	t.Parallel()
	setLogger(btclog.Disabled)

	// The bubble's fake clock skips the wait for the deposit.
	synctest.Test(t, func(t *testing.T) {
		wallet := &fundingWallet{feeRate: 625}
		deposits := &waitingDeposits{}
		backend := &fundedSwapBackend{}
		server := newFundedLoopInServer(t, wallet, deposits, backend)

		start := time.Now()
		resp, err := server.LoopIn(t.Context(), &looprpc.LoopInRequest{
			Amt:         100_000,
			MaxMinerFee: 300,
			MaxSwapFee:  500,
		})
		require.Nil(t, resp)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, staticDepositWaitTimeout, time.Since(start))

		require.Equal(t, 1, wallet.sends)
		op := wire.OutPoint{Hash: wallet.tx.TxHash(), Index: 1}
		require.ErrorContains(
			t, err, "deposit "+op.String()+" was funded",
		)
		require.ErrorContains(
			t, err, "loop static in --utxo "+op.String(),
		)
		require.Nil(t, backend.request)
	})
}
