package host

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

type blockingRecordObsStore struct {
	*storage.Memory
	entered chan struct{}
	release chan struct{}
}

func (b *blockingRecordObsStore) RecordValidationsAppliedOnce(escrowID string, entries []storage.ValidationObsEntry) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return b.Memory.RecordValidationsAppliedOnce(escrowID, entries)
}

func setupObsHost(t *testing.T, store storage.Storage) (*Host, *signing.Secp256k1Signer, []*signing.Secp256k1Signer) {
	t.Helper()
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
		ValidationRate:   0,
	}
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: "escrow-1", EpochID: 1, Version: testutil.RuntimeTestVersion,
		CreatorAddr: user.Address(), Config: config, Group: group, InitialBalance: 1_000_000,
	}))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 1_000_000, user.Address(), verifier, store)
	require.NoError(t, err)
	h, err := NewHost(sm, hosts[0], stub.NewInferenceEngine(), "escrow-1", group, nil,
		WithStorage(store), WithVerifier(verifier))
	require.NoError(t, err)
	return h, user, hosts
}

func driveToValidation(t *testing.T, h *Host, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer) (*types.DevshardTx, uint64) {
	t.Helper()
	const inferenceID = uint64(1)
	const executorSlot = uint32(1)
	engine := stub.NewInferenceEngine()

	apply := func(nonce uint64, txs []*types.DevshardTx) {
		diff := testutil.SignDiff(t, user, "escrow-1", nonce, txs)
		_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
		require.NoError(t, err)
	}

	apply(1, []*types.DevshardTx{testutil.StartTx(inferenceID)})

	execSig := testutil.SignExecutorReceipt(t, hosts[executorSlot], "escrow-1", inferenceID,
		testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	apply(2, []*types.DevshardTx{{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: inferenceID, ExecutorSig: execSig,
	}}}})

	finishMsg := &types.MsgFinishInference{
		InferenceId:  inferenceID,
		ResponseHash: engine.ResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens:  engine.InputTokens,
		OutputTokens: engine.OutputTokens,
		ExecutorSlot: executorSlot,
		EscrowId:     "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[executorSlot], finishMsg)
	apply(3, []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: finishMsg}}})

	valMsg := &types.MsgValidation{InferenceId: inferenceID, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	valTx := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: valMsg}}
	return valTx, 4
}

func TestHost_ValidationObs_HandleRequestDoesNotBlockOnSlowStore(t *testing.T) {
	store := &blockingRecordObsStore{
		Memory:  storage.NewMemory(),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	defer close(store.release)

	h, user, hosts := setupObsHost(t, store)
	valTx, nonce := driveToValidation(t, h, user, hosts)

	valDiff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{valTx})
	done := make(chan struct{})
	go func() {
		_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{valDiff}})
		require.NoError(t, err)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleRequest blocked on a slow obs store write")
	}

	select {
	case <-store.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("expected the async obs writer to invoke the store")
	}
}

func TestHost_ValidationObs_DropsWhenSaturated(t *testing.T) {
	store := storage.NewMemory()
	h, user, hosts := setupObsHost(t, store)
	valTx, nonce := driveToValidation(t, h, user, hosts)

	h.validationObsInFlight.Store(validationObsInFlightCap)

	valDiff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{valTx})
	done := make(chan struct{})
	go func() {
		_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{valDiff}})
		require.NoError(t, err)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleRequest blocked under obs saturation instead of dropping")
	}

	require.Equal(t, int32(validationObsInFlightCap), h.validationObsInFlight.Load())
	require.Equal(t, uint32(0), obsCompletedForSlot(t, store, "escrow-1", 0))
}
