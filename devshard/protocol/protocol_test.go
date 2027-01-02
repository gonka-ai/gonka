package protocol

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

type testEnv struct {
	session *user.Session
	hosts   []*host.Host
	signers []*signing.Secp256k1Signer
	user    *signing.Secp256k1Signer
	group   []types.SlotAssignment
	config  types.SessionConfig
}

func setupEnv(t *testing.T, numHosts int, balance, grace uint64, engines ...devshard.InferenceEngine) *testEnv {
	t.Helper()
	hostSigners := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hostSigners {
		hostSigners[i] = testutil.MustGenerateKey(t)
	}
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	hosts := make([]*host.Host, numHosts)
	clients := make([]user.HostClient, numHosts)
	for i := range hostSigners {
		sm, err := state.NewStateMachine("escrow-1", config, group, balance, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, balance))
		require.NoError(t, err)
		var engine devshard.InferenceEngine
		if len(engines) > 0 {
			engine = engines[i]
		} else {
			engine = stub.NewInferenceEngine()
		}
		h, err := host.NewHost(sm, hostSigners[i], engine, "escrow-1", group, nil, host.WithGrace(grace))
		require.NoError(t, err)
		hosts[i] = h
		clients[i] = &user.InProcessClient{Host: h}
	}

	userSM, err := state.NewStateMachine("escrow-1", config, group, balance, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, balance))
	require.NoError(t, err)
	session, err := user.NewSession(userSM, userSigner, "escrow-1", group, clients, verifier)
	require.NoError(t, err)

	return &testEnv{
		session: session,
		hosts:   hosts,
		signers: hostSigners,
		user:    userSigner,
		group:   group,
		config:  config,
	}
}

func defaultParams() user.InferenceParams {
	return user.InferenceParams{
		Model:       "llama",
		Prompt:      testutil.TestPrompt,
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   1000,
	}
}

func drainSessionPending(t *testing.T, ctx context.Context, session *user.Session) {
	t.Helper()
	for attempt := 0; attempt < 30; attempt++ {
		if len(session.PendingTxs()) == 0 {
			return
		}
		require.NoError(t, session.SendPendingDiff(ctx))
	}
	require.Empty(t, session.PendingTxs(), "pending txs did not drain")
}

func TestProtocol_HappyPath_15Inferences(t *testing.T) {
	env := setupEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 15; i++ {
		result, err := env.session.SendInference(ctx, params)
		require.NoError(t, err, "inference %d", i+1)
		require.NotNil(t, result)
	}

	st := env.session.StateMachine().SnapshotState()

	finishedCount := 0
	startedCount := 0
	for _, rec := range st.Inferences {
		switch rec.Status {
		case types.StatusFinished:
			finishedCount++
		case types.StatusStarted:
			startedCount++
		}
	}
	require.Equal(t, 15, len(st.Inferences), "should have 15 inference records")
	require.True(t, finishedCount >= 13, "at least 13 should be finished, got %d", finishedCount)

	executorCounts := make(map[uint32]int)
	for id, rec := range st.Inferences {
		expectedExecutor := uint32(id % 5)
		require.Equal(t, expectedExecutor, rec.ExecutorSlot, "inference %d executor", id)
		executorCounts[rec.ExecutorSlot]++
	}
	for slot := uint32(0); slot < 5; slot++ {
		require.Equal(t, 3, executorCounts[slot], "slot %d should execute 3 inferences", slot)
	}

	require.Less(t, st.Balance, uint64(1000000))

	totalCost := uint64(0)
	for _, hs := range st.HostStats {
		totalCost += hs.Cost
	}
	expectedCostPerFinished := uint64(120)
	require.Equal(t, uint64(finishedCount)*expectedCostPerFinished, totalCost)

	sigs := env.session.Signatures()
	require.NotEmpty(t, sigs)
}

func composedDiffs(session *user.Session) func() []types.Diff {
	var mu sync.Mutex
	var journal []types.Diff
	session.SetDiffObserver(func(d types.Diff) {
		mu.Lock()
		journal = append(journal, d)
		mu.Unlock()
	})
	return func() []types.Diff {
		mu.Lock()
		defer mu.Unlock()
		return append([]types.Diff(nil), journal...)
	}
}

