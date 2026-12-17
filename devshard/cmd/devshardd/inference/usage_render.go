package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	mlnodegen "common/nodemanager/gen"
	"devshard/logging"
)

const (
	usageRenderPath           = "/v1/chat/completions/render"
	usageRenderTimeout        = 10 * time.Second
	usageRenderReleaseTimeout = 5 * time.Second
	usageRenderResponseLimit  = 32 << 20
)

// Serves reports whether the engine can try to acquire a node for the model.
func (e *Engine) Serves(model string) bool {
	return e != nil && e.mlClient != nil && e.capacity.Serves(model)
}

// renderUsage counts either a prompt or an assistant turn with one node lease.
// The two requests for the turn use the endpoint returned for that lease.
func (e *Engine) renderUsage(ctx context.Context, model, escrowID string, prompt, emptyTurn, fullTurn []byte) (input, output uint64, err error) {
	if !e.Serves(model) {
		return 0, 0, errUsageNoRender
	}
	deadline := time.Now().Add(usageRenderTimeout)
	if checkDeadline, ok := ctx.Deadline(); ok {
		if latest := checkDeadline.Add(-usageRenderReleaseTimeout); latest.Before(deadline) {
			deadline = latest
		}
	}
	renderCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := renderCtx.Err(); err != nil {
		return 0, 0, err
	}
	acq, err := e.acquireNode(renderCtx, model, nil, escrowID)
	if err != nil {
		return 0, 0, classifyUsageRenderAcquire(err)
	}

	outcome := mlnodegen.ReleaseOutcome_SUCCESS
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageRenderReleaseTimeout)
		defer cancel()
		if err := e.releaseNode(releaseCtx, acq, outcome); err != nil {
			logging.WarnCtx(releaseCtx, "release render node failed", "node_id", acq.NodeId, "error", err)
		}
	}()

	endpoint := strings.TrimRight(acq.Endpoint, "/") + usageRenderPath
	if prompt != nil {
		input, outcome, err = e.postUsageRender(renderCtx, endpoint, prompt)
		return input, 0, err
	}
	var empty, full uint64
	empty, outcome, err = e.postUsageRender(renderCtx, endpoint, emptyTurn)
	if err != nil {
		return 0, 0, err
	}
	full, outcome, err = e.postUsageRender(renderCtx, endpoint, fullTurn)
	if err != nil {
		return 0, 0, err
	}
	return 0, full - min(empty, full), nil
}

func (e *Engine) postUsageRender(ctx context.Context, endpoint string, body []byte) (uint64, mlnodegen.ReleaseOutcome, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, mlnodegen.ReleaseOutcome_TRANSPORT_ERROR, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return 0, mlnodegen.ReleaseOutcome_TRANSPORT_ERROR, err
	}
	defer resp.Body.Close()
	outcome := mlnodegen.ReleaseOutcome_SUCCESS
	if resp.StatusCode >= http.StatusInternalServerError {
		outcome = mlnodegen.ReleaseOutcome_TRANSPORT_ERROR
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, usageRenderResponseLimit+1))
	if err != nil {
		return 0, mlnodegen.ReleaseOutcome_TRANSPORT_ERROR, err
	}
	if len(raw) > usageRenderResponseLimit {
		return 0, outcome, fmt.Errorf("render response exceeds %d bytes", usageRenderResponseLimit)
	}
	if err := classifyUsageRenderResponse(resp.StatusCode, raw); err != nil {
		return 0, outcome, err
	}
	var result struct {
		TokenIDs []uint64 `json:"token_ids"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return 0, outcome, fmt.Errorf("decode render response: %w", err)
	}
	if result.TokenIDs == nil {
		return 0, outcome, fmt.Errorf("render response has no token_ids")
	}
	if err := ctx.Err(); err != nil {
		return 0, mlnodegen.ReleaseOutcome_TRANSPORT_ERROR, err
	}
	return uint64(len(result.TokenIDs)), outcome, nil
}
