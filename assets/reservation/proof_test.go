package reservation

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	assetpolicy "github.com/lightninglabs/loop/internal/assetpolicy"
	"github.com/lightninglabs/taproot-assets/address"
	"github.com/lightninglabs/taproot-assets/asset"
	"github.com/lightninglabs/taproot-assets/commitment"
	"github.com/lightninglabs/taproot-assets/proof"
	"github.com/lightninglabs/taproot-assets/taprpc"
	"github.com/lightninglabs/taproot-assets/taprpc/universerpc"
	"github.com/lightninglabs/taproot-assets/tapscript"
	"github.com/lightningnetwork/lnd/input"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type reservationProofVerifier struct {
	decoded *taprpc.DecodedProof
	valid   bool
	err     error
	version string
}

const issuanceCall = "issuance"

func (v reservationProofVerifier) GetInfo(context.Context,
	*taprpc.GetInfoRequest, ...grpc.CallOption) (
	*taprpc.GetInfoResponse, error) {

	return &taprpc.GetInfoResponse{Version: v.version}, nil
}

type issuanceProofClient struct {
	ProofClient

	request   *universerpc.AssetProof
	calls     []string
	insertErr error
	valid     bool
}

func (v *issuanceProofClient) InsertProof(_ context.Context,
	req *universerpc.AssetProof, _ ...grpc.CallOption) (
	*universerpc.AssetProofResponse, error) {

	v.calls = append(v.calls, issuanceCall)
	v.request = req
	return &universerpc.AssetProofResponse{}, v.insertErr
}

func (v *issuanceProofClient) VerifyProof(
	_ context.Context,
	file *taprpc.ProofFile,
	_ ...grpc.CallOption,
) (*taprpc.VerifyProofResponse, error) {

	v.calls = append(v.calls, "history")
	return &taprpc.VerifyProofResponse{
		Valid: v.valid, DecodedProof: decodedTestProof(file),
	}, nil
}

func (v *issuanceProofClient) GetInfo(context.Context,
	*taprpc.GetInfoRequest, ...grpc.CallOption) (
	*taprpc.GetInfoResponse, error) {

	return &taprpc.GetInfoResponse{Version: testTapdVersion}, nil
}

func (v reservationProofVerifier) VerifyProof(
	_ context.Context,
	file *taprpc.ProofFile,
	_ ...grpc.CallOption,
) (*taprpc.VerifyProofResponse, error) {

	decoded := v.decoded
	if decoded == nil {
		decoded = decodedTestProof(file)
	}
	return &taprpc.VerifyProofResponse{
		Valid: v.valid, DecodedProof: decoded,
	}, v.err
}

func decodedTestProof(file *taprpc.ProofFile) *taprpc.DecodedProof {
	f, err := proof.DecodeFile(file.RawProofFile)
	if err != nil {
		return nil
	}
	p, err := f.LastProof()
	if err != nil {
		return nil
	}
	id := p.Asset.ID()
	return &taprpc.DecodedProof{Asset: &taprpc.Asset{
		AssetGenesis: &taprpc.GenesisInfo{AssetId: id[:]}, Amount: p.Asset.Amount,
		ScriptKey:   p.Asset.ScriptKey.PubKey.SerializeCompressed(),
		ChainAnchor: &taprpc.AnchorInfo{AnchorOutpoint: p.OutPoint().String()},
	}}
}