func TestProtocol_ReceiptPipelining(t *testing.T) {
	env := setupEnv(t, 3, 100000, 10)
	ctx := context.Background()
	params := defaultParams()
	journal := composedDiffs(env.session)

	for i := 0; i < 3; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	diffs := journal()
	require.Len(t, diffs, 3)

	var hasConfirmForInf1, hasFinishForInf1 bool
	for _, tx := range diffs[1].Txs {
		if confirm := tx.GetConfirmStart(); confirm != nil && confirm.InferenceId == 1 {
			hasConfirmForInf1 = true
		}
		if fin := tx.GetFinishInference(); fin != nil && fin.InferenceId == 1 {
			hasFinishForInf1 = true
		}
	}
	require.True(t, hasConfirmForInf1, "diff at nonce 2 should pipeline MsgConfirmStart for inference 1")
	require.True(t, hasFinishForInf1, "diff at nonce 2 should pipeline MsgFinishInference for inference 1")

	var hasConfirmForInf2, hasFinishForInf2 bool
	for _, tx := range diffs[2].Txs {
		if confirm := tx.GetConfirmStart(); confirm != nil && confirm.InferenceId == 2 {
			hasConfirmForInf2 = true
		}
		if fin := tx.GetFinishInference(); fin != nil && fin.InferenceId == 2 {
			hasFinishForInf2 = true
		}
	}
	require.True(t, hasConfirmForInf2, "diff at nonce 3 should pipeline MsgConfirmStart for inference 2")
	require.True(t, hasFinishForInf2, "diff at nonce 3 should pipeline MsgFinishInference for inference 2")
}

func TestProtocol_SignatureWithholding(t *testing.T) {
	hostSigners := make([]*signing.Secp256k1Signer, 3)
	for i := range hostSigners {
		hostSigners[i] = testutil.MustGenerateKey(t)
	}
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := testutil.DefaultConfig(3)
	verifier := signing.NewSecp256k1Verifier()

	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := host.NewHost(sm, hostSigners[1], engine, "escrow-1", group, nil, host.WithGrace(2))
	require.NoError(t, err)

	ctx := context.Background()

	diff1 := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(ctx, host.HostRequest{
		Diffs: []types.Diff{diff1}, Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig, "should sign at nonce 1")
	require.NotNil(t, resp.Receipt)
	require.NotNil(t, resp.ExecutionJob)

	_, err = h.RunExecution(ctx, resp.ExecutionJob)
	require.NoError(t, err)
	require.Len(t, h.MempoolTxs(), 2)

	for n := uint64(2); n <= 4; n++ {
		diff := testutil.SignDiff(t, userSigner, "escrow-1", n, nil)
		resp, err = h.HandleRequest(ctx, host.HostRequest{Diffs: []types.Diff{diff}, Nonce: n})
		require.NoError(t, err)
		if n < 4 {
			require.NotNil(t, resp.StateSig, "should sign at nonce %d", n)
		} else {
			require.Nil(t, resp.StateSig, "should withhold at nonce 4")
		}
		require.Equal(t, n, resp.Nonce)
		require.Len(t, resp.Mempool, 2, "mempool should have confirm_start + finish")
	}
}

func TestProtocol_SignatureResumesAfterInclusion(t *testing.T) {
	hostSigners := make([]*signing.Secp256k1Signer, 3)
	for i := range hostSigners {
		hostSigners[i] = testutil.MustGenerateKey(t)
	}
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := testutil.DefaultConfig(3)
	verifier := signing.NewSecp256k1Verifier()

	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := host.NewHost(sm, hostSigners[1], engine, "escrow-1", group, nil, host.WithGrace(2))
	require.NoError(t, err)

	ctx := context.Background()

	diff1 := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(ctx, host.HostRequest{
		Diffs: []types.Diff{diff1}, Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)
	_, err = h.RunExecution(ctx, resp.ExecutionJob)
	require.NoError(t, err)

	var confirmTx, finishTx *types.DevshardTx
	for _, tx := range h.MempoolTxs() {
		if tx.GetConfirmStart() != nil {
			confirmTx = tx
		}
		if tx.GetFinishInference() != nil {
			finishTx = tx
		}
	}
	require.NotNil(t, confirmTx, "mempool should contain MsgConfirmStart")
	require.NotNil(t, finishTx, "mempool should contain MsgFinishInference")

	diff2 := testutil.SignDiff(t, userSigner, "escrow-1", 2, []*types.DevshardTx{confirmTx})

	diff3 := testutil.SignDiff(t, userSigner, "escrow-1", 3, nil)
	diff4 := testutil.SignDiff(t, userSigner, "escrow-1", 4, nil)

	resp, err = h.HandleRequest(ctx, host.HostRequest{Diffs: []types.Diff{diff2, diff3, diff4}, Nonce: 4})
	require.NoError(t, err)
	require.Nil(t, resp.StateSig, "should withhold (stale)")

	diff5 := testutil.SignDiff(t, userSigner, "escrow-1", 5, []*types.DevshardTx{finishTx})
	resp, err = h.HandleRequest(ctx, host.HostRequest{Diffs: []types.Diff{diff5}, Nonce: 5})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig, "should resume signing after inclusion")
}

func TestProtocol_ExecutorAssignment(t *testing.T) {
	env := setupEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 5; i++ {
		resp, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)

		require.NotNil(t, resp.Receipt, "executor host should return receipt for inference %d", i+1)
	}

	st := env.session.StateMachine().SnapshotState()
	for id, rec := range st.Inferences {
		expectedSlot := uint32(id % 5)
		require.Equal(t, expectedSlot, rec.ExecutorSlot, "inference %d should have executor slot %d", id, expectedSlot)
	}
}

