package inference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"common/chain"
	mlnodeclient "common/nodemanager"
	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/cmd/devshardd/video"
	"devshard/observability"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	videoRunTime    = time.Minute
	videoPrompt     = `{"model":"m","prompt":"a cat","width":1280,"height":720,"seconds":5,"fps":24,"max_tokens":108000}`
	videoCostTokens = 108_000
	committedVideo  = `{"id":"c0de","status":"completed","request":{"prompt":"a cat","model":"m","seconds":"5","size":"1280x720","fps":24.0,"aspect_ratio":"16:9","num_outputs_per_prompt":1,"seed":7},"commitment":{"id":"c0de","root":"beef"},"seconds":186.2}`
)

func videoTestEngine(t *testing.T, node http.Handler) (*Engine, func() int) {
	t.Helper()
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	return videoTestEngineOn(t, startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: "node", Endpoint: server.URL}, nil
		},
	}), nil)
}

func videoTestEngineOn(t *testing.T, nodes *mlnodeclient.Client, known *mlnodeclient.Manager) (*Engine, func() int) {
	t.Helper()
	engine, _, freeCredits := creditTestEngine(t, false, nodes, known)
	stored := &memoryPayloads{}
	engine.payloadStore, engine.payloadRead, engine.chainParams, engine.phase = stored, stored, fixedChainParams{}, new(chain.Phase)
	library, err := video.NewLibrary(t.TempDir())
	require.NoError(t, err)
	engine.UseVideos(video.NewRunner(library, NewNoRedirectClient(0)))
	return engine, freeCredits
}

func finishedVideoNode() http.Handler {
	return videoNode(func(w http.ResponseWriter) { _, _ = io.WriteString(w, committedVideo) })
}

func videoNode(create func(http.ResponseWriter)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/videos/committed", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		create(w)
	})
	mux.HandleFunc("GET /v1/videos/committed/c0de", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, committedVideo) })
	mux.HandleFunc("GET /v1/videos/committed/c0de/content", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "movie")
	})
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
//  1. Execute a video request and one the node refuses.
//  2. Assert the finish claims the video's tokens or nothing, and its hashes match the stored and the relayed answer.
//  3. Assert the same nonce sent again rebuilds the same finish from storage, and only a made video earns a validation credit, once.
func TestAVideoIsFinishedLikeAnyInference(t *testing.T) {
	for name, testCase := range map[string]struct {
		node        http.Handler
		wantTokens  uint64
		wantCredits int
		wantRelay   string
	}{
		"made":    {node: finishedVideoNode(), wantTokens: videoCostTokens, wantCredits: 1, wantRelay: `"sha256"`},
		"refused": {node: videoNode(func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadRequest) }), wantRelay: `"code":400`},
	} {
		t.Run(name, func(t *testing.T) {
			engine, freeCredits := videoTestEngine(t, testCase.node)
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
//  1. Execute a video request on a host with two nodes, once with the node manager's locks and once with it out of reach. The first call is answered 502, is cut off, or is answered 503.
//  2. Assert a 502 and a cut connection end the video at no cost after exactly one call, a 503 leaves it to the second node, and every node that failed is given back as failed.
//  3. Assert the stored record rebuilds the same hashes and a validator finds its claim honest.
func TestAVideoMovesToAnotherNodeOnlyWhenNoneWasBegun(t *testing.T) {
	const model = "m"
	for name, testCase := range map[string]struct {
		firstAnswer func(t *testing.T, w http.ResponseWriter)
		wantCalls   int32
		wantTokens  uint64
		wantRelease []nmgen.ReleaseOutcome
	}{
		"502": {func(_ *testing.T, w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, 1, 0, []nmgen.ReleaseOutcome{nmgen.ReleaseOutcome_TRANSPORT_ERROR}},
		"cut off": {func(t *testing.T, w http.ResponseWriter) {
			connection, _, err := w.(http.Hijacker).Hijack()
			if assert.NoError(t, err) {
				_ = connection.Close()
			}
		}, 1, 0, []nmgen.ReleaseOutcome{nmgen.ReleaseOutcome_TRANSPORT_ERROR}},
		"503": {func(_ *testing.T, w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, 2, videoCostTokens, []nmgen.ReleaseOutcome{nmgen.ReleaseOutcome_TRANSPORT_ERROR, nmgen.ReleaseOutcome_SUCCESS}},
	} {
		for _, isManagerUp := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, node manager up %t", name, isManagerUp), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(videoNode(func(w http.ResponseWriter) {
					if calls.Add(1) == 1 {
						testCase.firstAnswer(t, w)
						return
					}
					_, _ = io.WriteString(w, committedVideo)
				}))
				t.Cleanup(server.Close)
				known := mlnodeclient.NewManager(time.Hour)
				known.Observe(model, "node-0", server.URL)
				known.Observe(model, "node-1", server.URL)
				var released []nmgen.ReleaseOutcome
				nodes := startEngineMLClient(t, &engineMockNM{
					releaseFunc: func(_ context.Context, req *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
						released = append(released, req.Outcome)
						return &nmgen.ReleaseMLNodeResponse{}, nil
					},
					acquireFunc: func(_ context.Context, _ *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
						if !isManagerUp {
							return nil, status.Error(codes.Unavailable, "down")
						}
						return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: fmt.Sprintf("node-%d", calls.Load()), Endpoint: server.URL}, nil
					},
				})
				engine, _ := videoTestEngineOn(t, nodes, known)

				result, err := engine.Execute(runContext(t), videoRequest(t, nil, devshardpkg.RecoveryNone))

				require.NoError(t, err)
				require.Equal(t, testCase.wantCalls, calls.Load())
				require.Equal(t, testCase.wantTokens, result.OutputTokens)
				if isManagerUp {
					require.Equal(t, testCase.wantRelease, released)
				}
				rebuilt, err := resultFromStoredResponse(result.ResponseBody)
				require.NoError(t, err)
				require.Equal(t, result.ResponseHash, rebuilt.ResponseHash)
				require.Equal(t, result.ServedHash, rebuilt.ServedHash)
				require.Equal(t, result.OutputTokens, rebuilt.OutputTokens)
				require.NoError(t, video.CheckClaim([]byte(videoPrompt), result.ResponseBody, result.InputTokens, result.OutputTokens))
			})
		}
	}
}

