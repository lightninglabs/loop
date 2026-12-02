package tapsdk

import (
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightninglabs/loop/swapkit"
	sdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/taproot-assets/proof"
	"github.com/stretchr/testify/require"
)

type fundingSDK struct {
	*bindingSDK

	rows    []*sdk.AssetRecord
	proofs  map[sdk.Outpoint][]byte
	exports []sdk.Outpoint

	// exportErrs fails the export of single outputs.
	exportErrs map[sdk.Outpoint]error

	// infoErr fails every node information lookup after the first infoOK
	// ones, of which infos counts all.
	infoErr error
	infoOK  int
	infos   int
}

func (s *fundingSDK) GetInfo(ctx context.Context) (*sdk.Info, error) {
	s.infos++
	if s.infoErr != nil && s.infos > s.infoOK {
		return nil, s.infoErr
	}
	return s.bindingSDK.GetInfo(ctx)
}

func (s *fundingSDK) ListAssetRecords(context.Context,
	*sdk.ListAssetsRequest) ([]*sdk.AssetRecord, error) {

	return s.rows, nil
}

func (s *fundingSDK) ExportProof(_ context.Context, _ sdk.AssetRef,
	_ sdk.PubKey, point *sdk.Outpoint) (*sdk.ProofFile, error) {

	if point == nil {
		return nil, proof.ErrMultipleProofs
	}
	s.exports = append(s.exports, *point)
	if err := s.exportErrs[*point]; err != nil {
		return nil, err
	}
	return &sdk.ProofFile{RawProofFile: s.proofs[*point]}, nil
}

type fundingChain struct {
	*bindingChain

	spent      wire.OutPoint
	heightErr  error
	unspentErr error
}

func (c *fundingChain) Height(ctx context.Context) (uint32, error) {
	if c.heightErr != nil {
		return 0, c.heightErr
	}
	return c.bindingChain.Height(ctx)
}

func (c *fundingChain) Unspent(_ context.Context,
	point wire.OutPoint) (bool, error) {

	if c.unspentErr != nil {
		return false, c.unspentErr
	}
	return point != c.spent, nil
}

func TestFundingUsesExactOutpointWithReusedScriptKey(t *testing.T) {
	first := bindingProof(t, bindingGenesis(), bindingKey(2).PubKey(),
		bindingKey(3).PubKey(), nil, bindingGenesis().FirstPrevOut,
		100, false)
	second := bindingProof(t, bindingGenesis(), bindingKey(2).PubKey(),
		bindingKey(3).PubKey(), nil,
		wire.OutPoint{Hash: chainhash.Hash{12}}, 101, false)
	client := &fundingSDK{bindingSDK: &bindingSDK{valid: true},
		proofs: make(map[sdk.Outpoint][]byte)}
	for _, p := range []*proof.Proof{first, second} {
		point := sdk.Outpoint{Txid: sdk.Hash(p.OutPoint().Hash),
			Index: p.OutPoint().Index}
		client.rows = append(client.rows, &sdk.AssetRecord{
			Amount: 1000, AnchorOutpoint: &point,
			Genesis: sdk.IssuanceGenesis{
				IssuanceID: sdk.AssetID(p.Asset.ID()),
			},
			ScriptKey: sdk.ScriptKey{PubKey: bindingPub(2)},
		})
		client.proofs[point] = bindingRaw(t, p)
	}
	chain := &fundingChain{spent: first.OutPoint(),
		bindingChain: &bindingChain{tip: 102,
			blocks: map[uint32]*wire.MsgBlock{
				100: bindingBlock(first),
				101: bindingBlock(second),
			}}}
	r := &proofNode{client: client, chain: chain, minConfs: 1}
	request := swapkit.CreateDepositRequest{
		GroupKey: bindingPub(11), Amount: 1000,
	}
	raw, err := FundingProof(
		t.Context(),
		r.wallet(),
		r.chain,
		r.minConfs,
		request,
	)
	require.NoError(t, err)
	require.Equal(t, bindingRaw(t, second), raw)
	require.Len(t, client.exports, 2)
	require.Equal(t, *client.rows[0].AnchorOutpoint, client.exports[0])
	require.Equal(t, *client.rows[1].AnchorOutpoint, client.exports[1])

	// Even a valid same-group proof cannot replace the selected output.
	client.rows = client.rows[1:]
	client.proofs[*client.rows[0].AnchorOutpoint] = bindingRaw(t, first)
	chain.spent = wire.OutPoint{}
	_, err = FundingProof(
		t.Context(),
		r.wallet(),
		r.chain,
		r.minConfs,
		request,
	)
	require.ErrorIs(t, err, swapkit.ErrInvalid)

	client.rows[0].AnchorOutpoint = nil
	client.exports = nil
	_, err = FundingProof(
		t.Context(),
		r.wallet(),
		r.chain,
		r.minConfs,
		request,
	)
	require.ErrorIs(t, err, swapkit.ErrInvalid)
	require.Empty(t, client.exports)
}

