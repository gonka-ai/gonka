package app

import (
	"encoding/json"
	"net/http"
	"testing"

	"devshard/cmd/gateway/config"
)

// Test flow:
//  1. Enable the nonce accounting, compose a gateway with an admin key exactly as run() builds it, and configure one model through the settings route.
//  2. Request /v1/admin/capacity with the admin key.
//  3. Assert the route answers 200 rather than 503, the network block's limiter_rejections is an object read from the book rather than null, and every model block carries the queued_bytes block with the default byte cap.
func TestTheComposedGatewayServesTheCapacityRoute(t *testing.T) {
	t.Setenv("DEVSHARD_STATS_ENABLED", "true")
	gateway := composedKeyedGateway(t)
	gateway.createKey(`{"label":"alpha"}`)
	gateway.requireAdminStatus(http.StatusOK, http.MethodPost, "/v1/admin/settings", keyedModelSettings)

	status, body := gateway.admin(http.MethodGet, "/v1/admin/capacity", "")

	if status != http.StatusOK {
		t.Fatalf("GET /v1/admin/capacity = %d %s, want 200", status, body)
	}
	var answer struct {
		Models []struct {
			Model   string `json:"model"`
			Gateway struct {
				QueuedBytes struct {
					Cap     *int64 `json:"cap"`
					BoundBy string `json:"bound_by"`
				} `json:"queued_bytes"`
			} `json:"gateway"`
		} `json:"models"`
		Network struct {
			Rejections map[string]uint64 `json:"limiter_rejections"`
		} `json:"network"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	if answer.Network.Rejections == nil {
		t.Fatalf("GET /v1/admin/capacity = %s, want limiter_rejections read from the book", body)
	}
	wantCap := config.Defaults().Limits.MaxQueuedRequestBytes
	if len(answer.Models) != 1 || answer.Models[0].Model != keyedModel {
		t.Fatalf("GET /v1/admin/capacity = %s, want the one model the settings configured", body)
	}
	for _, model := range answer.Models {
		if model.Gateway.QueuedBytes.Cap == nil || *model.Gateway.QueuedBytes.Cap != wantCap || model.Gateway.QueuedBytes.BoundBy != "configured_cap" {
			t.Errorf("%s queued_bytes = %+v, want the default cap %d from configured_cap", model.Model, model.Gateway.QueuedBytes, wantCap)
		}
	}
}
