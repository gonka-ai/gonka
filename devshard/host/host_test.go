package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/gossip"
	"devshard/internal/testutil"
	"devshard/logging"
	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

func countValidationWorkerGoroutines() int {
	var buf bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
	return bytes.Count(buf.Bytes(), []byte("devshard/host.(*Host).startValidationWorkers.func1"))
}

type recordingPeer struct {
	mu       sync.Mutex
	txsCalls [][]*types.DevshardTx
	txsCount atomic.Int32
}

func (p *recordingPeer) GossipNonce(_ context.Context, _ uint64, _, _ []byte, _ uint32) error {
	return nil
}

func (p *recordingPeer) GossipTxs(_ context.Context, txs []*types.DevshardTx) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.txsCalls = append(p.txsCalls, txs)
	p.txsCount.Add(1)
	return nil
}

func (p *recordingPeer) Calls() [][]*types.DevshardTx {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]*types.DevshardTx, len(p.txsCalls))
	copy(out, p.txsCalls)
	return out
}

func awaitTxsCall(t *testing.T, p *recordingPeer, deadline time.Duration) [][]*types.DevshardTx {
	t.Helper()
	timeout := time.NewTimer(deadline)
	defer timeout.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if p.txsCount.Load() > 0 {
			return p.Calls()
		}
		select {
		case <-timeout.C:
			t.Fatalf("expected at least one GossipTxs call within %s, got 0", deadline)
			return nil
		case <-tick.C:
		}
	}
}

func assertNoTxsCallFor(t *testing.T, p *recordingPeer, quietWindow time.Duration) {
	t.Helper()
	timeout := time.NewTimer(quietWindow)
	defer timeout.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if n := p.txsCount.Load(); n > 0 {
			t.Fatalf("expected no GossipTxs calls for %s, got %d", quietWindow, n)
		}
		select {
		case <-timeout.C:
			return
		case <-tick.C:
		}
	}
}

func defaultPayload() *InferencePayload {
	return &InferencePayload{
		Prompt:      testutil.TestPrompt,
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   1000,
	}
}

func tipOracle() *fakeOracle {
	o := &fakeOracle{}
	o.setHeight(100)
	o.setHash([]byte{0xaa})
	return o
}

func newTestHost(t *testing.T, hostIdx int, hosts []*signing.Secp256k1Signer, user *signing.Secp256k1Signer, balance uint64, grace uint64) *Host {
	t.Helper()
	return newTestHostWithChecker(t, hostIdx, hosts, user, balance, grace, nil)
}

func newTestHostWithChecker(t *testing.T, hostIdx int, hosts []*signing.Secp256k1Signer, user *signing.Secp256k1Signer, balance uint64, grace uint64, checker AcceptanceChecker) *Host {
	t.Helper()
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, balance, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, balance),
		state.WithStateRootAndProtocolVersion("v6"))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	var opts []HostOption
	opts = append(opts, WithGrace(grace))
	opts = append(opts, WithChainOracle(tipOracle()))
	h, err := NewHost(sm, hosts[hostIdx], engine, "escrow-1", group, checker, opts...)
	require.NoError(t, err)
	return h
}

func handleAndExecute(t *testing.T, h *Host, ctx context.Context, req HostRequest) (*HostResponse, error) {
	t.Helper()
	resp, err := h.HandleRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.ExecutionJob != nil {
		_, execErr := h.RunExecution(ctx, resp.ExecutionJob)
		if execErr != nil {
			t.Logf("RunExecution error: %v", execErr)
		}
		resp.Mempool = h.MempoolTxs()
	}
	return resp, nil
}

func findMempoolFinish(txs []*types.DevshardTx) *types.DevshardTx {
	for _, tx := range txs {
		if tx.GetFinishInference() != nil {
			return tx
		}
	}
	return nil
}

func TestHost_AppliesDiffs(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 0, hosts, user, 10000, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)
	require.Equal(t, uint64(1), resp.Nonce)
}

type countingAppendStore struct {
	storage.Storage
	appends atomic.Int32
}

func (s *countingAppendStore) AppendDiff(escrowID string, rec types.DiffRecord) error {
	s.appends.Add(1)
	return s.Storage.AppendDiff(escrowID, rec)
}

func TestHost_HandleRequest_AppliesDiffOnce(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()

	mem := storage.NewMemory()
	require.NoError(t, mem.CreateSession(storage.CreateSessionParams{
		EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion,
		Config: config, Group: group, InitialBalance: 10000, CreatorAddr: user.Address(),
	}))
	store := &countingAppendStore{Storage: mem}

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, store)
	require.NoError(t, err)
	h, err := NewHost(sm, hosts[0], stub.NewInferenceEngine(), "escrow-1", group, nil,
		WithGrace(10), WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, nil)
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff1, diff2}})
	require.NoError(t, err)
	require.Equal(t, uint64(2), resp.Nonce)
	require.Equal(t, uint64(2), h.LatestNonce())
	require.Equal(t, int32(2), store.appends.Load(), "each diff must AppendDiff exactly once")
}

func TestHost_SignsState(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 0, hosts, user, 10000, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig)

	verifier := signing.NewSecp256k1Verifier()
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	sm2, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	_, err = sm2.ApplyDiff(diff)
	require.NoError(t, err)
	root, err := sm2.ComputeStateRoot()
	require.NoError(t, err)

	sigContent := &types.StateSignatureContent{
		StateRoot: root,
		EscrowId:  "escrow-1",
		Nonce:     1,
	}
	sigData, err := proto.Marshal(sigContent)
	require.NoError(t, err)

	addr, err := verifier.RecoverAddress(sigData, resp.StateSig)
	require.NoError(t, err)
	require.Equal(t, hosts[0].Address(), addr)
}

func TestHost_ExecutorReceipt(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Receipt, "executor should return receipt")

	require.NotZero(t, resp.ConfirmedAt, "executor should set confirmed_at")
	verifier := signing.NewSecp256k1Verifier()
	require.Equal(t, uint64(100), resp.ObservedHeight)
	require.Equal(t, []byte{0xaa}, resp.ObservedBlockHash)
	receiptContent := &types.ExecutorReceiptContent{
		InferenceId:       1,
		PromptHash:        testutil.TestPromptHash[:],
		Model:             "llama",
		InputLength:       100,
		MaxTokens:         testutil.TestMaxTokens,
		EscrowId:          "escrow-1",
		ObservedHeight:    100,
		ObservedBlockHash: []byte{0xaa},
		ConfirmedAt:       resp.ConfirmedAt,
	}
	data, err := receiptMarshal.Marshal(receiptContent)
	require.NoError(t, err)
	addr, err := verifier.RecoverAddress(data, resp.Receipt)
	require.NoError(t, err)
	require.Equal(t, hosts[1].Address(), addr)
}

func TestHost_StaleDiffDoesNotAuthorizeExecution(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 1_000_000, 10)
	ctx := context.Background()

	balanceBefore := h.SnapshotState().Balance

	advance := testutil.SignDiff(t, user, "escrow-1", 1, nil)
	_, err := h.HandleRequest(ctx, HostRequest{Diffs: []types.Diff{advance}})
	require.NoError(t, err)
	require.Equal(t, uint64(1), h.SnapshotState().LatestNonce)
	_, exists := h.SnapshotState().Inferences[1]
	require.False(t, exists)

	stale := types.Diff{
		Nonce: 1,
		Txs: []*types.DevshardTx{
			testutil.StartTx(1),
		},
		UserSig: nil,
	}
	resp, err := handleAndExecute(t, h, ctx, HostRequest{
		Diffs:   []types.Diff{stale},
		Nonce:   1,
		Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp.Receipt, "stale unapplied start must not produce a receipt")
	require.Nil(t, resp.ExecutionJob)
	require.Nil(t, findMempoolFinish(resp.Mempool))
	require.Nil(t, findMempoolConfirm(resp.Mempool))

	after := h.SnapshotState()
	require.Equal(t, uint64(1), after.LatestNonce)
	_, exists = after.Inferences[1]
	require.False(t, exists)
	require.Equal(t, balanceBefore, after.Balance)
}