func TestProtocol_StateSignatureContent(t *testing.T) {
	env := setupEnv(t, 3, 100000, 100)
	ctx := context.Background()
	params := defaultParams()
	verifier := signing.NewSecp256k1Verifier()
	journal := composedDiffs(env.session)

	for i := 0; i < 3; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	replaySM, err := state.NewStateMachine("escrow-1", env.config, env.group, 100000, env.user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", env.user.Address(), env.config, env.group, 100000))
	require.NoError(t, err)
	roots := make(map[uint64][]byte)
	for _, diff := range journal() {
		root, err := replaySM.ApplyDiff(diff)
		require.NoError(t, err)
		roots[diff.Nonce] = root
	}

	sigs := env.session.Signatures()
	for nonce, slotSigs := range sigs {
		root, ok := roots[nonce]
		require.True(t, ok, "must have root for nonce %d", nonce)
		for slotID, sig := range slotSigs {
			sigContent := &types.StateSignatureContent{
				StateRoot: root,
				EscrowId:  "escrow-1",
				Nonce:     nonce,
			}
			sigData, err := proto.Marshal(sigContent)
			require.NoError(t, err)
			addr, err := verifier.RecoverAddress(sigData, sig)
			require.NoError(t, err)
			require.Equal(t, env.group[slotID].ValidatorAddress, addr,
				"nonce %d slot %d: signature must recover to correct host", nonce, slotID)
		}
	}
}

func TestProtocol_StateConvergence(t *testing.T) {
	env := setupEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 10; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	allDiffs := env.session.Diffs()
	var hostRoots [][]byte
	lastNonce := allDiffs[len(allDiffs)-1].Nonce
	for i, h := range env.hosts {
		resp, err := h.HandleRequest(ctx, host.HostRequest{Diffs: allDiffs, Nonce: lastNonce})
		require.NoError(t, err, "host %d", i)
		require.NotNil(t, resp)

		root, err := h.StateRoot()
		require.NoError(t, err, "host %d StateRoot", i)
		hostRoots = append(hostRoots, root)
	}

	for i := 1; i < len(hostRoots); i++ {
		require.Equal(t, hostRoots[0], hostRoots[i],
			"host %d root differs from host 0", i)
	}
}

func TestProtocol_Timeout_UserSide(t *testing.T) {
	hostSigners := make([]*signing.Secp256k1Signer, 5)
	for i := range hostSigners {
		hostSigners[i] = testutil.MustGenerateKey(t)
	}
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := testutil.DefaultConfig(5)
	verifier := signing.NewSecp256k1Verifier()

	hosts := make([]*host.Host, 5)
	for i := range hosts {
		sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
		require.NoError(t, err)
		engine := stub.NewInferenceEngine()
		h, err := host.NewHost(sm, hostSigners[i], engine, "escrow-1", group, nil, host.WithGrace(100))
		require.NoError(t, err)
		hosts[i] = h
	}

	ctx := context.Background()

	diffs := floorDiffs(t, userSigner, hostSigners[0], 1, 5, 100)
	for n := uint64(3); n <= 5; n++ {
		diffs = append(diffs, testutil.SignDiff(t, userSigner, "escrow-1", n, nil))
	}
	start := testutil.StartTx(6)
	start.GetStartInference().ObservedHeight, start.GetStartInference().ObservedBlockHash = 100, []byte{0xaa}
	diffs = append(diffs, testutil.SignDiff(t, userSigner, "escrow-1", 6, []*types.DevshardTx{start}))
	resp, err := hosts[1].HandleRequest(ctx, host.HostRequest{
		Diffs: diffs, Nonce: 6,
		Payload: &host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Receipt)
	diffs = append(diffs, floorDiffs(t, userSigner, hostSigners[0], 7, 5, 100_000)...)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hostSigners[slot], "escrow-1", 6, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}

	diffs = append(diffs, testutil.SignDiff(t, userSigner, "escrow-1", 9, []*types.DevshardTx{
		{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
			InferenceId: 6,
			Reason:      types.TimeoutReason_TIMEOUT_REASON_REFUSED,
			Votes:       votes,
		}}},
	}))

	_, err = hosts[2].HandleRequest(ctx, host.HostRequest{Diffs: diffs, Nonce: 9})
	require.NoError(t, err)

	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	for _, d := range diffs {
		_, err = sm.ApplyDiff(d)
		require.NoError(t, err)
	}

	st := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, st.Inferences[6].Status)
	require.Equal(t, uint32(1), st.HostStats[1].Missed)
	require.Equal(t, uint64(100000), st.Balance, "balance should be fully restored")
}

