package tapsdk

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	assetpolicy "github.com/lightninglabs/loop/internal/assetpolicy"
	"github.com/lightninglabs/loop/internal/assetproof"
	"github.com/lightninglabs/loop/swapkit"
	sdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/taproot-assets/commitment"
	"github.com/lightninglabs/taproot-assets/proof"
	"github.com/lightninglabs/taproot-assets/tappsbt"
)

// LastProof decodes the final transition in a native asset proof file.
func LastProof(raw []byte) (*proof.Proof, error) {
	if err := assetpolicy.CheckProofFileSize(raw); err != nil {
		return nil, err
	}
	file, err := proof.DecodeFile(raw)
	if err != nil {
		return nil, err
	}
	p, err := file.LastProof()
	if err != nil {
		return nil, err
	}
	if err := p.Asset.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

func isolatedRoots(p *proof.Proof) (sdk.Hash, sdk.Hash, error) {
	if p == nil || p.InclusionProof.CommitmentProof == nil ||
		p.InclusionProof.InternalKey == nil {

		return sdk.Hash{}, sdk.Hash{}, swapkit.ErrInvalid
	}
	tc, err := assetproof.VerifyCompleteAnchor(p)
	if err != nil {
		return sdk.Hash{}, sdk.Hash{}, err
	}
	return commitmentRoots(p, tc)
}

func proofRoots(p *proof.Proof) (sdk.Hash, sdk.Hash, error) {
	if p == nil {
		return sdk.Hash{}, sdk.Hash{}, swapkit.ErrInvalid
	}
	tc, err := p.VerifyProofs()
	if err != nil {
		return sdk.Hash{}, sdk.Hash{}, err
	}
	return commitmentRoots(p, tc)
}

func commitmentRoots(
	p *proof.Proof,
	tc *commitment.TapCommitment,
) (sdk.Hash, sdk.Hash, error) {

	_, sibling, err := commitment.MaybeEncodeTapscriptPreimage(
		p.InclusionProof.CommitmentProof.TapSiblingPreimage)
	if err != nil {
		return sdk.Hash{}, sdk.Hash{}, err
	}
	root, assets := tc.TapscriptRoot(sibling), tc.TapscriptRoot(nil)
	script, err := txscript.PayToTaprootScript(
		txscript.ComputeTaprootOutputKey(
			p.InclusionProof.InternalKey,
			root[:],
		),
	)
	index := p.OutPoint().Index
	if err != nil || index >= uint32(len(p.AnchorTx.TxOut)) ||
		!bytes.Equal(script, p.AnchorTx.TxOut[index].PkScript) {

		return sdk.Hash{}, sdk.Hash{}, swapkit.ErrInvalid
	}
	return sdk.Hash(assets), sdk.Hash(root), nil
}

// checkConfirmation requires current-chain inclusion and optional spendability.
func checkConfirmation(ctx context.Context, chain Chain,
	minConfs uint32, p *proof.Proof,
	unspent bool) error {

	if chain == nil || p == nil || minConfs == 0 || p.BlockHeight == 0 ||
		p.OutPoint().Index >= uint32(len(p.AnchorTx.TxOut)) {

		return swapkit.ErrInvalid
	}
	tip, err := chain.Height(ctx)
	if err != nil {
		return err
	}
	if tip < p.BlockHeight || tip-p.BlockHeight+1 < minConfs {
		return swapkit.ErrPending
	}
	hash, err := chain.BlockHash(ctx, p.BlockHeight)
	if err != nil {
		return err
	}
	if hash != p.BlockHeader.BlockHash() {
		return swapkit.ErrPending
	}
	if len(p.TxMerkleProof.Nodes) != len(p.TxMerkleProof.Bits) ||
		!p.TxMerkleProof.Verify(&p.AnchorTx, p.BlockHeader.MerkleRoot) {

		return swapkit.ErrInvalid
	}
	if unspent {
		available, err := chain.Unspent(ctx, p.OutPoint())
		if err != nil {
			return err
		}
		if !available {
			return swapkit.ErrPending
		}
	}
	return nil
}

// DecodePSBT reads the native Bitcoin PSBT carried by an SDK transfer.
func DecodePSBT(raw []byte) (*psbt.Packet, error) {
	return psbt.NewFromRawBytes(bytes.NewReader(raw), false)
}

// EncodePSBT serializes a native Bitcoin PSBT.
func EncodePSBT(p *psbt.Packet) ([]byte, error) {
	var b bytes.Buffer
	err := p.Serialize(&b)
	return b.Bytes(), err
}

// MaxPackageBytes bounds native JSON package decoding, including base64 proof
// files and PSBTs. The encoded package must fit before signing and on recovery.
const MaxPackageBytes = 2 * assetpolicy.MaxProvenanceBytes

// DecodePackage bounds decoding and checks native integrity and signing policy.
func DecodePackage(raw []byte) (*sdk.CustomAnchorTransferPackage, error) {
	// SDK v1 envelope pieces are magic, schema version and payload length.
	const headerSize = len("TAPCAPKG") + 2 + 4
	if len(raw) <= headerSize || len(raw) > MaxPackageBytes {
		return nil, swapkit.ErrInvalid
	}
	var peer struct {
		Active  [][]byte `json:"active_virtual_psbts"`
		Passive [][]byte `json:"passive_virtual_psbts"`
	}
	if err := json.Unmarshal(raw[headerSize:], &peer); err != nil {
		return nil, swapkit.ErrInvalid
	}

	if !validPacketVersions(peer.Active) ||
		!validPacketVersions(peer.Passive) {

		return nil, swapkit.ErrInvalid
	}

	var pkg sdk.CustomAnchorTransferPackage
	if err := pkg.UnmarshalBinary(raw); err != nil {
		return nil, err
	}
	if err := CheckSigningPolicy(&pkg); err != nil {
		return nil, err
	}
	return &pkg, nil
}

// validPacketVersions checks the encoded version before SDK decoding.
// TODO: Remove this check once the pinned Taproot Assets decoder enforces
// a one-byte virtual packet version.
func validPacketVersions(packets [][]byte) bool {
	key := tappsbt.PsbtKeyTypeGlobalTapPsbtVersion
	for _, raw := range packets {
		packet, err := DecodePSBT(raw)
		if err != nil {
			return false
		}
		for _, field := range packet.Unknowns {
			if bytes.HasPrefix(field.Key, key) && len(field.Value) != 1 {
				return false
			}
		}
	}
	return true
}

// DecodeFinalPackage also verifies the complete Bitcoin witness.
func DecodeFinalPackage(raw []byte) (*sdk.CustomAnchorTransferPackage, error) {
	pkg, err := DecodePackage(raw)
	if err != nil {
		return nil, err
	}
	return pkg.WithFinalAnchorPSBT(pkg.AnchorPsbt)
}

// BindFinalPackage accepts only the approved transfer's finalized witness.
// The SDK committed digest binds transaction metadata and signing policy.
func BindFinalPackage(approved *sdk.CustomAnchorTransferPackage,
	raw []byte) (*sdk.CustomAnchorTransferPackage, error) {

	if err := CheckSigningPolicy(approved); err != nil {
		return nil, err
	}
	proposed, err := DecodePackage(raw)
	if err != nil {
		return nil, err
	}
	if proposed.CommittedPackageDigest !=
		approved.CommittedPackageDigest {

		return nil, swapkit.ErrInvalid
	}
	return approved.WithFinalAnchorPSBT(proposed.AnchorPsbt)
}

// importProof restores lineage missing from tapd's exact-output proof archive.
func importProof(ctx context.Context, wallet *sdk.Wallet, raw []byte) error {
	p, err := LastProof(raw)
	if err != nil {
		return err
	}
	key, err := sdk.ParsePubKey(
		p.Asset.ScriptKey.PubKey.SerializeCompressed(),
	)
	if err != nil {
		return err
	}
	point := sdk.Outpoint{Txid: sdk.Hash(p.OutPoint().Hash),
		Index: p.OutPoint().Index}
	file, err := wallet.ExportProofFile(ctx,
		sdk.AssetRefFromAssetID(sdk.AssetID(p.Asset.ID())), key, &point)
	if err == nil && file != nil {
		existing, err := LastProof(file.RawProofFile)
		if err != nil {
			return err
		}
		if existing.OutPoint() != p.OutPoint() ||
			existing.Asset.ID() != p.Asset.ID() ||
			existing.Asset.Amount != p.Asset.Amount ||
			!existing.Asset.ScriptKey.PubKey.IsEqual(
				p.Asset.ScriptKey.PubKey,
			) {

			return swapkit.ErrInvalid
		}
		return nil
	}
	_, err = wallet.ImportProofFile(ctx,
		&sdk.ProofFile{RawProofFile: raw})
	return err
}

// declareOPTrue registers the exact public asset script tree with tapd.
func declareOPTrue(ctx context.Context, wallet *sdk.Wallet,
	scriptKey sdk.PubKey,
	witness [][]byte) error {

	if len(witness) != 2 ||
		!bytes.Equal(witness[0], []byte{txscript.OP_TRUE}) {

		return swapkit.ErrInvalid
	}
	control, err := txscript.ParseControlBlock(witness[1])
	if err != nil {
		return err
	}
	internal, err := sdk.ParsePubKey(
		control.InternalKey.SerializeCompressed(),
	)
	if err != nil {
		return err
	}
	_, err = wallet.Client().
		DeclareScriptKey(ctx, &sdk.DeclareScriptKeyRequest{
			ScriptKey: sdk.ScriptKey{PubKey: scriptKey,
				KeyDesc: sdk.KeyDescriptor{
					RawKeyBytes: internal,
				},
				TapTweak: control.RootHash(witness[0])},
		})
	return err
}

// SDKPoint converts a native SDK outpoint to the Bitcoin wire type.
func SDKPoint(p sdk.Outpoint) wire.OutPoint {
	return wire.OutPoint{Hash: chainhash.Hash(p.Txid), Index: p.Index}
}

// checkAsset checks negotiated native quantity and group membership.
func checkAsset(p *proof.Proof, group [33]byte, amount uint64) error {
	if p == nil || p.Asset.GroupKey == nil || p.Asset.Amount != amount ||
		p.Asset.LockTime != 0 || p.Asset.RelativeLockTime != 0 ||
		!sameGroupKeys(
			p.Asset.GroupKey.GroupPubKey.SerializeCompressed(),
			group[:],
		) {

		return swapkit.ErrInvalid
	}
	return nil
}

// inspectProof checks Loop policy and the current chain before SDK Build.
// SDK Build is responsible for generic proof verification on building paths.
func inspectProof(ctx context.Context, chain Chain, minConfs uint32, raw []byte,
	group [33]byte, amount uint64, unspent bool) (*proof.Proof, error) {

	p, err := inspectAsset(raw, group, amount)
	if err != nil {
		return nil, err
	}
	if err := checkConfirmation(ctx, chain, minConfs, p, unspent); err != nil {
		return nil, err
	}
	return p, nil
}

// inspectAsset checks Loop's asset policy and isolated anchor of a proof
// without reading the chain. A failure is a property of the proof itself.
func inspectAsset(raw []byte, group [33]byte, amount uint64) (*proof.Proof,
	error) {

	p, err := LastProof(raw)
	if err != nil {
		return nil, err
	}
	if err := checkAsset(p, group, amount); err != nil {
		return nil, err
	}
	if _, _, err := isolatedRoots(p); err != nil {
		return nil, err
	}
	return p, nil
}