func TestHost_DisabledAvailabilityRejectsCompletionButAllowsFinalize(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)
	h.availability = devshard.NewAvailabilityTracker(false, 100, 7)

	startDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{startDiff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.ErrorIs(t, err, devshard.ErrRequestsDisabled)
	require.Contains(t, err.Error(), "completion and timeout requests are disabled")
	require.Equal(t, uint64(0), h.SnapshotState().LatestNonce)

	timeoutDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
			InferenceId: 1,
			Reason:      types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		}}},
	})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{timeoutDiff}})
	require.ErrorIs(t, err, devshard.ErrRequestsDisabled)
	require.Contains(t, err.Error(), "completion and timeout requests are disabled")
	require.Equal(t, uint64(0), h.SnapshotState().LatestNonce)

	validationDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{
			InferenceId:   1,
			ValidatorSlot: 0,
			Valid:         true,
			EscrowId:      "escrow-1",
		}}},
	})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{validationDiff}})
	require.ErrorIs(t, err, devshard.ErrRequestsDisabled)
	require.Equal(t, uint64(0), h.SnapshotState().LatestNonce)

	validationVoteDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_ValidationVote{ValidationVote: &types.MsgValidationVote{
			InferenceId: 1,
			VoterSlot:   0,
			VoteValid:   true,
			EscrowId:    "escrow-1",
		}}},
	})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{validationVoteDiff}})
	require.ErrorIs(t, err, devshard.ErrRequestsDisabled)
	require.Equal(t, uint64(0), h.SnapshotState().LatestNonce)

	finalizeDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}},
	})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{finalizeDiff}})
	require.NoError(t, err)
	require.Equal(t, uint64(1), resp.Nonce)
}

func TestHost_NonExecutorNoReceipt(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 0, hosts, user, 10000, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp.Receipt, "non-executor should not return receipt")
}

func TestHost_ProducesMsgFinish(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := handleAndExecute(t, h, context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Len(t, resp.Mempool, 2, "should have confirm_start + finish")

	fin := findMempoolFinish(resp.Mempool).GetFinishInference()
	require.NotNil(t, fin)
	require.Equal(t, uint64(1), fin.InferenceId)
	require.Equal(t, uint32(1), fin.ExecutorSlot)
	require.Equal(t, uint64(80), fin.InputTokens)
	require.Equal(t, uint64(40), fin.OutputTokens)
	require.NotNil(t, fin.ProposerSig)
}

func TestHost_WithholdsOnStaleTx(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 100000, 2)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := handleAndExecute(t, h, context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig, "should sign at nonce 1 (not stale yet)")

	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, nil)
	diff3 := testutil.SignDiff(t, user, "escrow-1", 3, nil)
	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff2, diff3}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig, "should sign at nonce 3 (1+2=3, not < 3)")

	diff4 := testutil.SignDiff(t, user, "escrow-1", 4, nil)
	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff4}})
	require.NoError(t, err)
	require.Nil(t, resp.StateSig, "should withhold at nonce 4 (stale)")
	require.Equal(t, uint64(4), resp.Nonce)
	require.Equal(t, 2, h.mempool.Len(), "mempool should have confirm_start + finish")
}

func TestHost_SignsAfterIncluded(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 100000, 2)

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := handleAndExecute(t, h, context.Background(), HostRequest{
		Diffs: []types.Diff{diff1}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)

	finishTx := findMempoolFinish(resp.Mempool)
	require.NotNil(t, finishTx, "mempool should contain MsgFinishInference")

	var confirmTx *types.DevshardTx
	for _, tx := range resp.Mempool {
		if tx.GetConfirmStart() != nil {
			confirmTx = tx
			break
		}
	}
	require.NotNil(t, confirmTx, "mempool should contain MsgConfirmStart")

	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx})

	diff3 := testutil.SignDiff(t, user, "escrow-1", 3, nil)
	diff4 := testutil.SignDiff(t, user, "escrow-1", 4, nil)

	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff2, diff3, diff4}})
	require.NoError(t, err)
	require.Nil(t, resp.StateSig, "should withhold (stale)")

	diff5 := testutil.SignDiff(t, user, "escrow-1", 5, []*types.DevshardTx{finishTx})
	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff5}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig, "should sign after inclusion")
	require.Empty(t, resp.Mempool)
}

func TestHost_NotInGroup(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	outsider := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, outsider.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", outsider.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()

	_, err = NewHost(sm, outsider, engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.ErrorIs(t, err, types.ErrHostNotInGroup)
}

func makeMultiSlotGroup(signers []*signing.Secp256k1Signer, dupIdx int) []types.SlotAssignment {
	group := testutil.MakeGroup(signers)
	extra := types.SlotAssignment{
		SlotID:           uint32(len(signers)),
		ValidatorAddress: signers[dupIdx].Address(),
	}
	return append(group, extra)
}

func newMultiSlotHost(t *testing.T, hostIdx int, hosts []*signing.Secp256k1Signer, user *signing.Secp256k1Signer, group []types.SlotAssignment, balance uint64, grace uint64) *Host {
	t.Helper()
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, balance, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, balance))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[hostIdx], engine, "escrow-1", group, nil, WithGrace(grace), WithChainOracle(tipOracle()))
	require.NoError(t, err)
	return h
}

func TestHost_MultiSlotExecutor(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := makeMultiSlotGroup(hosts, 0)

	h := newMultiSlotHost(t, 0, hosts, user, group, 100000, 10)

	require.True(t, h.slotIDs[0])
	require.True(t, h.slotIDs[3])
	require.Len(t, h.slotIDs, 2)

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, nil)
	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, nil)
	diff3 := testutil.SignDiff(t, user, "escrow-1", 3, nil)
	diff4 := testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{testutil.StartTx(4)})
	resp, err := handleAndExecute(t, h, context.Background(), HostRequest{
		Diffs: []types.Diff{diff1, diff2, diff3, diff4},
		Nonce: 4, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Receipt, "host should execute for slot 0 (nonce 4)")
	require.Len(t, resp.Mempool, 2, "should have MsgConfirmStart + MsgFinishInference")
	fin4 := findMempoolFinish(resp.Mempool).GetFinishInference()
	require.NotNil(t, fin4)
	require.Equal(t, uint32(0), fin4.ExecutorSlot)

	diff5 := testutil.SignDiff(t, user, "escrow-1", 5, nil)
	diff6 := testutil.SignDiff(t, user, "escrow-1", 6, []*types.DevshardTx{testutil.StartTx(6)})
	resp, err = h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff5, diff6}, Nonce: 6, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp.Receipt, "host should NOT execute for slot 2")

	diff7 := testutil.SignDiff(t, user, "escrow-1", 7, []*types.DevshardTx{testutil.StartTx(7)})
	resp, err = handleAndExecute(t, h, context.Background(), HostRequest{
		Diffs: []types.Diff{diff7}, Nonce: 7, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Receipt, "host should execute for slot 3 (nonce 7)")
	require.Len(t, resp.Mempool, 4, "confirm+finish for inf 4 and inf 7")
	var fin7 *types.MsgFinishInference
	for _, tx := range resp.Mempool {
		if f := tx.GetFinishInference(); f != nil && f.InferenceId == 7 {
			fin7 = f
			break
		}
	}
	require.NotNil(t, fin7)
	require.Equal(t, uint32(3), fin7.ExecutorSlot)
}

type mockAcceptanceChecker struct {
	blockFn func(types.EscrowState) bool
}

func (m *mockAcceptanceChecker) Check(st types.EscrowState, _ []*types.DevshardTx) error {
	if m.blockFn(st) {
		return fmt.Errorf("acceptance check failed")
	}
	return nil
}

func TestHost_WithholdsOnAcceptanceBlock(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)

	checker := &mockAcceptanceChecker{
		blockFn: func(st types.EscrowState) bool {
			return len(st.Inferences) > 0
		},
	}
	h := newTestHostWithChecker(t, 0, hosts, user, 10000, 100, checker)

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, nil)
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff1}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig, "should sign with no inferences")

	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{testutil.StartTx(2)})
	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff2}})
	require.NoError(t, err)
	require.Nil(t, resp.StateSig, "should withhold due to acceptance check")
}

func TestHost_AcceptanceBlockPersistsAcrossRounds(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)

	callCount := 0
	checker := &mockAcceptanceChecker{
		blockFn: func(_ types.EscrowState) bool {
			callCount++
			return callCount <= 2
		},
	}
	h := newTestHostWithChecker(t, 0, hosts, user, 100000, 100, checker)

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff1}})
	require.NoError(t, err)
	require.Nil(t, resp.StateSig, "round 1: blocked")

	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, nil)
	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff2}})
	require.NoError(t, err)
	require.Nil(t, resp.StateSig, "round 2: still blocked")

	diff3 := testutil.SignDiff(t, user, "escrow-1", 3, nil)
	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff3}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig, "round 3: checker allows signing")
}

func TestHost_PayloadMismatch_PromptHash(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	badPayload := defaultPayload()
	badPayload.Prompt = []byte("wrong prompt")
	_, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: badPayload,
	})
	require.ErrorIs(t, err, types.ErrPromptHashMismatch)
}