func TestProtocol_Finalize_AllInferencesFinished(t *testing.T) {
	env := setupEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 15; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	drainSessionPending(t, ctx, env.session)
	preFinalize := env.session.StateMachine().SnapshotState()
	for id, rec := range preFinalize.Inferences {
		require.Equal(t, types.StatusFinished, rec.Status, "inference %d should be finished", id)
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	require.Empty(t, st.Inferences)
	require.Equal(t, 15, len(env.session.StateMachine().ExportSealedNonces()))
}

func TestProtocol_VaryingInferenceCosts(t *testing.T) {
	defaultHash := sha256.Sum256([]byte("stub"))
	defaultResult := devshard.ExecuteResult{
		ResponseHash: defaultHash[:],
		ServedHash:   defaultHash[:],
		InputTokens:  80,
		OutputTokens: 40,
	}

	overrides := map[uint64]devshard.ExecuteResult{
		1: {ResponseHash: defaultHash[:], ServedHash: defaultHash[:], InputTokens: 50, OutputTokens: 20},
		2: {ResponseHash: defaultHash[:], ServedHash: defaultHash[:], InputTokens: 90, OutputTokens: 45},
		3: {ResponseHash: defaultHash[:], ServedHash: defaultHash[:], InputTokens: 30, OutputTokens: 10},
		4: {ResponseHash: defaultHash[:], ServedHash: defaultHash[:], InputTokens: 100, OutputTokens: 50},
		5: {ResponseHash: defaultHash[:], ServedHash: defaultHash[:], InputTokens: 60, OutputTokens: 30},
		6: {ResponseHash: defaultHash[:], ServedHash: defaultHash[:], InputTokens: 40, OutputTokens: 15},
	}

	engines := make([]devshard.InferenceEngine, 3)
	for i := range engines {
		engines[i] = &stub.ConfigurableEngine{
			Default:  defaultResult,
			Override: overrides,
		}
	}

	env := setupEnv(t, 3, 1000000, 100, engines...)
	ctx := context.Background()

	paramsList := []user.InferenceParams{
		{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000},
		{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: 100, StartedAt: 2000},
		{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 3000},
		{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: 75, StartedAt: 4000},
		{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 5000},
		{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 6000},
	}

	for _, p := range paramsList {
		_, err := env.session.SendInference(ctx, p)
		require.NoError(t, err)
	}

	drainSessionPending(t, ctx, env.session)
	preFinalize := env.session.StateMachine().SnapshotState()
	for id := uint64(1); id <= 6; id++ {
		rec := preFinalize.Inferences[id]
		require.Equal(t, types.StatusFinished, rec.Status, "inference %d", id)
		o := overrides[id]
		require.Equal(t, o.InputTokens+o.OutputTokens, rec.ActualCost, "inference %d cost", id)
	}

	expectedTotal := uint64(0)
	for id := uint64(1); id <= 6; id++ {
		o := overrides[id]
		expectedTotal += o.InputTokens + o.OutputTokens
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	require.Empty(t, st.Inferences)
	require.Equal(t, 6, len(env.session.StateMachine().ExportSealedNonces()))

	require.Equal(t, uint64(1000000)-expectedTotal, st.Balance)
	totalHostCost := uint64(0)
	for _, hs := range st.HostStats {
		totalHostCost += hs.Cost
	}
	require.Equal(t, expectedTotal, totalHostCost)
}

func TestProtocol_Finalize_SignaturesFromAllHosts(t *testing.T) {
	env := setupEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 15; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	finalNonce := env.session.Nonce()
	sigs := env.session.Signatures()
	latestSigs, ok := sigs[finalNonce]
	require.True(t, ok, "no signatures at final nonce %d", finalNonce)
	threshold := 2*len(env.group)/3 + 1
	require.GreaterOrEqual(t, len(latestSigs), threshold,
		"at least %d hosts should sign the final nonce, got %d", threshold, len(latestSigs))
}

func TestProtocol_Finalize_ExactDiffCount(t *testing.T) {
	numHosts := 5
	numInferences := 15
	env := setupEnv(t, numHosts, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()
	journal := composedDiffs(env.session)

	for i := 0; i < numInferences; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	expected := numInferences + numHosts + 1
	require.Equal(t, expected, len(journal()),
		"total diffs = inferences(%d) + N+1(%d)", numInferences, numHosts+1)
}

func TestProtocol_SignatureThreshold(t *testing.T) {
	env := setupEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 15; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	sigs := env.session.Signatures()

	for nonce, slotSigs := range sigs {
		require.Len(t, slotSigs, 1,
			"nonce %d: expected 1 signature from round-robin host, got %d", nonce, len(slotSigs))
	}
}

func TestProtocol_Finalize_DeadlineOnly(t *testing.T) {
	env := setupEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 10; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	for slotID, hs := range st.HostStats {
		require.Zero(t, hs.RequiredValidations, "slot %d required validations must stay zero", slotID)
		require.Zero(t, hs.CompletedValidations, "slot %d completed validations must stay zero", slotID)
	}
}

func TestProtocol_Settlement_EndToEnd(t *testing.T) {
	env := setupEnv(t, 3, 100000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 6; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	nonce := env.session.Nonce()

	allSigs := env.session.Signatures()
	latestSigs := allSigs[nonce]

	settlement, err := state.BuildSettlement("escrow-1", st, latestSigs, nonce)
	require.NoError(t, err)
	require.NotNil(t, settlement)

	root, err := state.VerifySettlement(*settlement, env.group, signing.NewSecp256k1Verifier(), nil)
	require.NoError(t, err)
	require.Len(t, root, 32)
	require.Equal(t, nonce, settlement.Nonce)
}
