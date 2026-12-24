//go:build devshard_test

package inference

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mlnodeclient "common/nodemanager"
	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	usageRenderTestModel = "deepseek-ai/DeepSeek-V4-Flash-0731"
	usageRenderTurnOnly  = `{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image"}}]}]}`
	usageRenderInputOnly = `{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","messages":[{"role":"user","content":"hello"}],"response_format":{"type":"json_object"}}`
	usageRenderTestReply = `{"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop","logprobs":{"content":[{"token":"hi"}]}}]}`
)

// Test flow:
//  1. Render an empty and full turn with one lease and one deadline.
//  2. Vary the second response, cancellation and expiry.
//  3. Check the result and a single release with the expected outcome and independent deadline.
func TestUsageRenderPairUnderOneLease(t *testing.T) {
	tests := []struct {
		name        string
		secondCode  int
		waitForEnd  bool
		cancelInRun bool
	}{
		{name: "both calls succeed", secondCode: http.StatusOK},
		{name: "second call fails", secondCode: http.StatusBadGateway},
		{name: "second call exhausts the shared deadline", waitForEnd: true},
		{name: "second call is canceled", cancelInRun: true},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent := context.Background()
				if testCase.waitForEnd {
					var cancelDeadline context.CancelFunc
					parent, cancelDeadline = context.WithTimeout(parent, 6*time.Second)
					defer cancelDeadline()
				}
				ctx, cancel := context.WithCancel(parent)
				defer cancel()
				var acquires, releases atomic.Int32
				nodeClient := newUsageNodeClient(&engineMockNM{
					acquireFunc: func(_ context.Context, request *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
						acquires.Add(1)
						assert.Equal(t, usageRenderTestModel, request.GetModel())
						assert.Equal(t, "render-test-escrow", request.GetEscrowId())
						return &nmgen.AcquireMLNodeResponse{Endpoint: "http://render.invalid/v7", NodeId: "render", LockId: "render-lease"}, nil
					},
					releaseFunc: func(ctx context.Context, request *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
						releases.Add(1)
						assert.Equal(t, "render-lease", request.GetLockId())
						want := nmgen.ReleaseOutcome_SUCCESS
						if testCase.cancelInRun || testCase.waitForEnd || testCase.secondCode >= http.StatusInternalServerError {
							want = nmgen.ReleaseOutcome_TRANSPORT_ERROR
						}
						assert.Equal(t, want, request.GetOutcome())
						assert.NoError(t, ctx.Err(), "cleanup must have a live context")
						deadline, ok := ctx.Deadline()
						assert.True(t, ok, "cleanup must have a deadline")
						assert.Equal(t, time.Now().Add(5*time.Second), deadline, "cleanup deadline")
						return &nmgen.ReleaseMLNodeResponse{}, nil
					},
				})
				engine := newTestEngine(nodeClient, nil, nil)
				var requests int
				var firstDeadline time.Time
				engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(request *http.Request) (*http.Response, error) {
					requests++
					assert.Equal(t, "http://render.invalid/v7/v1/chat/completions/render", request.URL.String())
					assert.Equal(t, http.MethodPost, request.Method)
					deadline, ok := request.Context().Deadline()
					assert.True(t, ok, "each render call must have a deadline")
					if requests == 1 {
						firstDeadline = deadline
						if hostDeadline, ok := ctx.Deadline(); ok {
							assert.Equal(t, hostDeadline.Add(-5*time.Second), deadline, "render must leave time for cleanup")
						} else {
							assert.Equal(t, time.Now().Add(10*time.Second), deadline, "render deadline")
						}
						return usageRenderTestResponse(http.StatusOK, strings.NewReader(`{"token_ids":[1,2]}`)), nil
					}
					assert.Equal(t, firstDeadline, deadline, "the second render must reuse the first deadline")
					if testCase.cancelInRun {
						cancel()
					}
					if testCase.cancelInRun || testCase.waitForEnd {
						<-request.Context().Done()
						return nil, request.Context().Err()
					}
					return usageRenderTestResponse(testCase.secondCode, strings.NewReader(`{"token_ids":[1,2,3]}`)), nil
				})}
				result, err := checkUsageRenderTest(ctx, engine, usageRenderTurnOnly)
				require.Equal(t, 2, requests, "render requests")
				require.Equal(t, int32(1), acquires.Load(), "the pair must use one lease")
				require.Equal(t, int32(1), releases.Load(), "the lease must be released exactly once")
				switch {
				case testCase.cancelInRun:
					require.ErrorIs(t, err, context.Canceled)
				case testCase.waitForEnd || testCase.secondCode != http.StatusOK:
					require.Error(t, err)
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, result.Outcome)
					require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, result.Reason)
				default:
					require.NoError(t, err)
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
				}
			})
		})
	}
}

