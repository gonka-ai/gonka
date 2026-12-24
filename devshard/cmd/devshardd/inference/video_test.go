package inference

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"common/chain"
	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/cmd/devshardd/video"
	"devshard/observability"

	"github.com/stretchr/testify/require"
)

const (
	videoRunTime    = time.Minute
	videoPrompt     = `{"model":"m","prompt":"a cat","width":1280,"height":720,"seconds":5,"fps":24,"max_tokens":108000}`
	videoCostTokens = 108_000
)

func videoTestEngine(t *testing.T, node http.Handler, maxRunning int) (*Engine, func() int) {
	t.Helper()
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	nodes := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: "node", Endpoint: server.URL}, nil
		},
	})
	engine, _, freeCredits := creditTestEngine(t, false, nodes, nil)
	stored := &memoryPayloads{}
	engine.payloadStore, engine.payloadRead, engine.chainParams, engine.phase = stored, stored, fixedChainParams{}, new(chain.Phase)
	library, err := video.NewLibrary(t.TempDir(), maxRunning, time.Hour)
	require.NoError(t, err)
	engine.UseVideos(video.NewRunner(library, http.DefaultClient))
	return engine, freeCredits
}

func finishedVideoNode() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/videos", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"video-1","status":"queued"}`)
	})
	mux.HandleFunc("GET /v1/videos/{id}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status":"completed"}`)
	})
	mux.HandleFunc("GET /v1/videos/{id}/content", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "movie")
	})
	mux.HandleFunc("DELETE /v1/videos/{id}", func(http.ResponseWriter, *http.Request) {})
	return mux
}

func runContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), videoRunTime)
	t.Cleanup(cancel)
	return ctx
}

func videoRequest(t *testing.T, relay http.ResponseWriter, recovery devshardpkg.Recovery) devshardpkg.ExecuteRequest {
	t.Helper()
	canonicalPrompt, err := devshardpkg.CanonicalizeJSON([]byte(videoPrompt))
	require.NoError(t, err)
	promptHash := sha256.Sum256(canonicalPrompt)
	return devshardpkg.ExecuteRequest{
		InferenceID: 7, EscrowID: "42", Model: "m", Prompt: []byte(videoPrompt), PromptHash: promptHash[:],
		MaxTokens: videoCostTokens, ResponseWriter: relay, Recovery: recovery,
	}
}

// Test flow:
//  1. Execute a video request and one no host has a place for.
//  2. Assert the finish claims the video's tokens or nothing, and its hashes match the stored and the relayed answer.
//  3. Assert the same nonce sent again rebuilds the same finish from storage, and only a made video earns a validation credit, once.
func TestAVideoIsFinishedLikeAnyInference(t *testing.T) {
	for name, testCase := range map[string]struct {
		maxRunning  int
		wantTokens  uint64
		wantCredits int
		wantRelay   string
	}{
		"made":     {maxRunning: 1, wantTokens: videoCostTokens, wantCredits: 1, wantRelay: `"sha256"`},
		"no place": {maxRunning: 0, wantTokens: 0, wantRelay: `"code":429`},
	} {
		t.Run(name, func(t *testing.T) {
			engine, freeCredits := videoTestEngine(t, finishedVideoNode(), testCase.maxRunning)
			relay := httptest.NewRecorder()

			result, err := engine.Execute(runContext(t), videoRequest(t, relay, devshardpkg.RecoveryNone))
			require.NoError(t, err)
			require.Zero(t, result.InputTokens)
			require.Equal(t, testCase.wantTokens, result.OutputTokens)
			require.Contains(t, relay.Body.String(), testCase.wantRelay)
			require.Contains(t, receivedSums(relay.Body.String()), [32]byte(result.ServedHash))

			for _, recovery := range []devshardpkg.Recovery{devshardpkg.RecoveryStoredFirst, devshardpkg.RecoveryStoredOnly} {
				again, err := engine.Execute(runContext(t), videoRequest(t, httptest.NewRecorder(), recovery))
				require.NoError(t, err)
				require.Equal(t, result.ResponseHash, again.ResponseHash)
				require.Equal(t, result.ServedHash, again.ServedHash)
				require.Equal(t, result.OutputTokens, again.OutputTokens)
				require.Zero(t, again.InputTokens)
			}
			require.Equal(t, testCase.wantCredits, freeCredits())
		})
	}
}

// Test flow:
//  1. Send again the nonce of a video this host never started, as after a lost disk.
//  2. Assert there is no finish, so the host does not answer for a video another replica may still be making.
func TestAVideoStartedElsewhereIsNotStartedAgain(t *testing.T) {
	engine, _ := videoTestEngine(t, finishedVideoNode(), 1)

	_, err := engine.Execute(runContext(t), videoRequest(t, nil, devshardpkg.RecoveryStoredOnly))

	require.ErrorIs(t, err, devshardpkg.ErrNoStoredResponse)
}

// Test flow:
//  1. Validate a finished video and one that was not made, each with an honest and a dishonest claim, and a stored answer that is no video record.
//  2. Assert an honest claim gets no vote, because two runs cannot be compared, and any other gets an invalid one.
//  3. Assert the validator's node is never asked.
func TestAValidatorChecksOnlyWhatAVideoClaims(t *testing.T) {
	const (
		made    = `{"object":"video","model":"m","status":"completed","usage":{"prompt_tokens":0,"completion_tokens":108000}}`
		notMade = `{"object":"video","model":"m","status":"failed","error":{"code":400,"type":"video_error","message":"bad size"}}`
	)
	for name, testCase := range map[string]struct {
		prompt, stored string
		input, output  uint64
		isHonest       bool
	}{
		"made":                        {videoPrompt, made, 0, videoCostTokens, true},
		"not made":                    {videoPrompt, notMade, 0, 0, true},
		"made, overcharged":           {videoPrompt, made, 0, videoCostTokens + 1, false},
		"made, charged for the input": {videoPrompt, made, 1, videoCostTokens, false},
		"not made, charged":           {videoPrompt, notMade, 0, videoCostTokens, false},
		"not made, charged for input": {videoPrompt, notMade, 1, 0, false},
		"made for a refused request":  {strings.Replace(videoPrompt, `"fps":24`, `"fps":0`, 1), made, 0, 0, false},
		"a chat answer":               {videoPrompt, nodeCompletion, 0, videoCostTokens, false},
		"still running":               {videoPrompt, strings.Replace(made, "completed", "in_progress", 1), 0, videoCostTokens, false},
		"broken":                      {videoPrompt, `{"object":"video"`, 0, videoCostTokens, false},
	} {
		t.Run(name, func(t *testing.T) {
			validated := validateStoredClaim(testCase.prompt, testCase.stored, testCase.input, testCase.output, 0, func() (*http.Response, error) {
				return nodeAnswer(http.StatusOK, "application/json", nodeCompletion), nil
			})
			require.Nil(t, validated.replayed)
			if testCase.isHonest {
				require.ErrorIs(t, validated.err, devshardpkg.ErrValidationNotComparable)
				require.Nil(t, validated.verdict)
				return
			}
			require.NoError(t, validated.err)
			require.Equal(t, &devshardpkg.ValidateResult{Reason: falseVideoClaimReason}, validated.verdict)
		})
	}
}

// Test flow:
//  1. Let a host of a video-only model validate a false claim before and after it made a video of its own.
//  2. Assert the check waits for a credit, then votes invalid and leaves the credit for the next one.
func TestAHostOfAVideoModelChecksClaims(t *testing.T) {
	const stored = `{"object":"video","model":"m","status":"completed"}`
	engine, freeCredits := videoTestEngine(t, finishedVideoNode(), 1)
	validator := newFaultTestValidator(10, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(videoPrompt), []byte(stored), nil
	}, nil, nil)
	validator.engine = engine
	falseClaim := faultReq(10)
	falseClaim.Model, falseClaim.OutputTokens = "m", videoCostTokens+1

	_, err := validator.Validate(context.Background(), falseClaim)
	require.ErrorIs(t, err, devshardpkg.ErrValidationDeferred)

	_, err = engine.Execute(runContext(t), videoRequest(t, nil, devshardpkg.RecoveryNone))
	require.NoError(t, err)
	verdict, err := validator.Validate(context.Background(), falseClaim)
	require.NoError(t, err)
	require.Equal(t, &devshardpkg.ValidateResult{Reason: falseVideoClaimReason}, verdict)
	require.Equal(t, 1, freeCredits())
}

// Test flow:
//  1. Cancel a run while its ML node works.
//  2. Assert the node's lock is released all the same.
func TestANodeIsReleasedAfterItsRunIsCancelled(t *testing.T) {
	released := make(chan string, 1)
	nodes := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: "node", Endpoint: "http://node"}, nil
		},
		releaseFunc: func(_ context.Context, request *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
			released <- request.LockId
			return &nmgen.ReleaseMLNodeResponse{}, nil
		},
	})
	engine, _, _ := creditTestEngine(t, false, nodes, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err := engine.doWithLockedNode(ctx, observability.PathExecute, "m", "e", func(string) (*http.Response, error) {
		cancel()
		return nil, ctx.Err()
	})

	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, released, 1)
	require.Equal(t, "lock", <-released)
}
