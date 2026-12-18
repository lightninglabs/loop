package reservation

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/lightninglabs/loop/swapkit"
	"github.com/lightninglabs/loop/swapkit/tapsdk"
	"github.com/lightninglabs/taproot-assets/asset"
	"github.com/lightninglabs/taproot-assets/taprpc"
	"github.com/lightninglabs/taproot-assets/taprpc/universerpc"
	"google.golang.org/grpc"
)

// ProofClient verifies proofs and records verified issuance metadata in the
// client's local tapd. Recording issuance does not import spendable assets.
type ProofClient interface {
	ProofVerifier
	tapsdk.IssuanceProofClient
	QueryAssetRoots(context.Context, *universerpc.AssetRootQuery,
		...grpc.CallOption) (*universerpc.QueryRootResponse, error)
}

// CheckIssuance requires a locally verified issuance before approval.
func (w *WalletVerifier) CheckIssuance(ctx context.Context, id [32]byte) error {
	known, err := w.hasIssuance(ctx, id)
	if err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("%w: sync issuance %x with local tapd before buying",
			ErrInvalidReservation, id)
	}
	return nil
}

// Tapd resolves an exact reissuance to its group root using the local group
// witness for that asset ID. Unknown assets produce an empty issuance root.
func (w *WalletVerifier) hasIssuance(ctx context.Context, id [32]byte) (bool, error) {
	const issuance = universerpc.ProofType_PROOF_TYPE_ISSUANCE
	roots, err := w.Tap.QueryAssetRoots(ctx, &universerpc.AssetRootQuery{
		Id: &universerpc.ID{
			Id:        &universerpc.ID_AssetId{AssetId: id[:]},
			ProofType: issuance,
		},
	})
	if err != nil {
		return false, err
	}
	root := roots.GetIssuanceRoot()
	key := root.GetId()
	if key == nil {
		return false, nil
	}
	if root.GetMssmtRoot() == nil || key.GetProofType() != issuance ||
		(!bytes.Equal(key.GetAssetId(), id[:]) && len(key.GetGroupKey()) != 32) {

		return false, fmt.Errorf("tapd returned an invalid issuance root for %x", id)
	}
	return true, nil
}

// Prefer native verification for known issuances. A cold group quote or a
// delivery already paid for by an older client can still register its genesis
// when the operator permits issuance inserts.
func (w *WalletVerifier) issuanceVerifier(ctx context.Context,
	ids ...asset.ID) (ProofVerifier, error) {

	for _, id := range ids {
		known, err := w.hasIssuance(ctx, id)
		if err != nil {
			return nil, err
		}
		if !known {
			return NewTapProofVerifier(w.Tap), nil
		}
	}
	return w.Tap, nil
}

type tapProofVerifier struct{ ProofClient }

// NewTapProofVerifier wraps the local tapd client to register a missing
// issuance before verifying the full proof history.
func NewTapProofVerifier(tap ProofClient) ProofVerifier {
	return tapProofVerifier{tap}
}

// VerifyProof supplies issuance metadata before full verification. Tapd
// needs that metadata to return a decoded transfer proof, including on
// a BTC-only client that has never received this asset. InsertProof verifies
// the issuance against tapd's chain view and safely repeats after a restart.
func (v tapProofVerifier) VerifyProof(ctx context.Context, req *taprpc.ProofFile,
	opts ...grpc.CallOption) (*taprpc.VerifyProofResponse, error) {

	if req == nil || len(req.RawProofFile) == 0 ||
		len(req.RawProofFile) > maxReservationProofSize {

		return nil, ErrInvalidReservation
	}
	result, err := tapsdk.VerifyProofWithIssuance(ctx, v.ProofClient, req, opts...)
	if errors.Is(err, swapkit.ErrInvalid) {
		return nil, ErrInvalidReservation
	}
	return result, err
}