// Test flow:
//  1. Pad a valid prompt render to the response limit or one byte beyond it.
//  2. Check the size verdict and release of the single lease.
func TestUsageRenderInputResponseSize(t *testing.T) {
	const renderLimit = 32 << 20
	for _, testCase := range []struct {
		name    string
		size    int
		outcome types.UsageChallengeOutcome
	}{
		{name: "exact limit", size: renderLimit, outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID},
		{name: "one excess byte", size: renderLimit + 1, outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var releases atomic.Int32
			nodeClient := newUsageNodeClient(&engineMockNM{
				acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
					return &nmgen.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "render", LockId: "render-lease"}, nil
				},
				releaseFunc: func(context.Context, *nmgen.ReleaseMLNodeRequest) (*nmgen.ReleaseMLNodeResponse, error) {
					releases.Add(1)
					return &nmgen.ReleaseMLNodeResponse{}, nil
				},
			})
			engine := newTestEngine(nodeClient, nil, nil)
			var requests int
			engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(*http.Request) (*http.Response, error) {
				requests++
				const value = `{"token_ids":[1,2,3]}`
				padding := bytes.Repeat([]byte{' '}, testCase.size-len(value))
				return usageRenderTestResponse(http.StatusOK, io.MultiReader(strings.NewReader(value), bytes.NewReader(padding))), nil
			})}
			result, err := checkUsageRenderTest(context.Background(), engine, usageRenderInputOnly)
			require.Equal(t, testCase.outcome, result.Outcome)
			require.Equal(t, 1, requests, "render requests")
			require.Equal(t, int32(1), releases.Load())
			if testCase.size > renderLimit {
				require.ErrorContains(t, err, "render response exceeds 33554432 bytes")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Test flow:
//  1. Vary the configured manager, observed capacity and acquisition result.
//  2. Check whether acquisition runs and which verifier reason is returned.
func TestUsageRenderModelAdmission(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		nodes      []*nmgen.NodeCapacityEntry
		observe    bool
		noManager  bool
		acquireErr error
		wantCalls  int32
		wantReason string
	}{
		{name: "no configured nodes", observe: true, wantReason: "NO_RENDER"},
		{name: "no NodeManager", noManager: true, wantReason: "NO_RENDER"},
		{name: "observed busy model", observe: true, nodes: []*nmgen.NodeCapacityEntry{{NodeId: "node", Model: usageRenderTestModel, MaxConcurrent: 1, LockCount: 1}}, acquireErr: status.Error(codes.ResourceExhausted, "all nodes busy"), wantCalls: 1, wantReason: "RENDER_BUSY"},
		{name: "observed model in PoC", observe: true, nodes: []*nmgen.NodeCapacityEntry{{NodeId: "node", Model: usageRenderTestModel, Status: "POC"}}, acquireErr: status.Error(codes.ResourceExhausted, "no nodes ready"), wantCalls: 1, wantReason: "RENDER_BUSY"},
		{name: "second model on a shared node", observe: true, nodes: []*nmgen.NodeCapacityEntry{
			{NodeId: "node", Model: "another-model", MaxConcurrent: 1},
			{NodeId: "node", Model: usageRenderTestModel, MaxConcurrent: 1},
		}, wantCalls: 1},
		{name: "no observations", wantCalls: 1},
		{name: "NodeManager unreachable", acquireErr: status.Error(codes.Unavailable, "unreachable"), wantCalls: 1, wantReason: "RENDER_UNAVAILABLE"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cache := mlnodeclient.NewCache(nil, mlnodeclient.CacheOptions{})
			if testCase.observe {
				cache.ApplyPollForTest(testCase.nodes)
			}
			var nodeClient *mlnodeclient.Client
			var acquires atomic.Int32
			if !testCase.noManager {
				nodeClient = newUsageNodeClient(&engineMockNM{
					acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
						acquires.Add(1)
						if testCase.acquireErr != nil {
							return nil, testCase.acquireErr
						}
						return &nmgen.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "render", LockId: "render-lease"}, nil
					},
				})
			}
			engine := newTestEngine(nodeClient, nil, cache)
			engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(*http.Request) (*http.Response, error) {
				return usageRenderTestResponse(http.StatusOK, strings.NewReader(`{"token_ids":[1]}`)), nil
			})}
			records := captureUsageRenderLog(t)
			result, err := checkUsageRenderTest(context.Background(), engine, usageRenderInputOnly)
			require.Equal(t, testCase.wantCalls, acquires.Load(), "node acquire calls")
			if testCase.wantCalls == 0 {
				require.Contains(t, records.String(), "no render capacity for model")
				require.NotContains(t, records.String(), "--enable-scale-out")
			}
			if testCase.wantReason == "" {
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			} else {
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, result.Outcome)
				require.Equal(t, "USAGE_CHALLENGE_INCONCLUSIVE_REASON_"+testCase.wantReason, result.Reason.String())
			}
			if testCase.acquireErr != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Test flow:
