package main

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightninglabs/loop/looprpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gopkg.in/macaroon.v2"
)

func TestWalletFundedQuote(t *testing.T) {
	req := &looprpc.QuoteRequest{Amt: 100_000}
	quote := &looprpc.InQuoteResponse{
		QuotedAmt: req.Amt, SwapFeeSat: 1000,
		HtlcPublishFeeSat: 250,
	}
	require.NoError(t, validateWalletFundedQuote(req, quote))

	for _, modify := range []func(*looprpc.InQuoteResponse){
		func(q *looprpc.InQuoteResponse) { q.HtlcPublishFeeSat = -1 },
		func(q *looprpc.InQuoteResponse) { q.HtlcPublishFeeSat = 0 },
		func(q *looprpc.InQuoteResponse) { q.SwapFeeSat = req.Amt },
		func(q *looprpc.InQuoteResponse) { q.QuotedAmt++ },
	} {
		invalid := proto.Clone(quote).(*looprpc.InQuoteResponse)
		modify(invalid)
		require.Error(t, validateWalletFundedQuote(req, invalid))
	}
}

// A slow confirmation must still produce a fresh time-limited credential for
// the subsequent wallet request.
func TestTimedMacaroonRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base, err := macaroon.New([]byte("test-root"), []byte("id"),
			"loop", macaroon.V2)
		require.NoError(t, err)
		cred := timedMacaroon{mac: base}
		before, err := cred.GetRequestMetadata(t.Context())
		require.NoError(t, err)
		time.Sleep(2 * time.Minute)
		after, err := cred.GetRequestMetadata(t.Context())
		require.NoError(t, err)
		require.NotEqual(t, before, after)
		require.Empty(t, base.Caveats())
		require.True(t, cred.RequireTransportSecurity())
	})
}
