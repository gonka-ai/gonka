package registry

import (
	"errors"
	"testing"
	"testing/synctest"

	"devshard/cmd/gateway/scheduler"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/user"
)

type storeWithDurabilityFailure struct {
	*storage.Memory
	failure error
}

func (s *storeWithDurabilityFailure) RequireDurableCommits(string) error {
	return s.failure
}

// Test flow:
//  1. Attach a completion journal to a session whose memory store fails only when enabling durable commits.
//  2. Verify that an ordinary request returns the setup error and ordinary finalization remains pending.
//  3. Require the same error for a ghost and verify that neither attempt spends a nonce or reserves funds.
func TestAdvanceRejectsGhostsWhenDurableCommitsFail(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			initialBalance = 1_000_000
			model          = "qwen"
		)
		group := testutil.MakeGroup([]*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)})
		config := testutil.DefaultConfig(len(group))
		creator := testutil.MustGenerateKey(t)
		verifier := signing.NewSecp256k1Verifier()
		store := &storeWithDurabilityFailure{
			Memory:  testutil.MustMemoryStore(t, liveEscrowID, creator.Address(), config, group, initialBalance),
			failure: errors.New("durable commits unavailable"),
		}
		machine, err := state.NewStateMachine(liveEscrowID, config, group, initialBalance, creator.Address(), verifier, store)
		if err != nil {
			t.Fatalf("NewStateMachine(%s) = %v, want nil", liveEscrowID, err)
		}
		session, err := user.NewSession(machine, creator, liveEscrowID, group, make([]user.HostClient, len(group)), verifier, user.WithStorage(store))
		if err != nil {
			t.Fatalf("NewSession(%s) = %v, want nil", liveEscrowID, err)
		}
		t.Cleanup(func() { _ = session.Close() })
		session.SetInferenceCompletionStore(&memoryCompletions{entries: map[uint64]user.InferenceCompletion{}})
		handle := NewSessionHandle(session, machine)
		stream := newNonceStream(handle, model, fixedClock())
		nonce, balance := stream.LatestNonce(), stream.Balance()

		prepared, err := stream.Advance(func(scheduler.HostBinding) scheduler.NonceIntent {
			return scheduler.NonceIntent{Commit: true, Params: user.InferenceParams{
				Model: model, Prompt: testutil.TestPrompt, InputLength: uint64(len(testutil.TestPrompt)), MaxTokens: testutil.TestMaxTokens,
			}}
		})
		if prepared != nil || !errors.Is(err, store.failure) {
			t.Fatalf("Advance(ordinary) = (%v, %v), want (nil, %v)", prepared, err, store.failure)
		}
		if err := handle.Finalize(t.Context()); !errors.Is(err, user.ErrInferenceCompletionPending) {
			t.Fatalf("Finalize(%s) = %v, want %v", liveEscrowID, err, user.ErrInferenceCompletionPending)
		}
		if stream.LatestNonce() != nonce || stream.Balance() != balance {
			t.Fatalf("Advance(ordinary) = nonce %d balance %d, want nonce %d balance %d", stream.LatestNonce(), stream.Balance(), nonce, balance)
		}

		prepared, err = stream.Advance(func(scheduler.HostBinding) scheduler.NonceIntent {
			return scheduler.NonceIntent{Commit: true, Ghost: true}
		})
		if prepared != nil || !errors.Is(err, store.failure) {
			t.Errorf("Advance(ghost) = (prepared %t, %v), want (prepared false, %v)", prepared != nil, err, store.failure)
		}
		if got := stream.LatestNonce(); got != nonce {
			t.Errorf("LatestNonce() = %d, want %d", got, nonce)
		}
		if got := stream.Balance(); got != balance {
			t.Errorf("Balance() = %d, want %d", got, balance)
		}
	})
}
