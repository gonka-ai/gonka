//go:build devshard_test

package inference

import (
	"context"
	"net/http"
	"strings"
	"testing"

	nodemanagerpb "common/nodemanager/gen"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

func TestUsageRenderClassifiesHTTPFailures(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		body      string
		reason    types.UsageChallengeInconclusiveReason
		retryable bool
	}{
		{"missing route", http.StatusNotFound, `{"detail":"Not Found"}`, 5, false},
		{"disabled scale-out", http.StatusForbidden, `{"error":{"message":"Scale-out endpoints are disabled. Restart vllm serve with --enable-scale-out to enable them.","type":"PermissionDeniedError","param":null,"code":403}}`, 5, false},
		{"model not found", http.StatusNotFound, `{"error":{"message":"The model does not exist.","type":"NotFoundError","param":"model","code":404}}`, 9, true},
		{"unknown 403", http.StatusForbidden, `{"error":{"type":"PermissionDeniedError","message":"Access denied","code":403}}`, 8, true},
		{"unknown 404", http.StatusNotFound, `not found`, 8, true},
		{"bad gateway", http.StatusBadGateway, `upstream error`, 9, true},
		{"service unavailable", http.StatusServiceUnavailable, `upstream unavailable`, 9, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ml := startEngineMLClient(t, &engineMockNM{
				acquireFunc: func(context.Context, *nodemanagerpb.AcquireMLNodeRequest) (*nodemanagerpb.AcquireMLNodeResponse, error) {
					return &nodemanagerpb.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "render", LockId: "render-lease"}, nil
				},
			})
			engine := newTestEngine(ml, nil, nil)
			requests := 0
			engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(*http.Request) (*http.Response, error) {
				requests++
				if requests == 1 {
					return usageRenderTestResponse(tt.status, strings.NewReader(tt.body)), nil
				}
				return usageRenderTestResponse(http.StatusOK, strings.NewReader(`{"token_ids":[1]}`)), nil
			})}
			result, err := checkUsageRenderTest(context.Background(), engine, usageRenderInputOnly)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, result.Outcome,
				"render failure must leave the CPU check inconclusive")
			require.Equal(t, tt.reason, result.Reason)
			require.EqualValues(t, 1, requests)
			if !tt.retryable {
				require.NoError(t, err, "established no render must be final")
				return
			}
			require.Error(t, err, "transient render failure must allow retry")
			result, err = checkUsageRenderTest(context.Background(), engine, usageRenderInputOnly)
			require.NoError(t, err)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			require.EqualValues(t, 2, requests)
		})
	}
}
