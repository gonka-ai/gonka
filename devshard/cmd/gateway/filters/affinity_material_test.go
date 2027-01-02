package filters

import (
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func normalizeForAffinity(t *testing.T, body string, enabled bool) AffinityMaterial {
	t.Helper()
	result, err := NormalizeRequest([]byte(body), Options{DefaultMaxTokens: 3072, MaxTokensCap: 4096, RoutedModel: "model-a", Affinity: enabled})
	require.NoError(t, err)
	return result.Affinity
}

// Test flow:
//  1. Normalize a body carrying a `prompt_cache_key`, at top level and inside `extra_body`, with the mode on.
//  2. Assert the key is read although the pipeline strips the field, and no leading messages are read beside it.
//  3. Normalize the same body with the mode off and assert nothing is read.
func TestThePromptCacheKeyIsReadBeforeTheStrip(t *testing.T) {
	top := `{"model":"model-a","prompt_cache_key":"session-1","messages":[{"role":"user","content":"hi"}]}`
	wrapped := `{"model":"model-a","extra_body":{"prompt_cache_key":"session-1"},"messages":[{"role":"user","content":"hi"}]}`

	for _, body := range []string{top, wrapped} {
		material := normalizeForAffinity(t, body, true)
		require.Equal(t, "session-1", material.PromptCacheKey)
		require.Empty(t, material.LeadingMessages)
	}
	require.Equal(t, AffinityMaterial{}, normalizeForAffinity(t, top, false))
}

// Test flow:
//  1. Normalize a body with a system prompt, a first user message, an assistant reply and a second user message, and no cache key.
//  2. Assert the leading messages hold the system prompt and the first user message only.
//  3. Normalize the same conversation one turn later and assert the leading messages are byte-identical.
//  4. Normalize a body whose system prompt is over the cap and assert the leading messages are cut at it.
func TestTheLeadingMessagesAreTheSystemPromptAndTheFirstUserMessage(t *testing.T) {
	turnOne := `{"model":"model-a","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"first"}]}`
	turnTwo := `{"model":"model-a","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"second"}]}`

	first := normalizeForAffinity(t, turnOne, true)
	second := normalizeForAffinity(t, turnTwo, true)

	require.Empty(t, first.PromptCacheKey)
	require.Contains(t, string(first.LeadingMessages), "be brief")
	require.Contains(t, string(first.LeadingMessages), "first")
	require.NotContains(t, string(first.LeadingMessages), "second")
	require.Equal(t, first.LeadingMessages, second.LeadingMessages, "the next turn of a conversation must key to the same entry")

	huge := `{"model":"model-a","messages":[{"role":"system","content":"` + strings.Repeat("x", 2*MaxAffinityLeadingBytes) + `"},{"role":"user","content":"hi"}]}`
	require.Len(t, normalizeForAffinity(t, huge, true).LeadingMessages, MaxAffinityLeadingBytes)
}

// Test flow:
//  1. Read a `prompt_cache_key` of exactly the cap: expect it whole.
//  2. Read one over the cap: expect it cut at the cap, in memory of its own, so the client's string is not kept alive by it.
func TestALongPromptCacheKeyIsCutAtTheCap(t *testing.T) {
	atCap := strings.Repeat("k", MaxAffinityLeadingBytes)
	require.Equal(t, atCap, readPromptCacheKey(&Document{raw: map[string]any{"prompt_cache_key": atCap}}))

	long := atCap + "tail"
	key := readPromptCacheKey(&Document{raw: map[string]any{"prompt_cache_key": long}})
	require.Equal(t, atCap, key)
	require.NotSame(t, unsafe.StringData(long), unsafe.StringData(key))
}

// Test flow:
//  1. Build documents whose first message is far over the cap: in one string of `<`, which encodes to six bytes each, in many content parts, and in one member name.
//  2. Read the leading messages of each: expect them cut at the cap, in a buffer of a few caps at most, allocating a small part of the message.
func TestALongLeadingMessageIsNotEncodedWhole(t *testing.T) {
	const longBytes = 8 << 20
	parts := make([]any, 60_000)
	for index := range parts {
		parts[index] = map[string]any{"type": "text", "text": strings.Repeat("<", longBytes/len(parts))}
	}
	for name, message := range map[string]map[string]any{
		"one string":  {"role": "user", "content": strings.Repeat("<", longBytes)},
		"many parts":  {"role": "user", "content": parts},
		"member name": {"role": "user", strings.Repeat("<", longBytes): "x"},
	} {
		t.Run(name, func(t *testing.T) {
			document := &Document{raw: map[string]any{"messages": []any{message}}}

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			leading := leadingMessages(document)
			runtime.ReadMemStats(&after)
			require.Len(t, leading, MaxAffinityLeadingBytes)
			assert.LessOrEqual(t, cap(leading), 4*MaxAffinityLeadingBytes)
			assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(longBytes/2))
		})
	}
}