func TestReservationProofBinding(t *testing.T) {
	_, server := btcec.PrivKeyFromBytes([]byte{1})
	_, client := btcec.PrivKeyFromBytes([]byte{2})
	genesis := asset.Genesis{
		FirstPrevOut: wire.OutPoint{
			Index: 4,
		},
		Tag:  "reservation proof",
		Type: asset.Normal,
	}
	kit, err := NewKit(server, client,
		genesis.ID(), 1440, &address.RegressionNetTap)
	require.NoError(t, err)
	opTrue, err := kit.TapScriptKey()
	require.NoError(t, err)
	a, err := asset.New(genesis, 100, 0, 0,
		opTrue, nil,
		asset.WithAssetVersion(asset.V1))
	require.NoError(t, err)
	version := commitment.TapCommitmentV2
	root, err := commitment.FromAssets(&version, a)
	require.NoError(t, err)
	_, inclusion, err := root.Proof(a.TapCommitmentKey(), a.AssetCommitmentKey())
	require.NoError(t, err)
	key, err := input.MuSig2CombineKeys(input.MuSig2Version100RC2,
		[]*btcec.PublicKey{server, client}, true, &input.MuSig2Tweaks{})
	require.NoError(t, err)
	timeout, err := kit.GenTimeoutPathScript()
	require.NoError(t, err)
	sibling, err := commitment.NewPreimageFromLeaf(
		txscript.NewBaseTapLeaf(timeout),
	)
	require.NoError(t, err)
	siblingHash, err := sibling.TapHash()
	require.NoError(t, err)
	script, err := tapscript.PayToAddrScript(*key.PreTweakedKey,
		siblingHash, *root)
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&genesis.FirstPrevOut, nil, nil))
	tx.AddTxOut(wire.NewTxOut(330, []byte{txscript.OP_TRUE}))
	tx.AddTxOut(wire.NewTxOut(2000, script))
	p := proof.Proof{
		AnchorTx:    *tx,
		Asset:       *a,
		BlockHeight: 100,
		InclusionProof: proof.TaprootProof{
			OutputIndex: 1,
			InternalKey: key.PreTweakedKey,
			CommitmentProof: &proof.CommitmentProof{
				Proof:              *inclusion,
				TapSiblingPreimage: sibling,
			},
		},
	}
	file, err := proof.NewFile(proof.V0, p)
	require.NoError(t, err)
	var raw bytes.Buffer
	require.NoError(t, file.Encode(&raw))
	verifier := reservationProofVerifier{
		valid: true, version: testTapdVersion,
	}
	got, err := VerifyReservationProof(
		t.Context(), verifier, kit, raw.Bytes(),
		p.OutPoint(), 100)
	require.NoError(t, err)
	require.Equal(t, p.OutPoint(), got.OutPoint())
	_, err = VerifyReservationProof(t.Context(), verifier, kit, raw.Bytes(),
		p.OutPoint(), 99)
	require.ErrorIs(t, err, ErrInvalidReservation)
	wrong := p.OutPoint()
	wrong.Index = 0
	_, err = VerifyReservationProof(
		t.Context(), verifier, kit, raw.Bytes(), wrong, 100)
	require.ErrorIs(t, err, ErrInvalidReservation)
	t.Run("verified summary for another output", func(t *testing.T) {
		other := verifier
		other.decoded = decodedTestProof(&taprpc.ProofFile{RawProofFile: raw.Bytes()})
		other.decoded.Asset.ChainAnchor.AnchorOutpoint = wrong.String()
		_, err := VerifyReservationProof(t.Context(), other, kit, raw.Bytes(),
			p.OutPoint(), 100)
		require.ErrorIs(t, err, ErrInvalidReservation)
	})
	verifier.valid = false
	_, err = VerifyReservationProof(
		t.Context(), verifier, kit, raw.Bytes(), p.OutPoint(), 100)
	require.ErrorIs(t, err, ErrInvalidReservation)
	verifier.err = errors.New("node unavailable")
	_, err = VerifyReservationProof(
		t.Context(), verifier, kit, raw.Bytes(), p.OutPoint(), 100)
	require.ErrorIs(t, err, verifier.err)
	require.NotErrorIs(t, err, ErrInvalidReservation)
	verifier.version = "v0.8.8"
	_, err = VerifyReservationProof(
		t.Context(), verifier, kit, raw.Bytes(), p.OutPoint(), 100)
	require.ErrorIs(t, err, assetpolicy.ErrTapdVersionUnsupported)
	verifier.version = testTapdVersion

	for _, nested := range []bool{false, true} {
		name := "outer ownership challenge"
		if nested {
			name = "nested ownership challenge"
		}
		t.Run(name, func(t *testing.T) {
			challenged := p
			challenged.ChallengeWitness = wire.TxWitness{[]byte{1}}
			outer := challenged
			if nested {
				input, err := proof.NewFile(proof.V0, challenged)
				require.NoError(t, err)
				outer = p
				outer.AdditionalInputs = []proof.File{*input}
			}
			file, err := proof.NewFile(proof.V0, outer)
			require.NoError(t, err)
			var encoded bytes.Buffer
			require.NoError(t, file.Encode(&encoded))
			node := &issuanceProofClient{valid: true}
			_, err = VerifyReservationProof(
				t.Context(),
				NewTapProofVerifier(node),
				kit,
				encoded.Bytes(),
				p.OutPoint(),
				100,
			)
			require.ErrorIs(t, err, ErrInvalidReservation)
			require.Empty(t, node.calls)
		})
	}

	t.Run("issuance before full history", func(t *testing.T) {
		node := &issuanceProofClient{
			valid: true,
		}
		v := NewTapProofVerifier(node)
		_, err := VerifyReservationProof(
			t.Context(), v, kit, raw.Bytes(),
			p.OutPoint(), 100)
		require.NoError(t, err)
		require.Equal(t, []string{issuanceCall, "history"}, node.calls)
		id := genesis.ID()
		require.Equal(t, id[:], node.request.Key.Id.GetAssetId())
		require.Equal(t, universerpc.ProofType_PROOF_TYPE_ISSUANCE,
			node.request.Key.Id.ProofType)
		require.Equal(t, p.OutPoint().String(),
			node.request.Key.LeafKey.GetOpStr())
		encoded, err := file.RawProofAt(0)
		require.NoError(t, err)
		require.Equal(t, encoded, node.request.AssetLeaf.Proof)

		// Recovery repeats the verified metadata insert, not a wallet
		// import. Full history must still pass on every invocation.
		node.calls = nil
		node.valid = false
		_, err = VerifyReservationProof(
			t.Context(), v, kit, raw.Bytes(),
			p.OutPoint(), 100)
		require.ErrorIs(t, err, ErrInvalidReservation)
		require.Equal(t, []string{issuanceCall, "history"}, node.calls)

		node.calls = nil
		node.insertErr = errors.New("issuance rejected")
		_, err = VerifyReservationProof(
			t.Context(), v, kit, raw.Bytes(),
			p.OutPoint(), 100)
		require.ErrorIs(t, err, node.insertErr)
		require.Equal(t, []string{issuanceCall}, node.calls)

		node.calls = nil
		_, err = VerifyReservationProof(
			t.Context(), v, kit, raw.Bytes(),
			p.OutPoint(), 99)
		require.ErrorIs(t, err, ErrInvalidReservation)
		require.Empty(t, node.calls)
	})
}