//  1. Advance the capacity cache through initial, failed and recovered polls.
//  2. Check retained observations and whether the verifier attempts a render.
func TestUsageRenderCapacityAfterPollFailure(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		listedModel string
		polls       int
		wantRender  int
	}{
		{name: "successful poll without model", listedModel: "another-model", polls: 1},
		{name: "failed poll without model", listedModel: "another-model", polls: 2, wantRender: 1},
		{name: "failed poll after an empty list", polls: 2, wantRender: 1},
		{name: "failed poll with model in retained list", listedModel: usageRenderTestModel, polls: 2, wantRender: 1},
		{name: "recovered poll without model", listedModel: "another-model", polls: 3},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var cache *mlnodeclient.Cache
			synctest.Test(t, func(t *testing.T) {
				var calls int
				client := usageRenderCapacityClient(func() (*nmgen.ListNodeCapacityResponse, error) {
					calls++
					if calls == 2 {
						return nil, status.Error(codes.Unavailable, "capacity unavailable")
					}
					list := &nmgen.ListNodeCapacityResponse{}
					if testCase.listedModel != "" {
						list.Nodes = []*nmgen.NodeCapacityEntry{{NodeId: "node", Model: testCase.listedModel, MaxConcurrent: 1}}
					}
					return list, nil
				})
				const interval = time.Second
				cache = mlnodeclient.NewCache(client, mlnodeclient.CacheOptions{PollInterval: interval})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cache.Start(ctx)
				synctest.Wait()
				time.Sleep(time.Duration(testCase.polls-1) * interval)
				synctest.Wait()
				require.Equal(t, testCase.polls, calls)
				require.True(t, cache.HasObservedCapacity())
				if testCase.listedModel != "" {
					node, ok := cache.Get("node")
					require.True(t, ok)
					if testCase.polls == 2 {
						require.Equal(t, mlnodeclient.SourceStale, node.Source)
					} else {
						require.Equal(t, mlnodeclient.SourceDAPI, node.Source)
					}
				}
			})

			var acquires atomic.Int32
			nodeClient := newUsageNodeClient(&engineMockNM{
				acquireFunc: func(_ context.Context, request *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
					acquires.Add(1)
					assert.Equal(t, usageRenderTestModel, request.Model)
					return &nmgen.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "node", LockId: "render-lease"}, nil
				},
			})
			engine := newTestEngine(nodeClient, nil, cache)
			var renders int
			engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(*http.Request) (*http.Response, error) {
				renders++
				return usageRenderTestResponse(http.StatusOK, strings.NewReader(`{"token_ids":[1]}`)), nil
			})}
			result, err := checkUsageRenderTest(t.Context(), engine, usageRenderInputOnly)
			require.NoError(t, err)
			require.EqualValues(t, testCase.wantRender, acquires.Load(), "node acquire calls")
			require.Equal(t, testCase.wantRender, renders, "render requests")
			if testCase.wantRender == 0 {
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, result.Outcome)
				require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER, result.Reason)
			} else {
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			}
		})
	}
}

