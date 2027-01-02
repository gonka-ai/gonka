package grpcface_test

import (
	"bytes"
	"testing"
	"time"

	"devshard/bridge"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/testenv/mockchain/store"
	"devshard/types"
	"devshard/user"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

type blockedLog struct{ *bridge.WarmKeyLogCopy }

func (blockedLog) WarmKeyLogAtHeight(string, int64) (map[uint64]bridge.WarmKeyEntry, error) {
	return nil, bridge.ErrWarmKeyViewBehind
}

func TestWarmKeyRotationAfterMissedGrantAndLostResponse(t *testing.T) {
	const escrow = "retry-warm"
	const balance = 1_000_000
	owner, cold, warm := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	chain := store.New()
	chain.MainnetProofs = true
	chain.ChainID = escrow
	chain.SetBlockHeight(100)
	require.NoError(t, chain.EnableMainnetProofs(time.Millisecond))
	oracle := chain.MainnetOracle()
	proofs, ok := oracle.(state.MainnetHeightSource)
	require.True(t, ok)
	anchor, err := oracle.Latest(t.Context())
	require.NoError(t, err)
	fetch := bridge.NewChainWarmKeyFetcher(startTestServer(t, chain).InferenceQueryClient())
	gatewayGrants := bridge.NewWarmKeyLogCopy(fetch, time.Hour)
	hostGrants := bridge.NewWarmKeyLogCopy(fetch, time.Hour)
	_, err = hostGrants.WarmKeyLogAtHeight(cold.Address(), anchor.Height)
	require.NoError(t, err)

	cfg := testutil.DefaultConfig(1)
	cfg.MainnetAnchorHeight, cfg.MainnetAnchorHash = anchor.Height, anchor.BlockHash
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{cold})
	verifier := signing.NewSecp256k1Verifier()
	journal := testutil.MustMemoryStore(t, escrow, owner.Address(), cfg, group, balance)
	setup, err := state.NewStateMachine(escrow, cfg, group, balance, owner.Address(), verifier, journal, state.WithVersion("v7"), state.WithMainnetHeights(proofs))
	require.NoError(t, err)
	heartbeat, ack := statetest.StartFloorPair(t, anchor, cold, 1)
	for _, tx := range []*types.DevshardTx{heartbeat, ack} {
		height, err := setup.BuildMainnetHeightTx(t.Context())
		require.NoError(t, err)
		batch := []*types.DevshardTx{height, tx}
		nonce := setup.LatestNonce() + 1
		root, err := setup.ApplyLocal(nonce, batch)
		require.NoError(t, err)
		diff := testutil.SignDiffWithRoot(t, owner, escrow, nonce, batch, root)
		require.NoError(t, journal.AppendDiff(escrow, types.DiffRecord{Diff: diff, StateHash: root}))
	}

	// The host sees the closing marker but misses the grant. Live admission is
	// independent from the historical feed used to verify signed diffs.
	tip := chain.AdvanceBlock()
	chain.SetGrantees(cold.Address(), "marker", []inferencetypes.Grantee{{Address: warm.Address()}})
	hostGrants.ApplyWarmKeyFeedPage(1, anchor.Height, []bridge.WarmKeyFeedEvent{{Height: tip}})
	beforeRepair := hostGrants.WarmKeyRevision(cold.Address())
	live := bridge.NewWarmKeyLogCopy(fetch, time.Hour)
	resolve := state.WithWarmKeyResolver(func(w, c string) (bool, error) { return live.HasUnendedGrant(c, w) })
	checked := func(grants *bridge.WarmKeyLogCopy) state.SMOption {
		return state.WithWarmKeyHeightSource(func(c, w string, id uint64, height int64, at time.Time) (bool, error) {
			return bridge.CheckWarmKeyAtHeight(grants, c, w, id, height, at)
		}, grants.WarmKeyRevision)
	}
	receiverSM := statetest.MustStateMachine(t, escrow, cfg, group, balance, owner.Address(), verifier,
		state.WithVersion("v7"), state.WithMainnetHeights(proofs), resolve, checked(hostGrants))
	receiver, err := host.NewHost(receiverSM, warm, stub.NewInferenceEngine(), escrow, group, nil, host.WithChainOracle(oracle))
	require.NoError(t, err)
	defer receiver.Close()
	clients := []user.HostClient{&user.InProcessClient{Host: receiver}}
	gateway, sm, err := user.RecoverSession(journal, owner, verifier, escrow, "v7", group, clients,
		state.WithMainnetHeights(proofs), resolve, checked(gatewayGrants))
	require.NoError(t, err)
	defer func() { require.NoError(t, gateway.Close()) }()
	gateway.SetWarmKeyGrantSource(blockedLog{gatewayGrants})
	prepared, err := gateway.PrepareInference(t.Context(), user.InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, Stream: true,
	})
	require.NoError(t, err)
	var stream bytes.Buffer
	response, err := gateway.SendOnly(t.Context(), prepared, &stream, nil)
	require.NoError(t, err)
	require.NotEmpty(t, response.Receipt)
	require.Contains(t, stream.String(), "data: [DONE]")
	require.Contains(t, stream.String(), "stub")
	require.Empty(t, sm.WarmKeyHistory())

	// Lose the final response. A later host poll must still supply the finish.
	poll, err := receiver.HandleRequest(t.Context(), host.HostRequest{Nonce: prepared.Nonce()})
	require.NoError(t, err)
	require.Len(t, gateway.PendingTxs(), 1)
	require.NotNil(t, gateway.PendingTxs()[0].GetConfirmStart())
	require.NoError(t, gateway.ProcessResponse(0, poll, prepared.Nonce()))
	require.Len(t, gateway.PendingTxs(), 2)
	require.NotNil(t, gateway.PendingTxs()[1].GetFinishInference())
	require.NoError(t, gateway.SendPendingDiff(t.Context()))
	require.Equal(t, prepared.Nonce(), gateway.Nonce())
	require.Len(t, gateway.PendingTxs(), 2)
	gateway.SetWarmKeyGrantSource(gatewayGrants)
	require.NoError(t, gateway.SendPendingDiff(t.Context()))
	require.Empty(t, gateway.PendingTxs())
	for _, tx := range receiver.MempoolTxs() {
		require.Nil(t, tx.GetConfirmStart())
		require.Nil(t, tx.GetFinishInference())
	}
	require.Greater(t, hostGrants.WarmKeyRevision(cold.Address()), beforeRepair)
	require.Equal(t, []string{warm.Address()}, sm.WarmKeyHistory().Live(0))
	rec, ok := receiverSM.Inference(prepared.Nonce())
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, rec.Status)
	root, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	hostRoot, err := receiverSM.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, hostRoot)

	restarted, restored, err := user.RecoverSession(journal, owner, verifier, escrow, "v7", group, clients,
		state.WithMainnetHeights(proofs), resolve, checked(bridge.NewWarmKeyLogCopy(fetch, time.Hour)))
	require.NoError(t, err)
	defer func() { require.NoError(t, restarted.Close()) }()
	replayRoot, err := restored.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, replayRoot)
}