// TestFundingProofReportsChainState checks that an exact wallet output which
// only waits on the chain is reported as retryable, not as an invalid request.
func TestFundingProofReportsChainState(t *testing.T) {
	first := bindingProof(t, bindingGenesis(), bindingKey(2).PubKey(),
		bindingKey(3).PubKey(), nil, bindingGenesis().FirstPrevOut,
		100, false)
	second := bindingProof(t, bindingGenesis(), bindingKey(2).PubKey(),
		bindingKey(3).PubKey(), nil,
		wire.OutPoint{Hash: chainhash.Hash{12}}, 101, false)
	row := func(p *proof.Proof) (*sdk.AssetRecord, sdk.Outpoint) {
		point := sdk.Outpoint{Txid: sdk.Hash(p.OutPoint().Hash),
			Index: p.OutPoint().Index}
		return &sdk.AssetRecord{
			Amount: 1000, AnchorOutpoint: &point,
			Genesis: sdk.IssuanceGenesis{
				IssuanceID: sdk.AssetID(p.Asset.ID()),
			},
			ScriptKey: sdk.ScriptKey{PubKey: bindingPub(2)},
		}, point
	}
	firstRow, firstPoint := row(first)
	secondRow, secondPoint := row(second)
	client := &fundingSDK{bindingSDK: &bindingSDK{valid: true},
		rows: []*sdk.AssetRecord{secondRow},
		proofs: map[sdk.Outpoint][]byte{
			firstPoint:  bindingRaw(t, first),
			secondPoint: bindingRaw(t, second),
		}}
	chain := &fundingChain{bindingChain: &bindingChain{tip: 101,
		blocks: map[uint32]*wire.MsgBlock{
			100: bindingBlock(first),
			101: bindingBlock(second),
		}}}
	r := &proofNode{client: client, chain: chain}
	request := swapkit.CreateDepositRequest{
		GroupKey: bindingPub(11), Amount: 1000,
	}
	funding := func(minConfs uint32) ([]byte, error) {
		return FundingProof(
			t.Context(), r.wallet(), r.chain, minConfs, request,
		)
	}

	// The only candidate has one of three required confirmations.
	_, err := funding(3)
	require.ErrorIs(t, err, swapkit.ErrPending)
	require.NotErrorIs(t, err, swapkit.ErrInvalid)

	// A chain backend failure is reported as such.
	chain.heightErr = errors.New("chain backend unavailable")
	_, err = funding(1)
	require.ErrorIs(t, err, chain.heightErr)
	chain.heightErr = nil
	chain.unspentErr = errors.New("mempool lookup unavailable")
	_, err = funding(1)
	require.ErrorIs(t, err, chain.unspentErr)
	chain.unspentErr = nil

	// A spent output can never fund the deposit and stays invalid.
	chain.spent = second.OutPoint()
	_, err = funding(1)
	require.ErrorIs(t, err, swapkit.ErrInvalid)
	chain.spent = wire.OutPoint{}

	// A waiting candidate does not hide another one that is ready.
	client.rows = []*sdk.AssetRecord{secondRow, firstRow}
	raw, err := funding(2)
	require.NoError(t, err)
	require.Equal(t, bindingRaw(t, first), raw)

	// The waiting candidate is selected once it has confirmed.
	client.rows = []*sdk.AssetRecord{secondRow}
	chain.tip = 103
	raw, err = funding(3)
	require.NoError(t, err)
	require.Equal(t, bindingRaw(t, second), raw)
}

