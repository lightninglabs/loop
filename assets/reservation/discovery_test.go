package reservation

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightninglabs/loop/swapserverrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type discoveryServer struct {
	swapserverrpc.AssetReservationServiceClient
	offers []*swapserverrpc.ReservationAsset
	calls  int
}

func (s *discoveryServer) DiscoverAssets(context.Context,
	*swapserverrpc.DiscoverAssetsRequest, ...grpc.CallOption) (
	*swapserverrpc.DiscoverAssetsResponse, error) {

	s.calls++
	return &swapserverrpc.DiscoverAssetsResponse{Assets: s.offers}, nil
}

func TestDiscoverAssets(t *testing.T) {
	id := [32]byte{1}
	_, key := btcec.PrivKeyFromBytes([]byte{2})
	group := key.SerializeCompressed()
	server := &discoveryServer{offers: []*swapserverrpc.ReservationAsset{
		{Name: "exact", AssetId: id[:]},
		{Name: "group", GroupKey: group},
	}}
	m := &Manager{cfg: ManagerConfig{
		FSM: &Config{Server: server}, CallTimeout: time.Second,
	}}

	offers, err := m.DiscoverAssets(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, server.calls)
	require.Len(t, offers, 2)
	require.Equal(t, "exact", offers[0].Name)
	require.Equal(t, id[:], offers[0].AssetId)
	require.Equal(t, group, offers[1].GroupKey)

	// Never pass malformed or ambiguous selectors on to the user.
	server.offers[1].AssetId = id[:]
	offers, err = m.DiscoverAssets(t.Context())
	require.Error(t, err)
	require.Nil(t, offers)
}
