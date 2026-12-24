package inference

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"common/storage/payloads"
	devshardpkg "devshard"
	"devshard/cmd/devshardd/video"

	"github.com/stretchr/testify/require"
)

type memoryPayloads struct {
	mu    sync.Mutex
	rows  map[uint64][2][]byte
	reads []uint64
	err   error
}

// Store keeps the first payload per epoch and reports a conflict, as Postgres does.
func (m *memoryPayloads) Store(_ context.Context, _ string, _, epochID uint64, prompt, response []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows == nil {
		m.rows = map[uint64][2][]byte{}
	}
	if _, exists := m.rows[epochID]; exists {
		return payloads.ErrAlreadyStored
	}
	m.rows[epochID] = [2][]byte{prompt, response}
	return nil
}

func (m *memoryPayloads) Retrieve(_ context.Context, _ string, _, epochID uint64) ([]byte, []byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads = append(m.reads, epochID)
	if m.err != nil {
		return nil, nil, m.err
	}
	row, ok := m.rows[epochID]
	if !ok {
		return nil, nil, payloads.ErrNotFound
	}
	return row[0], row[1], nil
}

const recoverPrompt = `{"messages":[{"content":"hi","role":"user"}],"model":"m","stream":true}`

func streamedExecution(t *testing.T, store PayloadStore, epoch uint64) *devshardpkg.ExecuteResult {
	t.Helper()
	chunks := []string{
		`data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}`,
		`data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
		"data: [DONE]",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range chunks {
			_, _ = w.Write([]byte(chunk + "\n\n"))
		}
	}))
	defer server.Close()
	result, err := executeInference(context.Background(),
		devshardpkg.ExecuteRequest{InferenceID: 1, EscrowID: "e", Model: "m", Prompt: []byte(recoverPrompt)},
		store, epoch,
		func(ctx context.Context, _ string, body []byte) (*http.Response, error) {
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(string(body)))
			return http.DefaultClient.Do(request)
		},
		fixedChainParams{}, true, fixedVocabularySize(0))
	if err != nil {
		t.Fatalf("executeInference: %v", err)
	}
	return result
}

func recoveryRequest(t *testing.T, mode devshardpkg.Recovery, escrowEpoch uint64) devshardpkg.ExecuteRequest {
	t.Helper()
	canonical, err := devshardpkg.CanonicalizeJSON([]byte(recoverPrompt))
	if err != nil {
		t.Fatal(err)
	}
	promptHash := sha256.Sum256(canonical)
	return devshardpkg.ExecuteRequest{
		InferenceID: 1, EscrowID: "e", Model: "m",
		Prompt: []byte(recoverPrompt), PromptHash: promptHash[:],
		EpochID: escrowEpoch, Recovery: mode,
	}
}

func TestRecoveryRebuildsTheResultTheFirstExecutionCommitted(t *testing.T) {
	store := &memoryPayloads{}
	original := streamedExecution(t, store, 6)

	req := recoveryRequest(t, devshardpkg.RecoveryStoredFirst, 5)
	writer := httptest.NewRecorder()
	req.ResponseWriter = writer
	ran := false
	result, err := executeWithRecovery(context.Background(), req, store, 6, func(context.Context) (*devshardpkg.ExecuteResult, error) {
		ran = true
		return nil, errors.New("the model must not run")
	})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if ran {
		t.Fatal("a stored response must not run the model again")
	}
	if string(result.ResponseHash) != string(original.ResponseHash) {
		t.Fatal("the recovered hash differs from the one the first execution committed")
	}
	if len(result.ServedHash) != sha256.Size || string(result.ServedHash) != string(original.ServedHash) {
		t.Fatalf("recovered served hash %x, first execution %x: checkFinishLocked needs both hashes", result.ServedHash, original.ServedHash)
	}
	if result.InputTokens != original.InputTokens || result.OutputTokens != original.OutputTokens {
		t.Fatalf("recovered usage %d/%d, first execution %d/%d", result.InputTokens, result.OutputTokens, original.InputTokens, original.OutputTokens)
	}
	if got := store.reads; len(got) != 2 || got[0] != 5 || got[1] != 6 {
		t.Fatalf("epochs read %v, want [5 6]", got)
	}
	streamed := writer.Body.String()
	if !strings.Contains(streamed, `"content":"Hi"`) || !strings.HasSuffix(streamed, "data: [DONE]\n\n") {
		t.Fatalf("the stored response was not replayed as SSE: %q", streamed)
	}
	if strings.Count(streamed, "[DONE]") != 1 {
		t.Fatalf("replay must end with exactly one [DONE]: %q", streamed)
	}
}

type goneWriter struct{ header http.Header }

func (w *goneWriter) Header() http.Header       { return w.header }
func (w *goneWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }
func (w *goneWriter) WriteHeader(int)           {}

func TestRecoveryFinishesWhenTheStoredResponseCannotBeRelayed(t *testing.T) {
	store := &memoryPayloads{}
	original := streamedExecution(t, store, 5)

	req := recoveryRequest(t, devshardpkg.RecoveryStoredFirst, 5)
	req.ResponseWriter = &goneWriter{header: http.Header{}}
	result, err := executeWithRecovery(context.Background(), req, store, 5, func(context.Context) (*devshardpkg.ExecuteResult, error) {
		t.Fatal("a stored response must not run the model again")
		return nil, nil
	})
	if err != nil {
		t.Fatalf("a relay failure must not fail a stored execution: %v", err)
	}
	if result == nil || string(result.ResponseHash) != string(original.ResponseHash) {
		t.Fatal("the stored result is still returned so the Finish is queued")
	}
}

func TestRecoveryRunsTheModelOnlyWhenNothingIsStored(t *testing.T) {
	store := &memoryPayloads{}
	want := &devshardpkg.ExecuteResult{ResponseHash: []byte("fresh")}

	got, err := executeWithRecovery(context.Background(), recoveryRequest(t, devshardpkg.RecoveryStoredFirst, 5), store, 5,
		func(context.Context) (*devshardpkg.ExecuteResult, error) { return want, nil })
	if err != nil || got != want {
		t.Fatalf("stored-first miss must run the model: %v %v", got, err)
	}

	_, err = executeWithRecovery(context.Background(), recoveryRequest(t, devshardpkg.RecoveryStoredOnly, 5), store, 5,
		func(context.Context) (*devshardpkg.ExecuteResult, error) {
			t.Fatal("stored-only must not run the model")
			return nil, nil
		})
	if !errors.Is(err, devshardpkg.ErrNoStoredResponse) {
		t.Fatalf("stored-only miss: %v", err)
	}

	store.reads = nil
	got, err = executeWithRecovery(context.Background(), recoveryRequest(t, devshardpkg.RecoveryNone, 5), store, 5,
		func(context.Context) (*devshardpkg.ExecuteResult, error) { return want, nil })
	if err != nil || got != want || len(store.reads) != 0 {
		t.Fatalf("no recovery must not read storage: reads=%v err=%v", store.reads, err)
	}
}

func TestRecoveryFailsClosed(t *testing.T) {
	failing := &memoryPayloads{err: errors.New("db down")}
	_, err := executeWithRecovery(context.Background(), recoveryRequest(t, devshardpkg.RecoveryStoredFirst, 5), failing, 5,
		func(context.Context) (*devshardpkg.ExecuteResult, error) {
			t.Fatal("a failed read must not run the model")
			return nil, nil
		})
	if err == nil {
		t.Fatal("a failed read must fail the execution")
	}

	store := &memoryPayloads{}
	streamedExecution(t, store, 5)
	req := recoveryRequest(t, devshardpkg.RecoveryStoredFirst, 5)
	req.PromptHash = []byte("another prompt")
	_, err = executeWithRecovery(context.Background(), req, store, 5,
		func(context.Context) (*devshardpkg.ExecuteResult, error) {
			t.Fatal("a stored row for another prompt must not run the model")
			return nil, nil
		})
	if err == nil {
		t.Fatal("a stored prompt that does not match the inference must fail")
	}
}

func TestRecoveryEpochs(t *testing.T) {
	for _, c := range []struct {
		escrow, phase uint64
		want          []uint64
	}{
		{5, 5, []uint64{5, 6, 4}},
		{5, 6, []uint64{5, 6, 4}},
		{5, 8, []uint64{5, 6, 8, 4}},
		{0, 0, []uint64{0, 1}},
	} {
		got := recoveryEpochs(c.escrow, c.phase)
		if len(got) != len(c.want) {
			t.Fatalf("recoveryEpochs(%d, %d) = %v, want %v", c.escrow, c.phase, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("recoveryEpochs(%d, %d) = %v, want %v", c.escrow, c.phase, got, c.want)
			}
		}
	}
}

// Test flow:
//  1. Store a streamed chat, a video and a video the node refused, the way their first runs do.
//  2. Recover each with the prompt's hash and no prompt.
//  3. Assert the hashes and the tokens of the first run, and that no node was asked again.
func TestAStoredResponseIsRecoveredWithoutThePrompt(t *testing.T) {
	withoutPrompt := func(req devshardpkg.ExecuteRequest) devshardpkg.ExecuteRequest {
		req.Prompt, req.ResponseWriter = nil, nil
		return req
	}
	for name, firstRun := range map[string]func(t *testing.T) (*Engine, *devshardpkg.ExecuteResult, devshardpkg.ExecuteRequest){
		"chat": func(t *testing.T) (*Engine, *devshardpkg.ExecuteResult, devshardpkg.ExecuteRequest) {
			engine, _ := videoTestEngine(t, http.NotFoundHandler())
			result := streamedExecution(t, engine.payloadStore, 5)
			return engine, result, recoveryRequest(t, devshardpkg.RecoveryStoredOnly, 5)
		},
		"video": func(t *testing.T) (*Engine, *devshardpkg.ExecuteResult, devshardpkg.ExecuteRequest) {
			engine, _ := videoTestEngine(t, finishedVideoNode())
			result, err := engine.Execute(runContext(t), videoRequest(t, nil, devshardpkg.RecoveryNone))
			require.NoError(t, err)
			require.EqualValues(t, videoCostTokens, result.OutputTokens)
			return engine, result, videoRequest(t, nil, devshardpkg.RecoveryStoredOnly)
		},
		"failed video": func(t *testing.T) (*Engine, *devshardpkg.ExecuteResult, devshardpkg.ExecuteRequest) {
			engine, _ := videoTestEngine(t, videoNode(func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadRequest) }))
			result, err := engine.Execute(runContext(t), videoRequest(t, nil, devshardpkg.RecoveryNone))
			require.NoError(t, err)
			require.Zero(t, result.OutputTokens)
			return engine, result, videoRequest(t, nil, devshardpkg.RecoveryStoredOnly)
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine, first, req := firstRun(t)
			engine.mlClient = nil

			again, err := engine.Execute(runContext(t), withoutPrompt(req))

			require.NoError(t, err)
			require.Equal(t, first.ResponseHash, again.ResponseHash)
			require.Equal(t, first.ServedHash, again.ServedHash)
			require.Equal(t, first.InputTokens, again.InputTokens)
			require.Equal(t, first.OutputTokens, again.OutputTokens)
		})
	}
}

// Test flow:
//  1. Ask for a result without the prompt when nothing is stored, when the stored prompt is another one, and when the request has no prompt hash.
//  2. Assert each fails, only the first as nothing stored, and the host keeps no video job for it.
func TestARecoveryWithoutThePromptProvesTheStoredBytes(t *testing.T) {
	for name, testCase := range map[string]struct {
		isStored        bool
		promptHash      []byte
		isNothingStored bool
	}{
		"nothing stored": {promptHash: []byte("hash"), isNothingStored: true},
		"another prompt": {isStored: true, promptHash: []byte("another prompt")},
		"no prompt hash": {isStored: true},
	} {
		t.Run(name, func(t *testing.T) {
			engine, _ := videoTestEngine(t, http.NotFoundHandler())
			library, err := video.NewLibrary(t.TempDir())
			require.NoError(t, err)
			engine.UseVideos(video.NewRunner(library, http.DefaultClient))
			if testCase.isStored {
				streamedExecution(t, engine.payloadStore, 5)
			}

			result, err := engine.Execute(runContext(t), devshardpkg.ExecuteRequest{
				InferenceID: 1, EscrowID: "e", EpochID: 5, PromptHash: testCase.promptHash, Recovery: devshardpkg.RecoveryStoredOnly,
			})

			require.Nil(t, result)
			require.Error(t, err)
			require.Equal(t, testCase.isNothingStored, errors.Is(err, devshardpkg.ErrNoStoredResponse))
			_, err = library.State("e", 1)
			require.ErrorIs(t, err, video.ErrNotFound)
		})
	}
}
