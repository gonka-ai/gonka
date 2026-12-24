package user

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/internal/testutil"
	"devshard/storage"
)

// Test flow:
//  1. Prepare one inference that brings its prompt's hash and one that brings none.
//  2. Assert the first record carries the hash it was given, unread, and the second the hash of its prompt.
func TestPreparingTakesAHashComputedBeforehand(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	computed, err := devshard.CanonicalPromptHash(testutil.TestPrompt)
	require.NoError(t, err)
	given := make([]byte, len(computed))
	given[0] = 1
	for name, testCase := range map[string]struct{ given, want []byte }{"given": {given, given}, "computed here": {nil, computed}} {
		prepared, err := session.PrepareInferenceFn(func(HostBinding) (InferenceParams, bool, context.Context, error) {
			return InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, PromptHash: testCase.given, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}, false, nil, nil
		})
		require.NoError(t, err, name)
		record, committed := session.StateMachine().Inference(prepared.Nonce())
		require.True(t, committed, name)
		require.Equal(t, testCase.want, record.PromptHash, name)
	}
}