// TestFundingProofReportsFailedExport checks that a failure to read an exact
// wallet output is reported as it is. Only a wallet that was read completely
// and holds no matching unspent output makes the request invalid.
func TestFundingProofReportsFailedExport(t *testing.T) {
	first := bindingProof(t, bindingGenesis(), bindingKey(2).PubKey(),
		bindingKey(3).PubKey(), nil, bindingGenesis().FirstPrevOut,
		100, false)
	second := bindingProof(t, bindingGenesis(), bindingKey(2).PubKey(),
		bindingKey(3).PubKey(), nil,
		wire.OutPoint{Hash: chainhash.Hash{12}}, 101, false)
	client := &fundingSDK{bindingSDK: &bindingSDK{valid: true},
		proofs: make(map[sdk.Outpoint][]byte)}
	var points []sdk.Outpoint
	for _, p := range []*proof.Proof{first, second} {
		point := sdk.Outpoint{Txid: sdk.Hash(p.OutPoint().Hash),
			Index: p.OutPoint().Index}
		points = append(points, point)
		client.rows = append(client.rows, &sdk.AssetRecord{
			Amount: 1000, AnchorOutpoint: &point,
			Genesis: sdk.IssuanceGenesis{
				IssuanceID: sdk.AssetID(p.Asset.ID()),
			},
			ScriptKey: sdk.ScriptKey{PubKey: bindingPub(2)},
		})
		client.proofs[point] = bindingRaw(t, p)
	}
	rows := client.rows
	chain := &fundingChain{bindingChain: &bindingChain{tip: 102,
		blocks: map[uint32]*wire.MsgBlock{
			100: bindingBlock(first),
			101: bindingBlock(second),
		}}}
	r := &proofNode{client: client, chain: chain, minConfs: 1}
	request := swapkit.CreateDepositRequest{
		GroupKey: bindingPub(11), Amount: 1000,
	}
	funding := func() ([]byte, error) {
		return FundingProof(
			t.Context(), r.wallet(), r.chain, r.minConfs, request,
		)
	}

	// The wallet lost its reply for the only matching output. The request
	// is not invalid, and the unchanged retry returns the proof.
	lost := errors.New("proof export reply lost")
	client.rows = rows[:1]
	client.exportErrs = map[sdk.Outpoint]error{points[0]: lost}
	_, err := funding()
	require.ErrorIs(t, err, lost)
	require.NotErrorIs(t, err, swapkit.ErrInvalid)
	client.exportErrs = nil
	raw, err := funding()
	require.NoError(t, err)
	require.Equal(t, bindingRaw(t, first), raw)

	// A failed export does not hide another output that is ready.
	client.rows = rows
	client.exportErrs = map[sdk.Outpoint]error{points[0]: lost}
	raw, err = funding()
	require.NoError(t, err)
	require.Equal(t, bindingRaw(t, second), raw)

	// It is reported when the other output can never fund the deposit.
	chain.spent = second.OutPoint()
	_, err = funding()
	require.ErrorIs(t, err, lost)
	chain.spent = wire.OutPoint{}
	client.exportErrs = nil

	// A node that fails after the version check says nothing about the
	// wallet's outputs either. No proof is exported for it.
	client.rows = rows[:1]
	client.infoErr = errors.New("node information unavailable")
	client.infoOK, client.infos, client.exports = 1, 0, nil
	_, err = funding()
	require.ErrorIs(t, err, client.infoErr)
	require.NotErrorIs(t, err, swapkit.ErrInvalid)
	require.Empty(t, client.exports)
	client.infoErr = nil

	// A wallet that was read completely and holds nothing that matches
	// still makes the request invalid.
	client.rows = nil
	_, err = funding()
	require.ErrorIs(t, err, swapkit.ErrInvalid)
	client.rows = rows[:1]
	client.rows[0].Amount++
	_, err = funding()
	require.ErrorIs(t, err, swapkit.ErrInvalid)
}
