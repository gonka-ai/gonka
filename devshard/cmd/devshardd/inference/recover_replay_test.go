package inference

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"common/completionapi"

	devshardpkg "devshard"
)

// Test flow:
//  1. Recover a stored stream that carries logprobs, with logprob stripping on.
//  2. Assert the replay drops logprobs, writes one [DONE], and hashes to the served body.
//  3. Recover the same stream with logprob stripping off.
//  4. Assert the replay keeps logprobs and hashes to the stored body.
//  5. Recover pretty JSON whose content contains the text events and a blank line.
//  6. Assert the replay is one data frame and [DONE], and the content text survives.
//  7. Recover a completion that carries an events field beside the message.
//  8. Assert the replay keeps the whole completion as one frame.
func TestRecoverStoredExecutionReplaysAHardenedBody(t *testing.T) {
	stored := storedLogprobStream(t)

	t.Run("forced logprobs", func(t *testing.T) {
		writer, result := recoverStored(t, stored, false)
		if strings.Contains(writer.Body.String(), "logprobs") {
			t.Fatalf("replay leaked logprobs: %s", writer.Body.String())
		}
		if strings.Count(writer.Body.String(), "[DONE]") != 1 {
			t.Fatalf("replay [DONE] count: %q", writer.Body.String())
		}
		assertCommittedHashes(t, stored, result)
		assertReplayHashesTo(t, writer.Body.String(), result.ServedHash)
	})

	t.Run("kept logprobs", func(t *testing.T) {
		writer, result := recoverStored(t, stored, true)
		if !strings.Contains(writer.Body.String(), "logprobs") {
			t.Fatalf("replay dropped requested logprobs: %s", writer.Body.String())
		}
		assertCommittedHashes(t, stored, result)
		if bytes.Equal(result.ServedHash, result.ResponseHash) {
			t.Fatal("stripping logprobs did not change the served hash")
		}
		assertReplayHashesTo(t, writer.Body.String(), result.ResponseHash)
	})

	t.Run("pretty json with events text", func(t *testing.T) {
		document := map[string]any{
			"id": "c",
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": "see \"events\":[\"x\"]\n\n"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
		}
		pretty, err := json.MarshalIndent(document, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		pretty = bytes.Replace(pretty, []byte("\n"), []byte("\n\n"), 1)
		writer, result := recoverStored(t, pretty, false)
		body := writer.Body.String()
		events := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
		if len(events) != 2 {
			t.Fatalf("SSE events = %d, want one data frame and [DONE]: %q", len(events), body)
		}
		if strings.Contains(events[0], "\n") {
			t.Fatalf("a newline split the data frame: %q", events[0])
		}
		if !strings.Contains(events[0], "events") {
			t.Fatalf("replay dropped the events text: %q", events[0])
		}
		assertCommittedHashes(t, pretty, result)
		assertReplayHashesTo(t, body, result.ServedHash)
	})

	t.Run("events field beside the completion", func(t *testing.T) {
		stored, err := json.Marshal(map[string]any{
			"events": []any{`data: {"choices":[{"delta":{"content":"inner"}}]}`},
			"id":     "c",
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": "outer"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		writer, result := recoverStored(t, stored, false)
		body := writer.Body.String()
		events := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
		if len(events) != 2 {
			t.Fatalf("SSE events = %d, want the whole completion as one frame: %q", len(events), body)
		}
		if !strings.Contains(events[0], `"content":"outer"`) || !strings.Contains(events[0], `"events"`) {
			t.Fatalf("replay unwrapped the events field: %q", events[0])
		}
		assertCommittedHashes(t, stored, result)
		assertReplayHashesTo(t, body, result.ServedHash)
	})
}

func storedLogprobStream(t *testing.T) []byte {
	t.Helper()
	stored, err := json.Marshal(completionapi.SerializedStreamedResponse{
		Events: []string{
			`data: {"choices":[{"delta":{"content":"Hi"},"logprobs":{"content":[{"token":"Hi","logprob":-0.1}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
			`data: [DONE]`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func recoverStored(t *testing.T, stored []byte, keepLogprobs bool) (*httptest.ResponseRecorder, *devshardpkg.ExecuteResult) {
	t.Helper()
	store := &memoryPayloads{}
	prompt, err := devshardpkg.CanonicalizeJSON([]byte(recoverPrompt))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Store(context.Background(), "e", 1, 5, prompt, stored); err != nil {
		t.Fatal(err)
	}
	req := recoveryRequest(t, devshardpkg.RecoveryStoredOnly, 5)
	if keepLogprobs {
		off := false
		req.LogprobsOptimizationOverride = &off
	}
	writer := httptest.NewRecorder()
	req.ResponseWriter = writer
	result, err := recoverStoredExecution(context.Background(), req, store, 5)
	if err != nil {
		t.Fatal(err)
	}
	return writer, result
}

func assertCommittedHashes(t *testing.T, stored []byte, result *devshardpkg.ExecuteResult) {
	t.Helper()
	served, err := completionapi.StripForGateway(stored)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(served)
	if string(result.ServedHash) != string(want[:]) {
		t.Fatalf("ServedHash = %x, want %x", result.ServedHash, want[:])
	}
	raw := sha256.Sum256(stored)
	if string(result.ResponseHash) != string(raw[:]) {
		t.Fatalf("ResponseHash = %x, want %x", result.ResponseHash, raw[:])
	}
}

func assertReplayHashesTo(t *testing.T, body string, want []byte) {
	t.Helper()
	hasher := completionapi.NewReceivedResponseHasher()
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if line == "" {
			continue
		}
		hasher.Add(line)
	}
	for _, sum := range hasher.Sums() {
		if bytes.Equal(sum[:], want) {
			return
		}
	}
	t.Fatalf("replayed lines hash to nothing matching %x: %q", want, body)
}