// Test flow:
//  1. Make the first node acquisition fail after a successful payload fetch.
//  2. Retry with the verified bytes and check the successful verdict needs no second fetch.
func TestUsageRenderRetryCountsTheVerifiedBody(t *testing.T) {
	for _, failure := range []error{
		status.Error(codes.ResourceExhausted, "all nodes busy"),
		status.Error(codes.Unavailable, "unreachable"),
	} {
		t.Run(status.Code(failure).String(), func(t *testing.T) {
			var acquires atomic.Int32
			engine := newTestEngine(newUsageNodeClient(&engineMockNM{
				acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
					if acquires.Add(1) == 1 {
						return nil, failure
					}
					return &nmgen.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "render", LockId: "render-lease"}, nil
				},
			}), nil, nil)
			engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(*http.Request) (*http.Response, error) {
				return usageRenderTestResponse(http.StatusOK, strings.NewReader(`{"token_ids":[1]}`)), nil
			})}
			var fetches int
			validator := newFaultTestValidator(10, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				if fetches++; fetches > 1 {
					return nil, nil, tagExecutorPayloadFault(errors.New("executor unavailable"))
				}
				return []byte(usageRenderInputOnly), []byte(usageRenderTestReply), nil
			}, nil, nil)
			validator.engine = engine
			request := faultReq(10)
			request.Model, request.InputTokens, request.OutputTokens = usageRenderTestModel, 1, 1
			request.Verified = new(devshardpkg.VerifiedPayloads)

			_, err := validator.CheckUsageChallenge(t.Context(), request)
			require.Error(t, err, "the first attempt found no node")
			result, err := validator.CheckUsageChallenge(t.Context(), request)

			require.NoError(t, err)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome, "an executor that answered once must not be blamed for a later refusal")
			require.Equal(t, 1, fetches)
		})
	}
}

type usageNodeManagerClient struct {
	nmgen.NodeManagerClient
	server *engineMockNM
}

func (client usageNodeManagerClient) AcquireMLNode(ctx context.Context, request *nmgen.AcquireMLNodeRequest, _ ...grpc.CallOption) (*nmgen.AcquireMLNodeResponse, error) {
	return client.server.AcquireMLNode(ctx, request)
}

func (client usageNodeManagerClient) ReleaseMLNode(ctx context.Context, request *nmgen.ReleaseMLNodeRequest, _ ...grpc.CallOption) (*nmgen.ReleaseMLNodeResponse, error) {
	return client.server.ReleaseMLNode(ctx, request)
}

func newUsageNodeClient(server *engineMockNM) *mlnodeclient.Client {
	return mlnodeclient.ClientForTest(usageNodeManagerClient{server: server})
}

type usageRenderCapacityClient func() (*nmgen.ListNodeCapacityResponse, error)

func (list usageRenderCapacityClient) ListNodeCapacity(context.Context, *nmgen.ListNodeCapacityRequest, ...grpc.CallOption) (*nmgen.ListNodeCapacityResponse, error) {
	return list()
}

func checkUsageRenderTest(ctx context.Context, engine *Engine, prompt string) (devshardpkg.UsageChallengeResult, error) {
	fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(prompt), []byte(usageRenderTestReply), nil
	}
	validator := newFaultTestValidator(10, true, fetch, nil, nil)
	validator.engine = engine
	request := faultReq(10)
	request.Model = usageRenderTestModel
	request.EscrowID = "render-test-escrow"
	request.InputTokens = 1
	request.OutputTokens = 1
	return validator.CheckUsageChallenge(ctx, request)
}

type usageRenderTestTransport func(*http.Request) (*http.Response, error)

func (roundTrip usageRenderTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func usageRenderTestResponse(code int, body io.Reader) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(body)}
}
