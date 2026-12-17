//go:build devshard_test

package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

func TestValidUsageChallengeLogsClaimAndRenderCounts(t *testing.T) {
	const model = "MiniMaxAI/MiniMax-M2.7"
	prompt := []byte(`{"model":"MiniMaxAI/MiniMax-M2.7","messages":[{"role":"user","content":"Hello"}]}`)
	body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"Hello there"},"logprobs":{"content":[{"token":"Hello"},{"token":" there"}]}}]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var render struct {
			Messages []struct {
				Content string
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&render); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count := 20
		if len(render.Messages) == 2 && render.Messages[1].Content != "" {
			count += 2
		}
		_ = json.NewEncoder(w).Encode(map[string][]int{"token_ids": make([]int, count)})
	}))
	t.Cleanup(server.Close)
	ml := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: "node", Endpoint: server.URL}, nil
		},
	})
	v := newFaultTestValidator(10, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return prompt, body, nil
	}, nil, nil)
	v.engine = newTestEngine(ml, nil, nil)
	req := validateRequestFor(t, prompt, body)
	req.Model, req.InputTokens, req.OutputTokens = model, 25, 3

	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	got, err := v.CheckUsageChallenge(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, got.Outcome)

	var fields map[string]any
	for _, line := range bytes.Split(log.Bytes(), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) == nil && entry["msg"] == "checked inference usage" {
			fields = entry
			break
		}
	}
	require.NotNil(t, fields, "a valid usage verdict must log claimed and rendered counts")
	require.Equal(t, model, fields["model"])
	require.EqualValues(t, 2, fields["positions"])
	require.EqualValues(t, 25, fields["claimed_input"])
	require.EqualValues(t, 3, fields["claimed_output"])
	require.EqualValues(t, 20, fields["rendered_input"])
	require.EqualValues(t, 2, fields["rendered_output"])
	require.Equal(t, 1.25, fields["ratio_input"])
	require.Equal(t, 1.5, fields["ratio_output"])
}
