package inference

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"common/storage/payloads"
	devshardpkg "devshard"
)

const doubleExecutionPrompt = `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`

func doubleExecutionRequest(t *testing.T, epoch uint64) devshardpkg.ExecuteRequest {
	t.Helper()
	canonical, err := devshardpkg.CanonicalizeJSON([]byte(doubleExecutionPrompt))
	if err != nil {
		t.Fatal(err)
	}
	promptHash := sha256.Sum256(canonical)
	return devshardpkg.ExecuteRequest{
		InferenceID: 1, EscrowID: "e", Model: "m",
		Prompt: []byte(doubleExecutionPrompt), PromptHash: promptHash[:],
		EpochID: epoch,
	}
}

func gatedModel(t *testing.T, content string, release <-chan struct{}) mlRequestExecutor {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"` + content + `"},"logprobs":{"content":[{"token":"` + content + `","logprob":-0.25,"top_logprobs":[]}]},"finish_reason":null}]}`,
			`data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
			"data: [DONE]",
		} {
			_, _ = w.Write([]byte(chunk + "\n\n"))
		}
	}))
	t.Cleanup(server.Close)
	return func(ctx context.Context, _ string, body []byte) (*http.Response, error) {
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(string(body)))
		return http.DefaultClient.Do(request)
	}
}

func TestASecondExecutionCommitsTheHashesOfWhatIsStored(t *testing.T) {
	store := &memoryPayloads{}
	const epoch = 5
	req := doubleExecutionRequest(t, epoch)

	release := make(chan struct{})
	close(release)
	if _, err := executeInference(context.Background(), req, store, epoch, gatedModel(t, "first run", release), fixedChainParams{}, true, fixedVocabularySize(0)); err != nil {
		t.Fatalf("first execution: %v", err)
	}
	second, err := executeInference(context.Background(), req, store, epoch, gatedModel(t, "second run", release), fixedChainParams{}, true, fixedVocabularySize(0))
	if err != nil {
		t.Fatalf("second execution: %v", err)
	}

	_, stored, err := store.Retrieve(context.Background(), "e", 1, epoch)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if !strings.Contains(string(stored), "first run") {
		t.Fatalf("the store kept %q, want the first run", stored)
	}
	if err := verifyFetchedPayloadHashes(devshardpkg.ValidateRequest{
		InferenceID:  req.InferenceID,
		PromptHash:   req.PromptHash,
		ResponseHash: second.ResponseHash,
		ServedHash:   second.ServedHash,
	}, []byte(mustCanonical(t, doubleExecutionPrompt)), stored); err != nil {
		t.Fatalf("validators reject the second execution's finish against the stored payload: %v", err)
	}
	if string(second.ServedHash) == string(second.ResponseHash) {
		t.Fatal("the fixture should make the served view differ from the stored bytes")
	}
	if second.InputTokens != 7 || second.OutputTokens != 3 {
		t.Fatalf("usage = %d/%d, want the stored 7/3", second.InputTokens, second.OutputTokens)
	}
}

func TestOverlappingExecutionsAgreeOnTheStoredPayload(t *testing.T) {
	store := &memoryPayloads{}
	const epoch = 5
	req := doubleExecutionRequest(t, epoch)

	firstRelease, secondRelease := make(chan struct{}), make(chan struct{})
	results := make([]*devshardpkg.ExecuteResult, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r, err := executeInference(context.Background(), req, store, epoch, gatedModel(t, "first run", firstRelease), fixedChainParams{}, true, fixedVocabularySize(0))
		if err != nil {
			t.Errorf("first execution: %v", err)
		}
		results[0] = r
		close(secondRelease)
	}()
	go func() {
		defer wg.Done()
		r, err := executeInference(context.Background(), req, store, epoch, gatedModel(t, "second run", secondRelease), fixedChainParams{}, true, fixedVocabularySize(0))
		if err != nil {
			t.Errorf("second execution: %v", err)
		}
		results[1] = r
	}()
	close(firstRelease)
	wg.Wait()
	if results[0] == nil || results[1] == nil {
		t.Fatal("an execution returned no result")
	}
	_, stored, err := store.Retrieve(context.Background(), "e", 1, epoch)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if !strings.Contains(string(stored), "first run") {
		t.Fatalf("the store kept %q, want the first run", stored)
	}
	for i, result := range results {
		if err := verifyFetchedPayloadHashes(devshardpkg.ValidateRequest{
			InferenceID:  req.InferenceID,
			PromptHash:   req.PromptHash,
			ResponseHash: result.ResponseHash,
			ServedHash:   result.ServedHash,
		}, []byte(mustCanonical(t, doubleExecutionPrompt)), stored); err != nil {
			t.Fatalf("validators reject finish %d against the stored payload: %v", i, err)
		}
	}
}

func mustCanonical(t *testing.T, prompt string) string {
	t.Helper()
	canonical, err := devshardpkg.CanonicalizeJSON([]byte(prompt))
	if err != nil {
		t.Fatal(err)
	}
	return string(canonical)
}

func TestALateDetachedRunDoesNotReplaceTheCommittedFilePayload(t *testing.T) {
	store := payloads.NewFileStorage(t.TempDir())
	const epoch = 5
	req := doubleExecutionRequest(t, epoch)

	release := make(chan struct{})
	close(release)
	second, err := executeInference(context.Background(), req, store, epoch, gatedModel(t, "second run", release), fixedChainParams{}, true, fixedVocabularySize(0))
	if err != nil {
		t.Fatalf("reconnect execution: %v", err)
	}
	if _, err := executeInference(context.Background(), req, store, epoch, gatedModel(t, "first run", release), fixedChainParams{}, true, fixedVocabularySize(0)); err != nil {
		t.Fatalf("detached execution: %v", err)
	}

	_, stored, err := store.Retrieve(context.Background(), "e", 1, epoch)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if err := verifyFetchedPayloadHashes(devshardpkg.ValidateRequest{
		InferenceID:  req.InferenceID,
		PromptHash:   req.PromptHash,
		ResponseHash: second.ResponseHash,
		ServedHash:   second.ServedHash,
	}, []byte(mustCanonical(t, doubleExecutionPrompt)), stored); err != nil {
		t.Fatalf("validators reject the committed finish against the stored payload (stored: %q): %v", stored, err)
	}
}