// Test flow:
//  1. Send again the nonce of a video this host never started, as after a lost disk.
//  2. Assert there is no finish, so the host does not answer for a video another replica may still be making.
func TestAVideoStartedElsewhereIsNotStartedAgain(t *testing.T) {
	engine, _ := videoTestEngine(t, finishedVideoNode())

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
	engine, freeCredits := videoTestEngine(t, finishedVideoNode())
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

// Test flow:
//  1. Execute a text request and one with a picture on a host that also makes videos; the node streams a fixed answer.
//  2. Assert the signed hashes and the tokens are the fixed ones, so the video record's fields never reach other answers.
func TestTextAndPictureAnswersKeepTheirSignedBytes(t *testing.T) {
	const (
		opening = `{"model":"m","stream":true,"max_tokens":8,"messages":[{"role":"user","content":`
		answer  = `data: {"id":"x","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}` + "\n\ndata: [DONE]\n\n"

		signedHash = "1dbcfc76761a2dc24569f6f5c88cb9776d1d9ecfa050a326379da74fbcc3ff1b"
	)
	node := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, answer)
	})
	for name, prompt := range map[string]string{
		"text":    opening + `"hi"}]}`,
		"picture": opening + `[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk="}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			engine, _ := videoTestEngine(t, node)

			result, err := engine.Execute(runContext(t), devshardpkg.ExecuteRequest{InferenceID: 7, EscrowID: "42", Model: "m", Prompt: []byte(prompt)})

			require.NoError(t, err)
			require.Equal(t, signedHash, hex.EncodeToString(result.ResponseHash))
			require.Equal(t, signedHash, hex.EncodeToString(result.ServedHash))
			require.EqualValues(t, 3, result.InputTokens)
			require.EqualValues(t, 1, result.OutputTokens)
		})
	}
}
