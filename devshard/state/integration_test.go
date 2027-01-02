package state

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestFullSession_HappyPath(t *testing.T) {
	const numHosts = 5
	const numInferences = 15

	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()

	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	escrowID := "escrow-integration"
	initialBalance := uint64(100000)

	sm, err := NewStateMachine(escrowID, config, group, initialBalance, user.Address(), verifier, testutil.MustMemoryStore(t, escrowID, user.Address(), config, group, initialBalance))
	require.NoError(t, err)

	type pendingConfirm struct {
		inferenceID uint64
		executorIdx int
	}
	type pendingFinish struct {
		inferenceID uint64
		executorIdx int
	}

	var pendingConfirms []pendingConfirm
	var pendingFinishes []pendingFinish

	stateRootSigs := make(map[uint64]map[uint32][]byte)

	nonce := uint64(0)

	for infID := uint64(1); infID <= numInferences; infID++ {
		executorIdx := int(infID % uint64(numHosts))

		var txs []*types.DevshardTx

		for _, pc := range pendingConfirms {
			execSig := testutil.SignExecutorReceipt(t, hosts[pc.executorIdx], escrowID,
				pc.inferenceID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
			txs = append(txs, txConfirm(&types.MsgConfirmStart{
				InferenceId: pc.inferenceID,
				ExecutorSig: execSig,
			}))
		}
		pendingConfirms = nil

		for _, pf := range pendingFinishes {
			finishMsg := &types.MsgFinishInference{
				InferenceId:  pf.inferenceID,
				ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
				InputTokens:  80,
				OutputTokens: 40,
				ExecutorSlot: uint32(pf.executorIdx),
				EscrowId:     escrowID,
			}
			proposerSig := testutil.SignProposerTx(t, hosts[pf.executorIdx], finishMsg)
			finishMsg.ProposerSig = proposerSig
			txs = append(txs, txFinish(finishMsg))
		}
		pendingFinishes = nil

		txs = append(txs, txStart(&types.MsgStartInference{
			InferenceId: infID,
			PromptHash:  []byte("prompt"),
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
		}))

		nonce++
		diff := testutil.SignDiff(t, user, escrowID, nonce, txs)
		stateRoot, err := sm.ApplyDiff(diff)
		require.NoError(t, err, "diff %d", nonce)

		signerIdx := int((nonce - 1) % numHosts)
		stateSignContent := &types.StateSignatureContent{
			StateRoot: stateRoot,
			EscrowId:  escrowID,
			Nonce:     nonce,
		}
		sigData, err := proto.Marshal(stateSignContent)
		require.NoError(t, err)
		sig, err := hosts[signerIdx].Sign(sigData)
		require.NoError(t, err)

		if stateRootSigs[nonce] == nil {
			stateRootSigs[nonce] = make(map[uint32][]byte)
		}
		stateRootSigs[nonce][uint32(signerIdx)] = sig

		pendingConfirms = append(pendingConfirms, pendingConfirm{
			inferenceID: infID,
			executorIdx: executorIdx,
		})
		pendingFinishes = append(pendingFinishes, pendingFinish{
			inferenceID: infID,
			executorIdx: executorIdx,
		})
	}

	var finalTxs []*types.DevshardTx
	for _, pc := range pendingConfirms {
		execSig := testutil.SignExecutorReceipt(t, hosts[pc.executorIdx], escrowID,
			pc.inferenceID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
		finalTxs = append(finalTxs, txConfirm(&types.MsgConfirmStart{
			InferenceId: pc.inferenceID,
			ExecutorSig: execSig,
		}))
	}
	for _, pf := range pendingFinishes {
		finishMsg := &types.MsgFinishInference{
			InferenceId:  pf.inferenceID,
			ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens:  80,
			OutputTokens: 40,
			ExecutorSlot: uint32(pf.executorIdx),
			EscrowId:     escrowID,
		}
		proposerSig := testutil.SignProposerTx(t, hosts[pf.executorIdx], finishMsg)
		finishMsg.ProposerSig = proposerSig
		finalTxs = append(finalTxs, txFinish(finishMsg))
	}

	nonce++
	diff := testutil.SignDiff(t, user, escrowID, nonce, finalTxs)
	finalStateRoot, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	finalSigs := make(map[uint32][]byte)
	for i, host := range hosts {
		stateSignContent := &types.StateSignatureContent{
			StateRoot: finalStateRoot,
			EscrowId:  escrowID,
			Nonce:     nonce,
		}
		sigData, err := proto.Marshal(stateSignContent)
		require.NoError(t, err)
		sig, err := host.Sign(sigData)
		require.NoError(t, err)
		finalSigs[uint32(i)] = sig
	}

	state := sm.SnapshotState()
	require.Len(t, state.Inferences, numInferences)
	for id, rec := range state.Inferences {
		require.Equal(t, types.StatusFinished, rec.Status, "inference %d", id)
	}

	actualCostPerInference := uint64(120)
	for slot := uint32(0); slot < numHosts; slot++ {
		hs := state.HostStats[slot]
		require.Equal(t, uint64(3)*actualCostPerInference, hs.Cost,
			"slot %d cost", slot)
		require.Equal(t, uint32(0), hs.Missed, "slot %d missed", slot)
		require.Equal(t, uint32(0), hs.Invalid, "slot %d invalid", slot)
	}

	totalCost := uint64(numInferences) * actualCostPerInference
	require.Equal(t, initialBalance-totalCost, state.Balance)

	require.Len(t, finalSigs, numHosts)
	for slot, sig := range finalSigs {
		stateSignContent := &types.StateSignatureContent{
			StateRoot: finalStateRoot,
			EscrowId:  escrowID,
			Nonce:     nonce,
		}
		sigData, err := proto.Marshal(stateSignContent)
		require.NoError(t, err)
		recovered, err := verifier.RecoverAddress(sigData, sig)
		require.NoError(t, err)
		require.Equal(t, hosts[slot].Address(), recovered, "slot %d sig", slot)
	}

	hostStatsHash, err := ComputeHostStatsHash(state.HostStats)
	require.NoError(t, err)
	acc := sealedAccBytes32(state.SealedAcc)
	restHash, err := ComputeRestHashV2(state.Balance, acc, state.Inferences, state.WarmKeys, types.HeightSyncEscrowCommitFromState(&state))
	require.NoError(t, err)
	recomputedRoot := ComputeStateRootFromRestHash(hostStatsHash, restHash, state.Fees, state.Phase, state.StateRootAndProtocolVersion)
	require.Equal(t, finalStateRoot, recomputedRoot)

	require.NotEmpty(t, hostStatsHash)
	require.NotEmpty(t, restHash)
}
