//go:build devshard_test

package inference

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"

	nodemanagerpb "common/nodemanager/gen"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Return a route error, server error, malformed token list or interrupted body on the first render.
//  2. Check the inconclusive reason and lease outcome, then recover on retry for temporary failures.
func TestUsageRenderClassifiesHTTPFailures(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		status    int
		body      io.Reader
		reason    types.UsageChallengeInconclusiveReason
		retryable bool
	}{
		{"missing route", http.StatusNotFound, strings.NewReader(`{"detail":"Not Found"}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER, false},
		{"disabled scale-out", http.StatusForbidden, strings.NewReader(`{"error":{"message":"Scale-out endpoints are disabled. Restart vllm serve with --enable-scale-out to enable them.","type":"PermissionDeniedError","param":null,"code":403}}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER, false},
		{"model not found", http.StatusNotFound, strings.NewReader(`{"error":{"message":"The model does not exist.","type":"NotFoundError","param":"model","code":404}}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"unknown 403", http.StatusForbidden, strings.NewReader(`{"error":{"type":"PermissionDeniedError","message":"Access denied","code":403}}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS, true},
		{"unknown 404", http.StatusNotFound, strings.NewReader(`not found`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS, true},
		{"bad gateway", http.StatusBadGateway, strings.NewReader(`upstream error`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"service unavailable", http.StatusServiceUnavailable, strings.NewReader(`upstream unavailable`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"invalid JSON", http.StatusOK, strings.NewReader(`{`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"missing token list", http.StatusOK, strings.NewReader(`{}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"null token list", http.StatusOK, strings.NewReader(`{"token_ids":null}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"null ID", http.StatusOK, strings.NewReader(`{"token_ids":[null]}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"negative ID", http.StatusOK, strings.NewReader(`{"token_ids":[-1]}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"fractional ID", http.StatusOK, strings.NewReader(`{"token_ids":[0.5]}`), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
		{"interrupted read", http.StatusOK, iotest.ErrReader(io.ErrUnexpectedEOF), types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				records := captureUsageRenderLog(t)
				var releases []nodemanagerpb.ReleaseOutcome
				nodeClient := newUsageNodeClient(&engineMockNM{
					acquireFunc: func(context.Context, *nodemanagerpb.AcquireMLNodeRequest) (*nodemanagerpb.AcquireMLNodeResponse, error) {
						return &nodemanagerpb.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "render", LockId: "render-lease"}, nil
					},
					releaseFunc: func(_ context.Context, request *nodemanagerpb.ReleaseMLNodeRequest) (*nodemanagerpb.ReleaseMLNodeResponse, error) {
						releases = append(releases, request.GetOutcome())
						return &nodemanagerpb.ReleaseMLNodeResponse{}, nil
					},
				})
				engine := newTestEngine(nodeClient, nil, nil)
				requests := 0
				engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(*http.Request) (*http.Response, error) {
					requests++
					if requests == 1 {
						return usageRenderTestResponse(testCase.status, testCase.body), nil
					}
					return usageRenderTestResponse(http.StatusOK, strings.NewReader(`{"token_ids":[1]}`)), nil
				})}
				result, err := checkUsageRenderTest(context.Background(), engine, usageRenderInputOnly)
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, result.Outcome,
					"render failure must leave the CPU check inconclusive")
				require.Equal(t, testCase.reason, result.Reason)
				require.Equal(t, testCase.status == http.StatusForbidden && !testCase.retryable, strings.Contains(records.String(), "--enable-scale-out"))
				require.EqualValues(t, 1, requests)
				wantRelease := nodemanagerpb.ReleaseOutcome_SUCCESS
				if testCase.status >= http.StatusInternalServerError || testCase.name == "interrupted read" {
					wantRelease = nodemanagerpb.ReleaseOutcome_TRANSPORT_ERROR
				}
				require.Equal(t, []nodemanagerpb.ReleaseOutcome{wantRelease}, releases)
				if !testCase.retryable {
					require.NoError(t, err, "established no render must be final")
					return
				}
				require.Error(t, err, "transient render failure must allow retry")
				result, err = checkUsageRenderTest(context.Background(), engine, usageRenderInputOnly)
				require.NoError(t, err)
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
				require.EqualValues(t, 2, requests)
				require.Equal(t, []nodemanagerpb.ReleaseOutcome{wantRelease, nodemanagerpb.ReleaseOutcome_SUCCESS}, releases)
			})
		})
	}
}

func captureUsageRenderLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var records bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&records, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &records
}