func TestHost_PayloadMismatch_Params(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	badPayload := defaultPayload()
	badPayload.MaxTokens = 999
	_, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: badPayload,
	})
	require.ErrorIs(t, err, types.ErrPayloadMismatch)
}

func TestHost_PayloadMismatch_InputLengthWorkload(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	largePrompt := []byte(fmt.Sprintf(`{"model":"llama","messages":[{"role":"user","content":"A very large prompt / context goes here..."}],"max_tokens":%d}`, testutil.TestMaxTokens))
	promptHash, err := devshard.CanonicalPromptHash(largePrompt)
	require.NoError(t, err)
	start := &types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  promptHash,
		Model:       "llama",
		InputLength: 0,
		MaxTokens:   testutil.TestMaxTokens,
	}
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_StartInference{StartInference: start}},
	})
	_, err = h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff},
		Nonce: 1,
		Payload: &InferencePayload{
			Prompt:      largePrompt,
			Model:       "llama",
			InputLength: 0,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	})
	require.ErrorIs(t, err, types.ErrPayloadMismatch)
	require.Contains(t, err.Error(), "input_length")
}

func TestHost_PayloadMismatch_MaxTokensWorkload(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	prompt := []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}],"max_tokens":1000}`)
	promptHash, err := devshard.CanonicalPromptHash(prompt)
	require.NoError(t, err)
	start := &types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  promptHash,
		Model:       "llama",
		InputLength: uint64(len(prompt)),
		MaxTokens:   testutil.TestMaxTokens,
	}
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_StartInference{StartInference: start}},
	})
	_, err = h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff},
		Nonce: 1,
		Payload: &InferencePayload{
			Prompt:      prompt,
			Model:       "llama",
			InputLength: uint64(len(prompt)),
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	})
	require.ErrorIs(t, err, types.ErrPayloadMismatch)
	require.Contains(t, err.Error(), "max_tokens")
}

// Test flow:
// 1. Verify a payload declaring max_tokens 0; it fails with ErrPayloadMismatch.
// 2. Verify a payload declaring max_tokens 1; it passes.
func TestVerifyPayloadWorkload_RejectsZeroReservation(t *testing.T) {
	zero := []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}],"max_tokens":0}`)
	zeroCommitment, err := devshard.InspectPromptCommitment(zero, true)
	require.NoError(t, err)
	err = verifyPayloadWorkload(&InferencePayload{
		Prompt:      zero,
		Model:       "llama",
		InputLength: uint64(len(zero)),
		MaxTokens:   0,
	}, zeroCommitment)
	require.ErrorIs(t, err, types.ErrPayloadMismatch)
	require.Contains(t, err.Error(), "below floor")

	short := []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}],"max_tokens":1}`)
	shortCommitment, err := devshard.InspectPromptCommitment(short, true)
	require.NoError(t, err)
	require.NoError(t, verifyPayloadWorkload(&InferencePayload{
		Prompt:      short,
		Model:       "llama",
		InputLength: uint64(len(short)),
		MaxTokens:   1,
	}, shortCommitment))
}

func TestVerifyPayloadPromptShapeUsesSessionVersion(t *testing.T) {
	raw := append([]byte(`{"max_tokens":1,"nested":`), bytes.Repeat([]byte{'['}, 32)...)
	raw = append(raw, '0')
	raw = append(raw, bytes.Repeat([]byte{']'}, 32)...)
	raw = append(raw, '}')
	p := &InferencePayload{Prompt: raw, Model: "llama", InputLength: uint64(len(raw)), MaxTokens: 1}
	committed, err := devshard.InspectPromptCommitment(raw, false)
	require.NoError(t, err)
	require.NoError(t, VerifyPayloadForSession(p, committed.Hash, p.Model, p.InputLength, p.MaxTokens, "v6"))
	require.ErrorIs(t, VerifyPayloadForSession(p, committed.Hash, p.Model, p.InputLength, p.MaxTokens, "v7"), devshard.ErrPromptShape)
}

func TestHost_StoresOwnSignature(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 10000}))

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[0], engine, "escrow-1", group, nil,
		WithGrace(10), WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateSig)

	sigs, err := store.GetSignatures("escrow-1", 1)
	require.NoError(t, err)
	require.Equal(t, resp.StateSig, sigs[0])
}

func TestHost_AccumulateGossipSig(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 10000}))

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[0], engine, "escrow-1", group, nil,
		WithGrace(10), WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateHash)

	sigContent := &types.StateSignatureContent{
		StateRoot: resp.StateHash,
		EscrowId:  "escrow-1",
		Nonce:     1,
	}
	sigData, err := proto.Marshal(sigContent)
	require.NoError(t, err)
	peerSig, err := hosts[1].Sign(sigData)
	require.NoError(t, err)

	err = h.AccumulateGossipSig(1, resp.StateHash, peerSig, 1)
	require.NoError(t, err)

	sigs, err := store.GetSignatures("escrow-1", 1)
	require.NoError(t, err)
	require.Equal(t, peerSig, sigs[1])
}

func TestHost_AccumulateGossipSig_WrongSigner(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 10000}))

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[0], engine, "escrow-1", group, nil,
		WithGrace(10), WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)

	sigContent := &types.StateSignatureContent{
		StateRoot: resp.StateHash,
		EscrowId:  "escrow-1",
		Nonce:     1,
	}
	sigData, err := proto.Marshal(sigContent)
	require.NoError(t, err)
	wrongSig, err := hosts[2].Sign(sigData)
	require.NoError(t, err)

	err = h.AccumulateGossipSig(1, resp.StateHash, wrongSig, 1)
	require.Error(t, err)
	require.Contains(t, err.Error(), "expected")
}

func TestHost_GetSignatures(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 10000}))

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[0], engine, "escrow-1", group, nil,
		WithGrace(10), WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)

	sigs, err := h.GetSignatures(1)
	require.NoError(t, err)
	require.NotEmpty(t, sigs)
	require.NotNil(t, sigs[0], "own sig at slot 0")
}

func TestHost_GetSignatures_NoStorage(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 0, hosts, user, 10000, 10)

	_, err := h.GetSignatures(1)
	require.Error(t, err)
}

func TestHost_FinalizationThreshold(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 10000}))

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[0], engine, "escrow-1", group, nil,
		WithGrace(10), WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateHash)

	last, err := h.LastFinalized()
	require.NoError(t, err)
	require.Equal(t, uint64(0), last, "1 sig should not finalize")

	sigContent := &types.StateSignatureContent{
		StateRoot: resp.StateHash,
		EscrowId:  "escrow-1",
		Nonce:     1,
	}
	sigData, err := proto.Marshal(sigContent)
	require.NoError(t, err)
	sig1, err := hosts[1].Sign(sigData)
	require.NoError(t, err)
	err = h.AccumulateGossipSig(1, resp.StateHash, sig1, 1)
	require.NoError(t, err)

	last, err = h.LastFinalized()
	require.NoError(t, err)
	require.Equal(t, uint64(0), last, "2 sigs should not finalize")

	sig2, err := hosts[2].Sign(sigData)
	require.NoError(t, err)
	err = h.AccumulateGossipSig(1, resp.StateHash, sig2, 2)
	require.NoError(t, err)

	last, err = h.LastFinalized()
	require.NoError(t, err)
	require.Equal(t, uint64(1), last, "3 sigs should finalize nonce 1")
}

func TestHost_LatestNonce(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 0, hosts, user, 10000, 10)

	require.Equal(t, uint64(0), h.LatestNonce())

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)

	require.Equal(t, uint64(1), h.LatestNonce())
}

func TestHost_ExecuteFailure_ReturnsReceiptNoMempool(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)

	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := stub.NewFailingEngine(fmt.Errorf("GPU error"))
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err, "should not return error on engine failure")
	require.NotNil(t, resp.Receipt, "receipt should still be present")
	require.NotNil(t, resp.ExecutionJob, "should have deferred execution job")

	_, execErr := h.RunExecution(context.Background(), resp.ExecutionJob)
	require.Error(t, execErr, "engine failure should propagate")
	mptxs := h.MempoolTxs()
	require.Len(t, mptxs, 1, "mempool should have only MsgConfirmStart")
	require.NotNil(t, mptxs[0].GetConfirmStart())
}

func countMempoolConfirms(txs []*types.DevshardTx, inferenceID uint64) int {
	n := 0
	for _, tx := range txs {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			n++
		}
	}
	return n
}

func signTestReceipt(t *testing.T, signer *signing.Secp256k1Signer, inferenceID uint64, rec types.InferenceRecord, confirmedAt int64) []byte {
	t.Helper()
	data, err := receiptMarshal.Marshal(&types.ExecutorReceiptContent{
		InferenceId: inferenceID,
		PromptHash:  rec.PromptHash,
		Model:       rec.Model,
		InputLength: rec.InputLength,
		MaxTokens:   rec.MaxTokens,
		EscrowId:    "escrow-1",
		StartedAt:   rec.StartedAt,
		ConfirmedAt: confirmedAt,
	})
	require.NoError(t, err)
	sig, err := signer.Sign(data)
	require.NoError(t, err)
	return sig
}

func TestHost_RetryWhilePendingReturnsTheQueuedReceipt(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	startDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	req := HostRequest{Diffs: []types.Diff{startDiff}, Nonce: 1, Payload: defaultPayload()}
	first, err := h.HandleRequest(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, first.Receipt)

	rec, ok := h.sm.GetInference(1)
	require.True(t, ok)
	earlier := first.ConfirmedAt - 30
	queued := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 1,
		ExecutorSig: signTestReceipt(t, hosts[1], 1, rec, earlier),
		ConfirmedAt: earlier,
	}}}
	h.mempool.RemoveIncluded([]*types.DevshardTx{findMempoolConfirm(h.MempoolTxs())})
	h.mempool.Add(MempoolEntry{Tx: queued, ProposedAt: 1})

	retry, err := h.HandleRequest(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, queued.GetConfirmStart().ExecutorSig, retry.Receipt, "a retry while pending returns the queued receipt")
	require.Equal(t, earlier, retry.ConfirmedAt, "retry exposes the queued confirm wall clock")
	require.Equal(t, 1, countMempoolConfirms(h.MempoolTxs(), 1), "a retry must not queue a second ConfirmStart")

	challenge, _, err := h.ChallengeReceipt(context.Background(), 1, defaultPayload(), nil)
	require.NoError(t, err)
	require.Equal(t, retry.Receipt, challenge, "the challenge path hands out the same receipt")
	require.Equal(t, 1, countMempoolConfirms(h.MempoolTxs(), 1))

	landed := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId:       1,
		ExecutorSig:       retry.Receipt,
		ObservedHeight:    retry.ObservedHeight,
		ObservedBlockHash: retry.ObservedBlockHash,
		ConfirmedAt:       retry.ConfirmedAt,
	}}}
	confirmDiff := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{landed})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{confirmDiff}})
	require.NoError(t, err)
	rec, ok = h.sm.GetInference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, rec.Status)
	require.Zero(t, countMempoolConfirms(h.MempoolTxs(), 1), "the landed receipt leaves no ConfirmStart behind")
}

func TestHost_ConfirmWaitsUntilAHeaderExists(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	oracle := &fakeOracle{}
	oracle.setErr(ErrNoChainOracle)
	h, err := NewHost(sm, hosts[1], stub.NewInferenceEngine(), "escrow-1", group, nil, WithChainOracle(oracle))
	require.NoError(t, err)

	startDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	req := HostRequest{Diffs: []types.Diff{startDiff}, Nonce: 1, Payload: defaultPayload()}
	first, err := h.HandleRequest(context.Background(), req)
	require.NoError(t, err)
	require.Nil(t, first.Receipt, "no header and no floor: the confirm waits")
	require.Nil(t, first.ExecutionJob)
	require.Equal(t, observability.ReasonNoReceipt, first.ReceiptReason)
	require.Zero(t, countMempoolConfirms(h.MempoolTxs(), 1))

	oracle.setErr(nil)
	oracle.setHeight(100)
	oracle.setHash([]byte{0xaa})
	second, err := h.HandleRequest(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, second.Receipt)
	require.Equal(t, uint64(100), second.ObservedHeight)
	require.Equal(t, []byte{0xaa}, second.ObservedBlockHash)
	require.NotNil(t, second.ExecutionJob)
}

func TestHost_ReceiptIgnoresPeerImportedConfirmStart(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 10000, 10)

	startDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{startDiff}})
	require.NoError(t, err)

	forged := []byte("not this host's signature")
	h.AddTx(&types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 1,
		ExecutorSig: forged,
	}}})

	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{startDiff}, Nonce: 1, Payload: defaultPayload()})
	require.NoError(t, err)
	require.NotNil(t, resp.Receipt)
	require.NotEqual(t, forged, resp.Receipt, "a gossiped copy must not stand in for this host's receipt")
	own := h.mempool.QueuedConfirmStart(1)
	require.NotNil(t, own)
	require.Equal(t, resp.Receipt, own.ExecutorSig)
}

func TestHost_RunExecutionQueuesFinishForPartialResult(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	responseBody := []byte(`{"events":["data: {\"id\":\"partial\",\"choices\":[]}"]}`)
	responseHash := sha256.Sum256(responseBody)
	engine := &stub.ConfigurableEngine{
		Default: devshard.ExecuteResult{
			ResponseHash: responseHash[:],
			InputTokens:  12,
			OutputTokens: 1,
			ResponseBody: responseBody,
		},
	}
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)

	result, err := h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)
	require.Equal(t, responseBody, result.ResponseBody)

	finishTx := findMempoolFinish(h.MempoolTxs())
	require.NotNil(t, finishTx, "mempool should contain MsgFinishInference")
	finish := finishTx.GetFinishInference()
	require.Equal(t, uint64(1), finish.InferenceId)
	require.Equal(t, responseHash[:], finish.ResponseHash)
	require.Equal(t, uint64(12), finish.InputTokens)
	require.Equal(t, uint64(1), finish.OutputTokens)
}

type countingEngine struct {
	inner *stub.InferenceEngine
	calls int
	last  devshard.ExecuteRequest
}

func (e *countingEngine) Execute(ctx context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	e.calls++
	e.last = req
	return e.inner.Execute(ctx, req)
}

func TestHost_ExecutionPayloadEpoch(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := &countingEngine{inner: stub.NewInferenceEngine()}
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithEpochID(42), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)
	require.Equal(t, uint64(42), resp.ExecutionJob.EpochID)

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)
	require.Equal(t, uint64(42), engine.last.EpochID)
}

func TestHost_SignReceipt_NoDuplicateExecution(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := &countingEngine{inner: stub.NewInferenceEngine()}
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})

	h.mu.Lock()
	h.executing[1] = struct{}{}
	h.mu.Unlock()

	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Receipt, "should return receipt to prove executor alive")
	require.Nil(t, resp.ExecutionJob, "should not produce execution job (already executing)")
	require.Equal(t, 0, engine.calls, "engine should not be called (already executing)")
}

func TestHost_ExecutingCleanup(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := &countingEngine{inner: stub.NewInferenceEngine()}
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)

	h.mu.Lock()
	_, inMap := h.executing[1]
	h.mu.Unlock()
	require.False(t, inMap, "inference ID should be removed from executing after completion")
}

func TestHost_ChallengeReceipt_AlreadyExecuting(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := &countingEngine{inner: stub.NewInferenceEngine()}
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	if resp.ExecutionJob != nil {
		_, _ = h.RunExecution(context.Background(), resp.ExecutionJob)
	}

	h.mu.Lock()
	h.executing[1] = struct{}{}
	h.mu.Unlock()

	receipt, _, err := h.ChallengeReceipt(context.Background(), 1, defaultPayload(), []types.Diff{diff})
	require.NoError(t, err)
	require.NotNil(t, receipt, "should return receipt to prove executor is alive")
	require.Equal(t, 1, engine.calls, "engine should not be called again")
}

func setupChallengeReceiptHost(t *testing.T, engine devshard.InferenceEngine) (*Host, types.Diff) {
	t.Helper()
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	if engine == nil {
		engine = stub.NewInferenceEngine()
	}
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	return h, diff
}

func TestHost_ChallengeReceipt_PublishesConfirmStartToMempool(t *testing.T) {
	h, diff := setupChallengeReceiptHost(t, nil)

	receipt, confirmedAt, err := h.ChallengeReceipt(context.Background(), 1, defaultPayload(), []types.Diff{diff})
	require.NoError(t, err)
	require.NotEmpty(t, receipt, "challenge must return the executor receipt")
	require.NotZero(t, confirmedAt, "challenge must return the receipt timestamp")

	confirmTx := findMempoolConfirm(h.MempoolTxs())
	require.NotNil(t, confirmTx, "challenge receipt must publish MsgConfirmStart for recovery")
	confirm := confirmTx.GetConfirmStart()
	require.Equal(t, uint64(1), confirm.InferenceId)
	require.Equal(t, receipt, confirm.ExecutorSig)
}

func TestHost_ChallengeReceipt_ContextTimeoutStillKeepsConfirmStartInMempool(t *testing.T) {
	engine := newCtxCapturingInferenceEngine()
	h, diff := setupChallengeReceiptHost(t, engine)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type challengeResult struct {
		receipt     []byte
		confirmedAt int64
		err         error
	}
	resultCh := make(chan challengeResult, 1)
	go func() {
		receipt, confirmedAt, err := h.ChallengeReceipt(ctx, 1, defaultPayload(), []types.Diff{diff})
		resultCh <- challengeResult{receipt: receipt, confirmedAt: confirmedAt, err: err}
	}()

	select {
	case <-engine.started:
	case <-time.After(5 * time.Second):
		t.Fatal("execution never started")
	}

	var res challengeResult
	select {
	case res = <-resultCh:
	case <-time.After(5 * time.Second):
		t.Fatal("ChallengeReceipt did not return after starting execution")
	}
	require.NoError(t, res.err)
	require.NotEmpty(t, res.receipt)
	require.NotZero(t, res.confirmedAt)

	cancel()

	confirmTx := findMempoolConfirm(h.MempoolTxs())
	require.NotNil(t, confirmTx, "cancelled challenge context must not drop recovery MsgConfirmStart")
	confirm := confirmTx.GetConfirmStart()
	require.Equal(t, uint64(1), confirm.InferenceId)
	require.Equal(t, res.receipt, confirm.ExecutorSig)

	close(engine.release)
	require.Eventually(t, func() bool {
		return findMempoolFinish(h.MempoolTxs()) != nil
	}, 5*time.Second, 10*time.Millisecond)
}

func TestHost_ChallengeReceipt_AlreadyFinished(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := &countingEngine{inner: stub.NewInferenceEngine()}
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})

	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Receipt)
	require.NotNil(t, resp.ExecutionJob)

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)
	require.Len(t, h.MempoolTxs(), 2, "should have MsgConfirmStart + MsgFinishInference in mempool")

	receipt, _, err := h.ChallengeReceipt(context.Background(), 1, defaultPayload(), []types.Diff{diff})
	require.NoError(t, err)
	require.NotNil(t, receipt, "should return receipt even when finish is in mempool")
	require.Equal(t, 1, engine.calls, "engine should not be called again")
}

type blockingInferenceEngine struct {
	inner   *stub.InferenceEngine
	started chan struct{}
	release chan struct{}
}

func newBlockingInferenceEngine() *blockingInferenceEngine {
	return &blockingInferenceEngine{
		inner:   stub.NewInferenceEngine(),
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
}

func (e *blockingInferenceEngine) Execute(ctx context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	e.started <- struct{}{}
	select {
	case <-e.release:
		return e.inner.Execute(ctx, req)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type ctxCapturingInferenceEngine struct {
	inner   *stub.InferenceEngine
	started chan struct{}
	release chan struct{}

	mu  sync.Mutex
	ctx context.Context
}

func newCtxCapturingInferenceEngine() *ctxCapturingInferenceEngine {
	return &ctxCapturingInferenceEngine{
		inner:   stub.NewInferenceEngine(),
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
}

func (e *ctxCapturingInferenceEngine) Execute(ctx context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	e.mu.Lock()
	e.ctx = ctx
	e.mu.Unlock()
	e.started <- struct{}{}
	<-e.release
	return e.inner.Execute(ctx, req)
}

func (e *ctxCapturingInferenceEngine) executionCtx() context.Context {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ctx
}

func TestHost_ChallengeReceipt_DoesNotBlockOnExecution(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := newBlockingInferenceEngine()
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})

	type challengeResult struct {
		receipt     []byte
		confirmedAt int64
		err         error
	}
	resultCh := make(chan challengeResult, 1)
	go func() {
		receipt, confirmedAt, err := h.ChallengeReceipt(context.Background(), 1, defaultPayload(), []types.Diff{diff})
		resultCh <- challengeResult{receipt: receipt, confirmedAt: confirmedAt, err: err}
	}()

	select {
	case <-engine.started:
	case <-time.After(5 * time.Second):
		t.Fatal("execution never started")
	}

	select {
	case res := <-resultCh:
		require.NoError(t, res.err)
		require.NotNil(t, res.receipt, "receipt must return while execution is still running")
		require.NotZero(t, res.confirmedAt, "receipt must carry confirmed_at")
	case <-time.After(5 * time.Second):
		t.Fatal("ChallengeReceipt blocked on execution instead of returning the receipt")
	}

	close(engine.release)
	require.Eventually(t, func() bool {
		return findMempoolFinish(h.MempoolTxs()) != nil
	}, 5*time.Second, 10*time.Millisecond, "background execution must queue MsgFinishInference")
}

func TestHost_ChallengeReceipt_ExecutionSurvivesRequestCancel(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	engine := newCtxCapturingInferenceEngine()
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, reqID := logging.WithRequestID(ctx, "challenge-1")
	errCh := make(chan error, 1)
	go func() {
		_, _, cErr := h.ChallengeReceipt(ctx, 1, defaultPayload(), []types.Diff{diff})
		errCh <- cErr
	}()

	select {
	case <-engine.started:
	case <-time.After(5 * time.Second):
		t.Fatal("execution never started")
	}
	require.NoError(t, <-errCh)

	execCtx := engine.executionCtx()
	cancel()
	require.NoError(t, execCtx.Err(), "execution context must not observe the request cancellation")

	gotID, ok := logging.RequestID(execCtx)
	require.True(t, ok, "execution context must retain the request id")
	require.Equal(t, reqID, gotID, "detached execution must inherit the request id, not a fresh context")

	deadline, hasDeadline := execCtx.Deadline()
	require.True(t, hasDeadline, "detached execution must carry an execution budget")
	require.WithinDuration(t, time.Now().Add(h.executionBudget()), deadline, time.Minute)

	close(engine.release)
	require.Eventually(t, func() bool {
		return findMempoolFinish(h.MempoolTxs()) != nil
	}, 5*time.Second, 10*time.Millisecond, "background execution must queue MsgFinishInference despite request cancel")
}

func TestHost_ChallengeReceipt_ExecutionBudgetReleasesWedgedInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	config.ExecutionTimeout = 1
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	engine := stub.NewInferenceEngine()
	engine.BlockUntilContextDone = true
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)
	require.Equal(t, time.Second, h.executionBudget())

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})

	ctx, cancel := context.WithCancel(context.Background())
	receipt, _, err := h.ChallengeReceipt(ctx, 1, defaultPayload(), []types.Diff{diff})
	require.NoError(t, err)
	require.NotNil(t, receipt)
	cancel()

	require.Eventually(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, executing := h.executing[1]
		return !executing
	}, 5*time.Second, 20*time.Millisecond, "execution budget must expire and release the dedup guard")
}

func TestHost_ChallengeReceipt_PublishesConfirmStartSoFinishCanApply(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	h, err := NewHost(sm, hosts[1], stub.NewInferenceEngine(), "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	startDiff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	receipt, _, err := h.ChallengeReceipt(context.Background(), 1, defaultPayload(), []types.Diff{startDiff})
	require.NoError(t, err)
	require.NotNil(t, receipt)

	require.Eventually(t, func() bool {
		return findMempoolFinish(h.MempoolTxs()) != nil
	}, 5*time.Second, 10*time.Millisecond, "background execution must queue MsgFinishInference")

	confirmTx := findMempoolConfirm(h.MempoolTxs())
	require.NotNil(t, confirmTx, "challenge path must queue MsgConfirmStart alongside the receipt")
	cs := confirmTx.GetConfirmStart()
	require.Equal(t, uint64(1), cs.InferenceId)
	require.Equal(t, receipt, cs.ExecutorSig, "queued ConfirmStart must carry the receipt that was returned")

	_, _, err = h.ChallengeReceipt(context.Background(), 1, defaultPayload(), nil)
	require.NoError(t, err)
	var confirmCount int
	for _, tx := range h.MempoolTxs() {
		if tx.GetConfirmStart() != nil {
			confirmCount++
		}
	}
	require.Equal(t, 1, confirmCount, "ConfirmStart must be queued once per inference")

	peerSM, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	_, err = peerSM.ApplyDiff(startDiff)
	require.NoError(t, err)
	require.Equal(t, types.StatusPending, peerSM.SnapshotState().Inferences[1].Status)

	settleDiff := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx, findMempoolFinish(h.MempoolTxs())})
	_, err = peerSM.ApplyDiff(settleDiff)
	require.NoError(t, err, "ConfirmStart + FinishInference from the challenge path must apply")
	require.Equal(t, types.StatusFinished, peerSM.SnapshotState().Inferences[1].Status)
}

func TestWarmKey_HostFindsSlotByWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	user := testutil.MustGenerateKey(t)
	executorIdx := 1

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
	}

	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000), state.WithWarmKeyResolver(resolver))
	require.NoError(t, err)

	nonce := uint64(1)
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{testutil.StartTx(1)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", 1, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	nonce++
	confirmTx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	}}}
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{confirmTx})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	warmKeys := sm.WarmKeys()
	require.Equal(t, warmSigner.Address(), warmKeys[uint32(executorIdx)])

	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, warmSigner, engine, "escrow-1", group, nil, WithGrace(10), WithChainOracle(tipOracle()))
	require.NoError(t, err)

	require.True(t, h.SlotIDs()[uint32(executorIdx)], "host should own executor slot via warm key")
	require.Len(t, h.SlotIDs(), 1)
}

type trackingValidationEngine struct {
	mu    sync.Mutex
	calls []devshard.ValidateRequest
	valid bool
}

func (e *trackingValidationEngine) Validate(_ context.Context, req devshard.ValidateRequest) (*devshard.ValidateResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, req)
	e.mu.Unlock()
	return &devshard.ValidateResult{Valid: e.valid}, nil
}

func (e *trackingValidationEngine) getCalls() []devshard.ValidateRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]devshard.ValidateRequest(nil), e.calls...)
}

type blockingValidationEngine struct {
	started     chan struct{}
	release     chan struct{}
	inflight    atomic.Int64
	maxInflight atomic.Int64
}

func newBlockingValidationEngine(totalJobs int) *blockingValidationEngine {
	return &blockingValidationEngine{
		started: make(chan struct{}, totalJobs),
		release: make(chan struct{}),
	}
}

func (e *blockingValidationEngine) Validate(ctx context.Context, _ devshard.ValidateRequest) (*devshard.ValidateResult, error) {
	current := e.inflight.Add(1)
	for {
		maxSeen := e.maxInflight.Load()
		if current <= maxSeen || e.maxInflight.CompareAndSwap(maxSeen, current) {
			break
		}
	}
	e.started <- struct{}{}
	defer e.inflight.Add(-1)

	select {
	case <-e.release:
		return &devshard.ValidateResult{Valid: true}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestHost_NewHostDoesNotStartValidationWorkers(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-lifecycle", config, group, 1_000_000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-lifecycle", user.Address(), config, group, 1_000_000))
	require.NoError(t, err)

	before := countValidationWorkerGoroutines()
	_, err = NewHost(sm, hosts[0], stub.NewInferenceEngine(), "escrow-lifecycle", group, nil,
		WithValidator(stub.NewValidationEngine()))
	require.NoError(t, err)
	require.Equal(t, before, countValidationWorkerGoroutines(), "NewHost must not start validation workers before Start")
}

func TestHost_StartCloseStopsValidationWorkers(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-lifecycle-close", config, group, 1_000_000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-lifecycle-close", user.Address(), config, group, 1_000_000))
	require.NoError(t, err)

	h, err := NewHost(sm, hosts[0], stub.NewInferenceEngine(), "escrow-lifecycle-close", group, nil,
		WithValidator(stub.NewValidationEngine()))
	require.NoError(t, err)

	before := countValidationWorkerGoroutines()
	h.Start()
	require.Eventually(t, func() bool {
		return countValidationWorkerGoroutines() >= before+defaultValidationWorkers
	}, time.Second, 10*time.Millisecond)

	h.Close()
	h.Close()
	require.Eventually(t, func() bool {
		return countValidationWorkerGoroutines() == before
	}, time.Second, 10*time.Millisecond)
}

func TestHost_ValidationTriggersOnFinishedInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := types.SessionConfig{
		RefusalTimeout:   60,
		ExecutionTimeout: 1200,
		TokenPrice:       1,
		VoteThreshold:    1,
		ValidationRate:   10000,
	}
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100000))
	require.NoError(t, err)

	valEngine := &trackingValidationEngine{valid: true}
	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[0], engine, "escrow-1", group, nil,
		WithGrace(10), WithValidator(valEngine), WithEpochID(42))
	require.NoError(t, err)
	h.Start()
	t.Cleanup(h.Close)

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff1}})
	require.NoError(t, err)

	require.Empty(t, valEngine.getCalls(), "should not validate pending inference")

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	confirmTx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	}}}
	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx})

	finishMsg := &types.MsgFinishInference{
		InferenceId:  1,
		ResponseHash: engine.ResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens:  80,
		OutputTokens: 40,
		ExecutorSlot: 1,
		EscrowId:     "escrow-1",
	}
	finishData, err := proto.Marshal(finishMsg)
	require.NoError(t, err)
	finishSig, err := hosts[1].Sign(finishData)
	require.NoError(t, err)
	finishMsg.ProposerSig = finishSig
	finishTx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finishMsg}}
	diff3 := testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{finishTx})

	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff2, diff3}})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return len(valEngine.getCalls()) > 0
	}, 2*time.Second, 10*time.Millisecond, "validation should have been triggered")

	require.Equal(t, uint64(1), valEngine.getCalls()[0].InferenceID)
	require.Equal(t, uint64(42), valEngine.getCalls()[0].EpochID)

	require.Eventually(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, tx := range h.mempool.Txs() {
			if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "MsgValidation should be in mempool")

	diff4 := testutil.SignDiff(t, user, "escrow-1", 4, nil)
	resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff4}})
	require.NoError(t, err)

	var foundValidation bool
	for _, tx := range resp.Mempool {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			foundValidation = true
			require.Equal(t, uint32(0), v.ValidatorSlot)
			require.True(t, v.Valid)
			require.NotNil(t, v.ProposerSig)
			break
		}
	}
	require.True(t, foundValidation, "MsgValidation should be in response mempool")
}

func TestHost_ValidationQueueLimitsConcurrentWorkers(t *testing.T) {
	const totalJobs = defaultValidationWorkers + 5

	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := types.SessionConfig{
		RefusalTimeout:   60,
		ExecutionTimeout: 1200,
		TokenPrice:       1,
		VoteThreshold:    1,
		ValidationRate:   10000,
	}
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-queue", config, group, 1_000_000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-queue", user.Address(), config, group, 1_000_000))
	require.NoError(t, err)

	validator := newBlockingValidationEngine(totalJobs)
	h, err := NewHost(sm, hosts[0], stub.NewInferenceEngine(), "escrow-queue", group, nil,
		WithGrace(100), WithValidator(validator))
	require.NoError(t, err)
	h.Start()
	t.Cleanup(h.Close)

	var diffs []types.Diff
	nonce := uint64(1)
	for i := 0; i < totalJobs; i++ {
		inferenceID := nonce
		diffs = append(diffs, testutil.SignDiff(t, user, "escrow-queue", nonce, []*types.DevshardTx{
			testutil.StartTx(inferenceID),
		}))
		nonce++

		execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-queue", inferenceID,
			testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
		confirmTx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: inferenceID,
			ExecutorSig: execSig,
		}}}
		diffs = append(diffs, testutil.SignDiff(t, user, "escrow-queue", nonce, []*types.DevshardTx{confirmTx}))
		nonce++

		finishMsg := &types.MsgFinishInference{
			InferenceId:  inferenceID,
			ResponseHash: bytes.Repeat([]byte{byte(i)}, 32), ServedHash: testutil.TestServedHash,
			InputTokens:  80,
			OutputTokens: 40,
			ExecutorSlot: 1,
			EscrowId:     "escrow-queue",
		}
		finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsg)
		challengeMsg := &types.MsgValidation{
			InferenceId:   inferenceID,
			ValidatorSlot: 2,
			Valid:         false,
			EscrowId:      "escrow-queue",
		}
		challengeMsg.ProposerSig = testutil.SignProposerTx(t, hosts[2], challengeMsg)
		diffs = append(diffs, testutil.SignDiff(t, user, "escrow-queue", nonce, []*types.DevshardTx{
			{Tx: &types.DevshardTx_FinishInference{FinishInference: finishMsg}},
			{Tx: &types.DevshardTx_Validation{Validation: challengeMsg}},
		}))
		nonce++
	}

	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: diffs})
	require.NoError(t, err)

	for i := 0; i < defaultValidationWorkers; i++ {
		select {
		case <-validator.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected validation worker %d to start", i)
		}
	}

	select {
	case <-validator.started:
		t.Fatalf("validation exceeded worker limit %d", defaultValidationWorkers)
	case <-time.After(100 * time.Millisecond):
	}
	require.LessOrEqual(t, validator.maxInflight.Load(), int64(defaultValidationWorkers))

	close(validator.release)
	require.Eventually(t, func() bool {
		return validator.inflight.Load() == 0
	}, 2*time.Second, 10*time.Millisecond)
}

func TestHost_ReconnectReplaysStoredResponse(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 100000, 100)
	stored := map[uint64][]byte{}
	h.storedResponse = func(_ context.Context, _ string, inferenceID, _ uint64) ([]byte, error) {
		return stored[inferenceID], nil
	}

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)
	require.Nil(t, resp.CachedResponseBody, "first request has nothing stored yet")

	result, err := h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)
	require.NotEmpty(t, result.ResponseBody)
	stored[1] = result.ResponseBody

	resp2, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp2.ExecutionJob, "reconnect should not trigger new execution")
	require.Equal(t, result.ResponseBody, resp2.CachedResponseBody)

	finishTx := findMempoolFinish(h.MempoolTxs())
	require.NotNil(t, finishTx)
	confirmTx := findMempoolConfirm(h.MempoolTxs())
	require.NotNil(t, confirmTx)

	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx})
	diff3 := testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{finishTx})
	_, err = h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff2, diff3},
	})
	require.NoError(t, err)

	resp3, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp3.ExecutionJob)
	require.Nil(t, resp3.Receipt, "a finished inference must not sign another confirm")
	require.Equal(t, result.ResponseBody, resp3.CachedResponseBody, "finish does not drop the stored response")
	require.Nil(t, findMempoolConfirm(h.MempoolTxs()))

	delete(stored, 1)
	resp4, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp4.ExecutionJob)
	require.Nil(t, resp4.CachedResponseBody)
	require.Nil(t, resp4.Receipt)
	require.Equal(t, observability.ReasonInferenceDisappeared, resp4.ReceiptReason)
	require.Nil(t, findMempoolConfirm(h.MempoolTxs()))
}

func TestHost_FirstExecutionSkipsStoredResponseLookup(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 100000, 100)
	lookups := 0
	h.storedResponse = func(_ context.Context, _ string, _, _ uint64) ([]byte, error) {
		lookups++
		return []byte(`{"id":"stored-before-finish"}`), nil
	}

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob, "without a queued finish the host executes")
	require.Nil(t, resp.CachedResponseBody)
	require.NotNil(t, resp.Receipt)
	require.Zero(t, lookups, "the first execution must not read payload storage")
	require.Equal(t, devshard.RecoveryNone, resp.ExecutionJob.Recovery, "a start applied by this request has nothing stored")
	_, executing := h.executing[1]
	require.True(t, executing)
}

func queueTestFinish(h *Host, inferenceID uint64) {
	h.mempool.Add(MempoolEntry{
		Tx: &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: &types.MsgFinishInference{
			InferenceId: inferenceID,
		}}},
		ProposedAt: 1,
	})
}

func TestHost_ReconnectFindsResponseInAdjacentEpoch(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 100000, 100)
	h.epochID = 5
	body := []byte(`{"id":"adjacent"}`)
	var epochs []uint64
	h.storedResponse = func(_ context.Context, _ string, inferenceID, epochID uint64) ([]byte, error) {
		epochs = append(epochs, epochID)
		if inferenceID == 1 && epochID == 4 {
			return body, nil
		}
		return nil, nil
	}
	queueTestFinish(h, 1)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp.ExecutionJob)
	require.Equal(t, body, resp.CachedResponseBody)
	require.NotNil(t, resp.Receipt, "a pending inference still needs its confirm")
	require.Equal(t, []uint64{5, 6, 4}, epochs)
	_, executing := h.executing[1]
	require.False(t, executing, "replay does not claim execution")
}

func TestHost_StoredResponseReadErrorKeepsRequest(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 100000, 100)
	h.storedResponse = func(_ context.Context, _ string, _, _ uint64) ([]byte, error) {
		return nil, fmt.Errorf("payload db down")
	}
	queueTestFinish(h, 1)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err, "a payload read error must not drop the state signature")
	require.NotNil(t, resp.StateSig)
	require.Nil(t, resp.ExecutionJob, "a queued finish must never execute twice")
	require.Nil(t, resp.CachedResponseBody)
	require.Equal(t, observability.ReasonInferenceDisappeared, resp.ReceiptReason)
	_, executing := h.executing[1]
	require.False(t, executing)
}

func TestReplayableStatus(t *testing.T) {
	cases := []struct {
		status       types.InferenceStatus
		finishQueued bool
		want         bool
	}{
		{types.StatusStarted, false, false},
		{types.StatusStarted, true, true},
		{types.StatusFinished, false, true},
		{types.StatusChallenged, false, true},
		{types.StatusValidated, false, true},
		{types.StatusInvalidated, false, true},
		{types.StatusTimedOut, false, false},
		{types.StatusTimedOut, true, false},
	}
	for _, c := range cases {
		require.Equal(t, c.want, replayableStatus(c.status, c.finishQueued), "status %v finish %v", c.status, c.finishQueued)
	}
}

type recoveringEngine struct {
	mu     sync.Mutex
	stored *devshard.ExecuteResult
	modes  []devshard.Recovery
	runs   int
	seen   chan devshard.Recovery
}

func (e *recoveringEngine) Execute(_ context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.modes = append(e.modes, req.Recovery)
	if e.seen != nil {
		e.seen <- req.Recovery
	}
	if req.Recovery != devshard.RecoveryNone && e.stored != nil {
		cp := *e.stored
		return &cp, nil
	}
	if req.Recovery == devshard.RecoveryStoredOnly {
		return nil, devshard.ErrNoStoredResponse
	}
	e.runs++
	body := []byte(`{"id":"fresh"}`)
	h := sha256.Sum256(body)
	return &devshard.ExecuteResult{ResponseHash: h[:], InputTokens: 1, OutputTokens: 1, ResponseBody: body}, nil
}

func newRecoveryTestHost(t *testing.T) (*Host, *signing.Secp256k1Signer, types.Diff) {
	t.Helper()
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 1, hosts, user, 100000, 100)
	h.storedResponse = func(context.Context, string, uint64, uint64) ([]byte, error) { return nil, nil }
	return h, user, testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
}

func TestHost_HeldPendingInferenceRecoversBeforeRunning(t *testing.T) {
	h, _, diff := newRecoveryTestHost(t)
	_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)

	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)
	require.Equal(t, devshard.RecoveryStoredFirst, resp.ExecutionJob.Recovery,
		"an inference held before this request may already have a stored response")
}

func TestHost_StartedInferenceWithoutFinishPublishesStoredFinish(t *testing.T) {
	h, user, diff := newRecoveryTestHost(t)
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)
	confirmTx := findMempoolConfirm(h.MempoolTxs())
	require.NotNil(t, confirmTx)
	h.ReleaseExecution(1)
	h.mempool.RemoveIncluded(h.MempoolTxs())

	confirmDiff := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{confirmDiff}})
	require.NoError(t, err)
	rec, ok := h.sm.GetInference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, rec.Status)

	storedHash := sha256.Sum256([]byte(`{"id":"stored"}`))
	engine := &recoveringEngine{stored: &devshard.ExecuteResult{ResponseHash: storedHash[:], InputTokens: 7, OutputTokens: 3, ResponseBody: []byte(`{"id":"stored"}`)}}
	h.engine = engine

	resp, err = h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff, confirmDiff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.Nil(t, resp.Receipt, "a started inference takes no new confirm")
	require.NotNil(t, resp.ExecutionJob)
	require.Equal(t, devshard.RecoveryStoredOnly, resp.ExecutionJob.Recovery)

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)
	require.Zero(t, engine.runs, "a started inference never runs the model again")
	finish := findMempoolFinish(h.MempoolTxs())
	require.NotNil(t, finish)
	require.Equal(t, storedHash[:], finish.GetFinishInference().ResponseHash)
	require.Equal(t, uint64(7), finish.GetFinishInference().InputTokens)
	require.Equal(t, uint64(3), finish.GetFinishInference().OutputTokens)
}

func TestHost_StartedInferenceWithNothingStoredStaysQuiet(t *testing.T) {
	h, user, diff := newRecoveryTestHost(t)
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	confirmTx := findMempoolConfirm(h.MempoolTxs())
	h.ReleaseExecution(1)
	h.mempool.RemoveIncluded(h.MempoolTxs())
	confirmDiff := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{confirmDiff}})
	require.NoError(t, err)

	engine := &recoveringEngine{}
	h.engine = engine
	resp, err = h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff, confirmDiff}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.ErrorIs(t, err, devshard.ErrNoStoredResponse)
	require.Zero(t, engine.runs)
	require.Nil(t, findMempoolFinish(h.MempoolTxs()))
	_, executing := h.executing[1]
	require.False(t, executing, "the claim is released after a stored-only miss")
}

func TestHost_ChallengeRecoveryFollowsWhetherTheInferenceWasHeld(t *testing.T) {
	for _, c := range []struct {
		name string
		held bool
		want devshard.Recovery
	}{
		{"fresh", false, devshard.RecoveryNone},
		{"held", true, devshard.RecoveryStoredFirst},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, diff := newRecoveryTestHost(t)
			engine := &recoveringEngine{seen: make(chan devshard.Recovery, 1)}
			h.engine = engine
			if c.held {
				_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
				require.NoError(t, err)
			}
			receipt, _, err := h.ChallengeReceipt(context.Background(), 1, defaultPayload(), []types.Diff{diff})
			require.NoError(t, err)
			require.NotNil(t, receipt)
			select {
			case got := <-engine.seen:
				require.Equal(t, c.want, got)
			case <-time.After(2 * time.Second):
				t.Fatal("challenge did not start an execution")
			}
		})
	}
}

func findMempoolConfirm(txs []*types.DevshardTx) *types.DevshardTx {
	for _, tx := range txs {
		if tx.GetConfirmStart() != nil {
			return tx
		}
	}
	return nil
}

func TestAccumulateGossipSig_WarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	user := testutil.MustGenerateKey(t)

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[1].Address(), nil
	}

	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 10000}))

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000), state.WithWarmKeyResolver(resolver))
	require.NoError(t, err)

	nonce := uint64(1)
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{testutil.StartTx(1)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", 1, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	nonce++
	confirmTx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	}}}
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{confirmTx})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	engine := stub.NewInferenceEngine()

	sm2, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000), state.WithWarmKeyResolver(resolver))
	require.NoError(t, err)
	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx})

	h2, err := NewHost(sm2, hosts[0], engine, "escrow-1", group, nil,
		WithGrace(10), WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)

	resp, err := h2.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff1, diff2}})
	require.NoError(t, err)
	require.NotNil(t, resp.StateHash)

	sigContent := &types.StateSignatureContent{
		StateRoot: resp.StateHash,
		EscrowId:  "escrow-1",
		Nonce:     2,
	}
	sigData, err := proto.Marshal(sigContent)
	require.NoError(t, err)
	warmSig, err := warmSigner.Sign(sigData)
	require.NoError(t, err)

	err = h2.AccumulateGossipSig(2, resp.StateHash, warmSig, 1)
	require.NoError(t, err, "warm key signature should be accepted")

	sigs, err := store.GetSignatures("escrow-1", 2)
	require.NoError(t, err)
	require.Equal(t, warmSig, sigs[1])
}

func TestHost_SavesSnapshotOnSettlement(t *testing.T) {
	hostSigner := testutil.MustGenerateKey(t)
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        testutil.RuntimeTestVersion,
		Config:         config,
		Group:          group,
		InitialBalance: 10000,
	}))

	sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	h, err := NewHost(sm, hostSigner, stub.NewInferenceEngine(), "escrow-1", group, nil, WithStorage(store))
	require.NoError(t, err)

	finalizeTx := &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}
	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{finalizeTx})
	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, nil)
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff1, diff2}})
	require.NoError(t, err)
	require.Equal(t, types.PhaseSettlement, h.SnapshotState().Phase)

	require.Eventually(t, func() bool {
		nonce, data, err := store.LoadSnapshot("escrow-1")
		if err != nil || nonce != 2 {
			return false
		}
		state, err := UnmarshalStateSnapshot(data)
		return err == nil && state.Phase == types.PhaseSettlement && state.LatestNonce == 2
	}, time.Second, 10*time.Millisecond)
}

func newExecutorHostWithGossip(t *testing.T) (*Host, []*signing.Secp256k1Signer, *signing.Secp256k1Signer, *recordingPeer) {
	t.Helper()
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 100_000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100_000))
	require.NoError(t, err)

	engine := stub.NewInferenceEngine()
	h, err := NewHost(sm, hosts[1], engine, "escrow-1", group, nil, WithChainOracle(tipOracle()))
	require.NoError(t, err)

	peer := &recordingPeer{}
	g := gossip.NewGossip("escrow-1", 1, []gossip.PeerClient{peer}, h.HostMempool())
	WithGossip(g)(h)

	return h, hosts, user, peer
}

func TestHost_FinishGossipRecovery_TriggersOnMissedDiff(t *testing.T) {
	h, _, user, peer := newExecutorHostWithGossip(t)
	groupSize := uint64(len(h.Group()))
	grace := finishGossipGraceRotations * groupSize

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff1}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob, "host 1 should be the executor")

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)
	require.NotNil(t, findMempoolFinish(h.MempoolTxs()),
		"Finish should be in mempool after RunExecution")

	for nonce := uint64(2); nonce <= 1+grace; nonce++ {
		diff := testutil.SignDiff(t, user, "escrow-1", nonce, nil)
		_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
		require.NoError(t, err)
	}
	assertNoTxsCallFor(t, peer, 50*time.Millisecond)

	crossing := testutil.SignDiff(t, user, "escrow-1", 2+grace, nil)
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{crossing}})
	require.NoError(t, err)

	calls := awaitTxsCall(t, peer, 2*time.Second)
	require.GreaterOrEqual(t, len(calls), 1)

	var found bool
	for _, batch := range calls {
		for _, tx := range batch {
			if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == 1 {
				found = true
			}
		}
	}
	require.True(t, found, "broadcast must include MsgFinishInference for inference 1")
}

func TestHost_FinishGossipRecovery_NoTriggerWhenIncluded(t *testing.T) {
	h, _, user, peer := newExecutorHostWithGossip(t)

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff1}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)

	confirmTx := findMempoolConfirm(h.MempoolTxs())
	finishTxFromMempool := findMempoolFinish(h.MempoolTxs())
	require.NotNil(t, confirmTx)
	require.NotNil(t, finishTxFromMempool)

	diff2 := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{confirmTx})
	diff3 := testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{finishTxFromMempool})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff2, diff3}})
	require.NoError(t, err)

	assertNoTxsCallFor(t, peer, 50*time.Millisecond)
}

func TestHost_FinishGossipRecovery_PeerImportedFinishNotAmplified(t *testing.T) {
	h, _, user, peer := newExecutorHostWithGossip(t)
	groupSize := uint64(len(h.Group()))
	grace := finishGossipGraceRotations * groupSize

	imported := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
		FinishInference: &types.MsgFinishInference{ServedHash: testutil.TestServedHash, InferenceId: 999},
	}}
	h.HostMempool().AddTx(imported)

	for nonce := uint64(1); nonce <= grace+2; nonce++ {
		diff := testutil.SignDiff(t, user, "escrow-1", nonce, nil)
		_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
		require.NoError(t, err)
	}

	assertNoTxsCallFor(t, peer, 50*time.Millisecond)
}

func TestHost_FinishGossipRecovery_StillSignsWithoutWithGrace(t *testing.T) {
	h, _, user, peer := newExecutorHostWithGossip(t)
	require.Nil(t, h.checker, "production-like host must not install StalenessChecker")

	groupSize := uint64(len(h.Group()))
	grace := finishGossipGraceRotations * groupSize

	diff1 := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := h.HandleRequest(context.Background(), HostRequest{
		Diffs: []types.Diff{diff1}, Nonce: 1, Payload: defaultPayload(),
	})
	require.NoError(t, err)
	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
	require.NoError(t, err)

	for nonce := uint64(2); nonce <= 2+grace; nonce++ {
		diff := testutil.SignDiff(t, user, "escrow-1", nonce, nil)
		resp, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
		require.NoError(t, err)
		require.NotNil(t, resp.StateSig, "nonce %d: host must sign without WithGrace", nonce)
	}

	calls := awaitTxsCall(t, peer, 2*time.Second)
	require.NotEmpty(t, calls, "recovery gossip should still fire without WithGrace")
}

func TestHost_ProductionConfig_OmitsWithGrace(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100_000)
	sm, err := state.NewStateMachine("escrow-1", config, group, 100_000, user.Address(), verifier, store)
	require.NoError(t, err)

	h, err := NewHost(sm, hosts[0], stub.NewInferenceEngine(), "escrow-1", group, nil,
		WithStorage(store),
		WithEpochID(7),
	)
	require.NoError(t, err)
	require.Nil(t, h.checker)
}
