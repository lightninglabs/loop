package tapsdk

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/loop/swapkit"
	sdk "github.com/lightninglabs/tap-sdk"
	"github.com/stretchr/testify/require"
)

// archivedFallbackSDK archives the exact output proof of a fallback and counts
// the script key declarations it receives.
type archivedFallbackSDK struct {
	*observedRecoverySDK

	output sdk.Outpoint
	file   *sdk.ProofFile

	declarations int
	declareErr   error
}

// DeclareScriptKey records the wallet write and returns the injected failure.
func (s *archivedFallbackSDK) DeclareScriptKey(ctx context.Context,
	request *sdk.DeclareScriptKeyRequest) (*sdk.ScriptKey, error) {

	s.declarations++
	if s.declareErr != nil {
		return nil, s.declareErr
	}

	return s.observedRecoverySDK.DeclareScriptKey(ctx, request)
}

// ExportProof returns the archived output proof for its exact locator.
func (s *archivedFallbackSDK) ExportProof(ctx context.Context,
	ref sdk.AssetRef, key sdk.PubKey,
	point *sdk.Outpoint) (*sdk.ProofFile, error) {

	if point != nil && *point == s.output && s.file != nil {
		return s.file, nil
	}

	return s.observedRecoverySDK.ExportProof(ctx, ref, key, point)
}

// archivedFallback returns a Loop In swap whose fully signed fallback
// confirmed at height 200 of a chain with tip 202. tapd logged the transfer
// and archived its exact output proof, which is returned as well.
func archivedFallback(t *testing.T) (*SwapContext, *archivedFallbackSDK,
	*bindingChain, []byte) {

	t.Helper()
	fixture := newFallbackFixture(t)
	final := finishFallback(t, fixture.pkg)
	require.NoError(t, executeAgainst(t, final, fixture.prevout))
	fixture.swap.Fallback = final

	packet, err := DecodePSBT(final.AnchorPsbt)
	require.NoError(t, err)
	tx, err := psbt.Extract(packet)
	require.NoError(t, err)
	block := &wire.MsgBlock{
		Header:       wire.BlockHeader{MerkleRoot: tx.TxHash()},
		Transactions: []*wire.MsgTx{tx},
	}
	var serialized bytes.Buffer
	require.NoError(t, block.Serialize(&serialized))
	path := sdk.AssetProofPath{
		ConfirmedBaseProof: fixture.deposit.Deposit.Proof,
		Steps: []sdk.AssetProofPathStep{{
			TransitionProof: final.ProofUpdates[0].ProofBlob,
		}},
	}
	raw, err := path.ConfirmProofFile(
		map[sdk.Hash]sdk.AnchorConfirmation{
			sdk.Hash(tx.TxHash()): {
				BlockHeight: 200, Block: serialized.Bytes(),
			},
		},
	)
	require.NoError(t, err)
	archived, err := LastProof(raw)
	require.NoError(t, err)
	require.Equal(t, SDKPoint(final.Outputs[0].AnchorOutpoint),
		archived.OutPoint())

	client := &archivedFallbackSDK{
		observedRecoverySDK: &observedRecoverySDK{
			partialRecoverySDK: &partialRecoverySDK{
				bindingSDK: &bindingSDK{valid: true},
			},
			input: &sdk.ProofFile{
				RawProofFile: fixture.deposit.Deposit.Proof,
			},
			point: fixture.deposit.Contract.Output.AnchorOutpoint,
			transfers: []*sdk.AssetTransfer{{
				AnchorTxid: tx.TxHash().String(),
			}},
			stopErr: errors.New("reached transfer log"),
		},
		output: final.Outputs[0].AnchorOutpoint,
		file:   &sdk.ProofFile{RawProofFile: raw},
	}
	chain := &bindingChain{tip: 202, blocks: map[uint32]*wire.MsgBlock{
		200: block,
	}}

	return fixture.swap, client, chain, raw
}

// TestFallbackProofReadsArchiveWithoutDeclaring checks that a fully signed
// fallback declares the deposit's asset key only when it is logged for the
// first time. A failing wallet write must not keep a proof that is archived
// already from being read, and a first log still requires the declaration.
func TestFallbackProofReadsArchiveWithoutDeclaring(t *testing.T) {
	unavailable := errors.New("script key writer unavailable")
	tests := []struct {
		name string

		// prepare changes the archived, logged and confirmed state.
		prepare func(*archivedFallbackSDK, *bindingChain)

		// The expected result: the archived proof, or an error.
		proof bool
		err   func(*archivedFallbackSDK) error

		declarations int
		logged       bool
	}{{
		name:    "archived proof is read without the writer",
		prepare: func(*archivedFallbackSDK, *bindingChain) {},
		proof:   true,
	}, {
		name: "logged transfer waits without the writer",
		prepare: func(client *archivedFallbackSDK, _ *bindingChain) {
			client.file = nil
		},
		err: func(*archivedFallbackSDK) error {
			return swapkit.ErrPending
		},
	}, {
		name: "stale archive is reported without the writer",
		prepare: func(_ *archivedFallbackSDK, chain *bindingChain) {
			chain.blocks[200].Header.Nonce++
		},
		err: func(*archivedFallbackSDK) error {
			return ErrStaleArchiveProof
		},
	}, {
		name: "first log needs the writer",
		prepare: func(client *archivedFallbackSDK, _ *bindingChain) {
			client.file, client.transfers = nil, nil
		},
		err: func(*archivedFallbackSDK) error {
			return unavailable
		},
		declarations: 1,
	}, {
		name: "first log declares before it logs",
		prepare: func(client *archivedFallbackSDK, _ *bindingChain) {
			client.file, client.transfers = nil, nil
			client.declareErr = nil
		},
		err: func(client *archivedFallbackSDK) error {
			return client.stopErr
		},
		// The deposit's key and the fallback output's key.
		declarations: 2,
		logged:       true,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			swap, client, chain, raw := archivedFallback(t)
			client.declareErr = unavailable
			test.prepare(client, chain)

			exported, err := FallbackProof(
				t.Context(), sdk.NewWallet(client, sdk.NetworkRegtest),
				chain, 3, swap, false,
			)
			if test.proof {
				require.NoError(t, err)
				require.Equal(t, raw, exported)
			} else {
				require.ErrorIs(t, err, test.err(client))
				require.Nil(t, exported)
			}
			require.Equal(t, test.declarations, client.declarations)
			require.Equal(t, test.logged, client.logged != nil)
		})
	}
}
