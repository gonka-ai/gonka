package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/limits"
)

const (
	capacityEpoch          = 7
	capacityQueuedByteCap  = 1_000
	capacityQueueBoundWait = 5 * time.Second
	capacityQueuedWait     = time.Hour
)

type countingLedger struct {
	spyLimiterBook
	counts map[string]map[string]uint64
}

func (s *countingLedger) LimiterRejectionsFor(epoch uint64, model string) map[string]uint64 {
	if epoch != capacityEpoch {
		return map[string]uint64{}
	}
	return s.counts[model]
}

func capacityWindow(participant string, cutoff limits.CutoffState, inFlightInput, inFlightRequests int64) limits.HostWindow {
	return limits.HostWindow{
		Participant: participant, Model: "qwen",
		InputWindowTokens: 2_000, OutputWindowTokens: 1_000,
		InputFloorTokens: 2_000, OutputFloorTokens: 1_000,
		InputInitialTokens: 2_000, OutputInitialTokens: 1_000,
		InputStepTokens: 400, OutputStepTokens: 200,
		InflightInputTokens: inFlightInput, InflightOutputTokens: inFlightInput / 5,
		PeakInputTokens: inFlightInput * 2, PeakOutputTokens: inFlightInput / 2,
		InflightRequests: inFlightRequests, Cutoff: cutoff, Available: cutoff != limits.CutoffOpen,
	}
}

func capacityHarness(t *testing.T) *harness {
	t.Helper()
	live := newHarness(t)
	live.snapshots.snapshot.EffectiveEpochIndex = capacityEpoch
	live.hosts.windows = []limits.HostWindow{
		capacityWindow("gonka1aaaa", limits.CutoffClosed, 500, 1),
		capacityWindow("gonka1bbbb", limits.CutoffClosed, 0, 0),
		capacityWindow("gonka1cccc", limits.CutoffOpen, 300, 2),
	}
	live.capacity.capacity = limits.ModelCapacity{
		ScaleFactor: 1, CurrentWeight: 20_000, BaselineWeight: 20_000,
		InputTokensPer10000Weight: 2_000, OutputTokensPer10000Weight: 1_000,
		HostRoom: limits.TokenCost{Input: 4_000, Output: 2_000},
	}
	gateway := limits.NewGatewayLimiter(limits.GatewayConfig{MaxConcurrent: 4, MaxInputTokens: 1_000, MaxQueuedBytes: capacityQueuedByteCap})
	require.NoError(t, gateway.AcquireForModel(context.Background(), "qwen", limits.TokenCost{Input: 500, Output: 100}, 0, live.capacity.capacity))
	live.server.limiter = gateway
	live.server.limiterBook = &countingLedger{counts: map[string]map[string]uint64{
		"qwen":               {"input_tokens": 3, "queue_bytes": 2, "queue_depth": 1},
		accounting.AllModels: {"input_tokens": 5, "queue_bytes": 4, "queue_depth": 1},
	}}
	return live
}

func getCapacity(t *testing.T, live *harness, query string) (capacityAnswer, string) {
	t.Helper()
	recorder := live.request(t, http.MethodGet, "/v1/admin/capacity"+query, "", adminHeaders())
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var answer capacityAnswer
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
	return answer, recorder.Body.String()
}

// Test flow:
//  1. Seed two live hosts and one cut-off host for "qwen", and a gateway limiter holding one request.
//  2. Request /v1/admin/capacity without a query.
//  3. Assert the model sums only the two live hosts, the cut-off host's load is reported apart, no host rows are listed, and the network block carries the model's sums and the rejections of every model.
func TestAdminCapacityAnswersTheNetworkWithoutHostRows(t *testing.T) {
	live := capacityHarness(t)

	answer, _ := getCapacity(t, live, "")

	require.Equal(t, uint64(capacityEpoch), answer.Epoch)
	require.NotNil(t, answer.Network)
	require.Len(t, answer.Models, 1)
	qwen := answer.Models[0]
	require.Equal(t, 2, qwen.LiveHosts)
	require.Equal(t, capacityCutOff{Hosts: 1, InflightRequests: 2, InflightInputTokens: 300, InflightOutputTokens: 60}, qwen.CutOff)
	require.Equal(t, int64(1), qwen.InflightRequests)
	require.Nil(t, qwen.Hosts, "an unfiltered answer lists no host rows")
	require.Equal(t, map[string]uint64{"input_tokens": 3, "queue_bytes": 2, "queue_depth": 1}, qwen.Rejections)

	require.Equal(t, qwen.Input, answer.Network.Input)
	require.Equal(t, capacityRoom{InputTokens: qwen.Headroom.InputTokens, OutputTokens: qwen.Headroom.OutputTokens}, answer.Network.Headroom)
	require.Equal(t, map[string]uint64{"input_tokens": 5, "queue_bytes": 4, "queue_depth": 1}, answer.Network.Rejections)
}

// Test flow:
//  1. Seed the harness as for the network answer.
//  2. Request /v1/admin/capacity?model=qwen.
//  3. Assert the answer carries no network block and lists all three hosts, the cut-off gonka1cccc among them although the sums leave it out.
func TestAdminCapacityForAModelListsEveryHostIncludingACutOffOne(t *testing.T) {
	live := capacityHarness(t)

	answer, _ := getCapacity(t, live, "?model=qwen")

	require.Nil(t, answer.Network, "a filtered answer carries no network block")
	require.Len(t, answer.Models, 1)
	hosts := answer.Models[0].Hosts
	require.Len(t, hosts, 3)
	require.Equal(t, "gonka1cccc", hosts[2].ParticipantKey)
}

// Test flow:
//  1. Seed the harness as for the network answer.
//  2. Request /v1/admin/capacity with a participant, then with the participant and the model.
//  3. Assert only that host's row is listed while the model's sums stay model-wide.
func TestAdminCapacityForAParticipantListsOnlyItsRow(t *testing.T) {
	live := capacityHarness(t)

	byParticipant, _ := getCapacity(t, live, "?participant=gonka1aaaa")
	byBoth, _ := getCapacity(t, live, "?participant=gonka1aaaa&model=qwen")

	for _, answer := range []capacityAnswer{byParticipant, byBoth} {
		require.Len(t, answer.Models, 1)
		require.Len(t, answer.Models[0].Hosts, 1)
		require.Equal(t, "gonka1aaaa", answer.Models[0].Hosts[0].ParticipantKey)
		require.Equal(t, int64(3_500), answer.Models[0].Input.HeadroomTokens)
	}
}

// Test flow:
//  1. Seed a model the gateway limiter has held a request for, with no host and no cap.
//  2. Request /v1/admin/capacity?model=idle.
//  3. Assert the gateway caps and headroom are null, and the model's headroom is its hosts' room, which is zero.
func TestAdminCapacityOfAModelWithoutCapsIsBoundByItsHosts(t *testing.T) {
	live := capacityHarness(t)
	live.capacity.capacity = limits.ModelCapacity{ScaleFactor: 1}
	live.hosts.windows = nil
	gateway := limits.NewGatewayLimiter(limits.GatewayConfig{})
	require.NoError(t, gateway.AcquireForModel(context.Background(), "idle", limits.TokenCost{Input: 1}, 0, live.capacity.capacity))
	live.server.limiter = gateway

	answer, body := getCapacity(t, live, "?model=idle")

	require.Len(t, answer.Models, 1)
	idle := answer.Models[0]
	require.Nil(t, idle.Gateway.InputTokens.Cap, body)
	require.Nil(t, idle.Gateway.InputTokens.Headroom, body)
	require.Equal(t, limits.CapUnlimited, idle.Gateway.InputTokens.BoundBy)
	require.Equal(t, capacityHeadroom{InputBoundBy: headroomBoundByHosts, OutputBoundBy: headroomBoundByHosts}, idle.Headroom)
	require.Zero(t, idle.LiveHosts)
	require.NotNil(t, idle.Hosts, "a filtered model with no hosts lists an empty row set, not none")
	require.Empty(t, idle.Hosts)
}

// Test flow:
//  1. Seed the harness as for the network answer.
//  2. Add a host of a second model, then request /v1/admin/capacity with a model nobody knows, a participant no model tracks, and a known participant under a model it is not tracked in.
//  3. Assert each is a 404 rather than an empty 200, so a mistyped name is not read as no capacity.
func TestAdminCapacityRefusesNamesItDoesNotKnow(t *testing.T) {
	live := capacityHarness(t)
	other := capacityWindow("gonka1dddd", limits.CutoffClosed, 0, 0)
	other.Model = "llama"
	live.hosts.windows = append(live.hosts.windows, other)

	for _, query := range []string{"?model=nope", "?participant=gonka1zzzz", "?participant=gonka1aaaa&model=llama"} {
		recorder := live.request(t, http.MethodGet, "/v1/admin/capacity"+query, "", adminHeaders())
		require.Equal(t, http.StatusNotFound, recorder.Code, query)
	}
}

// Test flow:
//  1. Request /v1/admin/capacity without an admin key, with the wrong method, and with the limiter absent.
//  2. Assert 401, 405 and 503 in turn.
func TestAdminCapacityGuardsItsRoute(t *testing.T) {
	live := capacityHarness(t)

	require.Equal(t, http.StatusUnauthorized, live.request(t, http.MethodGet, "/v1/admin/capacity", "", nil).Code)
	require.Equal(t, http.StatusMethodNotAllowed, live.request(t, http.MethodPost, "/v1/admin/capacity", "", adminHeaders()).Code)
	live.server.limiter = nil
	require.Equal(t, http.StatusServiceUnavailable, live.request(t, http.MethodGet, "/v1/admin/capacity", "", adminHeaders()).Code)
}

// Test flow:
//  1. Seed the harness as for the network answer and take away the rejection ledger, once as an absent one and once as one with no count to give.
//  2. Request /v1/admin/capacity.
//  3. Assert the rejections are null at both levels, since no ledger means no count rather than a count of zero.
func TestAdminCapacityLeavesRejectionsNullWithoutALedger(t *testing.T) {
	for name, ledger := range map[string]LimiterRejectionLedger{"absent": nil, "without a count": &spyLimiterBook{}} {
		t.Run(name, func(t *testing.T) {
			live := capacityHarness(t)
			live.server.limiterBook = ledger

			answer, body := getCapacity(t, live, "")

			require.Nil(t, answer.Models[0].Rejections, body)
			require.Nil(t, answer.Network.Rejections, body)
		})
	}
}

// Test flow:
//  1. Seed two closed hosts of "qwen" whose windows sit at the largest value a window can reach.
//  2. Request /v1/admin/capacity without a query.
//  3. Assert the model's and the network's token headroom are the largest int64, not a negative number from a sum that wrapped.
func TestAdminCapacitySumsWindowsAtTheInt64LimitWithoutWrapping(t *testing.T) {
	live := capacityHarness(t)
	widest := float64(math.MaxInt64)
	live.hosts.windows = []limits.HostWindow{
		{Participant: "gonka1aaaa", Model: "qwen", InputWindowTokens: widest, OutputWindowTokens: widest, Cutoff: limits.CutoffClosed, Available: true},
		{Participant: "gonka1bbbb", Model: "qwen", InputWindowTokens: widest, OutputWindowTokens: widest, Cutoff: limits.CutoffClosed, Available: true},
	}

	answer, body := getCapacity(t, live, "")

	require.Equal(t, int64(math.MaxInt64), answer.Models[0].Input.HeadroomTokens, body)
	require.Equal(t, int64(math.MaxInt64), answer.Models[0].Output.HeadroomTokens, body)
	require.Equal(t, int64(math.MaxInt64), answer.Network.Input.HeadroomTokens, body)
	require.Equal(t, int64(math.MaxInt64), answer.Network.Output.HeadroomTokens, body)
}

// Test flow:
//  1. Seed the harness as for the network answer.
//  2. Request /v1/admin/capacity?model=qwen&participant=gonka1aaaa.
//  3. Assert the body equals `capacitySample`, field for field.
func TestAdminCapacitySampleResponse(t *testing.T) {
	live := capacityHarness(t)

	_, body := getCapacity(t, live, "?model=qwen&participant=gonka1aaaa")

	require.JSONEq(t, capacitySample, body)
}

const capacitySample = `{
  "epoch": 7,
  "models": [
    {
      "model": "qwen",
      "live_hosts": 2,
      "cut_off": {
        "hosts": 1,
        "inflight_requests": 2,
        "inflight_input_tokens": 300,
        "inflight_output_tokens": 60
      },
      "inflight_requests": 1,
      "input": {
        "window_tokens": 4000,
        "inflight_tokens": 500,
        "headroom_tokens": 3500
      },
      "output": {
        "window_tokens": 2000,
        "inflight_tokens": 100,
        "headroom_tokens": 1900
      },
      "gateway": {
        "no_live_weight": false,
        "requests": {
          "cap": 4,
          "bound_by": "configured_cap",
          "inflight": 1,
          "queued": 0,
          "headroom": 3
        },
        "input_tokens": {
          "cap": 1000,
          "bound_by": "configured_cap",
          "inflight": 500,
          "queued": 0,
          "headroom": 500
        },
        "output_tokens": {
          "cap": 2000,
          "bound_by": "host_windows",
          "inflight": 100,
          "queued": 0,
          "headroom": 1900
        },
        "queued_bytes": {
          "cap": 1000,
          "bound_by": "configured_cap",
          "held": 0,
          "headroom": 1000
        }
      },
      "headroom": {
        "input_tokens": 500,
        "input_bound_by": "gateway",
        "output_tokens": 1900,
        "output_bound_by": "hosts"
      },
      "limiter_rejections": {
        "input_tokens": 3,
        "queue_bytes": 2,
        "queue_depth": 1
      },
      "hosts": [
        {
          "participant_key": "gonka1aaaa",
          "inflight_requests": 1,
          "input": {
            "floor_tokens": 2000,
            "initial_tokens": 2000,
            "step_tokens": 400,
            "peak_inflight_tokens": 1000,
            "headroom_tokens": 1500
          },
          "output": {
            "floor_tokens": 1000,
            "initial_tokens": 1000,
            "step_tokens": 200,
            "peak_inflight_tokens": 250,
            "headroom_tokens": 900
          }
        }
      ]
    }
  ]
}`

func queueABodyBehindTheOnlySlot(t *testing.T, live *harness, cfg limits.GatewayConfig, bodyBytes int64) context.CancelFunc {
	t.Helper()
	cfg.MaxConcurrent, cfg.AcquireWait = 1, capacityQueuedWait
	gateway := limits.NewGatewayLimiter(cfg)
	require.NoError(t, gateway.AcquireForModel(context.Background(), "qwen", limits.TokenCost{Input: 1}, 0, live.capacity.capacity))
	live.server.limiter = gateway
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan struct{})
	go func() {
		defer close(queued)
		_ = gateway.AcquireForModel(ctx, "qwen", limits.TokenCost{Input: 1}, bodyBytes, live.capacity.capacity)
	}()
	release := func() {
		cancel()
		select {
		case <-queued:
		case <-time.After(capacityQueueBoundWait):
			t.Errorf("the queued request did not return within %s of its cancel", capacityQueueBoundWait)
		}
	}
	deadline := time.Now().Add(capacityQueueBoundWait)
	for gateway.Snapshot().QueuedBytes != bodyBytes {
		if time.Now().After(deadline) {
			release()
			t.Fatalf("queued bytes never reached %d within %s", bodyBytes, capacityQueueBoundWait)
		}
		runtime.Gosched()
	}
	return release
}

// Test flow:
//  1. Seed the harness, hold the limiter's only slot and queue one body as large as the byte cap.
//  2. Request /v1/admin/capacity?model=qwen.
//  3. Assert the model's gateway block reports the cap, all of it held, a headroom of zero and the configured cap as the term that sets it.
func TestAdminCapacityReportsAQueueFullOnBytes(t *testing.T) {
	live := capacityHarness(t)
	defer queueABodyBehindTheOnlySlot(t, live, limits.GatewayConfig{MaxQueuedBytes: capacityQueuedByteCap}, capacityQueuedByteCap)()

	answer, body := getCapacity(t, live, "?model=qwen")

	require.Len(t, answer.Models, 1)
	queued := answer.Models[0].Gateway.QueuedBytes
	require.NotNil(t, queued.Cap, body)
	require.Equal(t, int64(capacityQueuedByteCap), *queued.Cap)
	require.Equal(t, int64(capacityQueuedByteCap), queued.Held)
	require.NotNil(t, queued.Headroom, body)
	require.Zero(t, *queued.Headroom)
	require.Equal(t, limits.CapConfigured, queued.BoundBy)
}

// Test flow:
//  1. Seed the harness and give its limiter no byte cap, with one body held in the queue.
//  2. Request /v1/admin/capacity without a query.
//  3. Assert every model's queued_bytes is unlimited with a null cap and headroom while the held bytes are still reported.
func TestAdminCapacityReportsNoByteCapAsUnlimited(t *testing.T) {
	live := capacityHarness(t)
	const held = 300
	defer queueABodyBehindTheOnlySlot(t, live, limits.GatewayConfig{}, held)()

	answer, body := getCapacity(t, live, "")

	require.Len(t, answer.Models, 1)
	queued := answer.Models[0].Gateway.QueuedBytes
	require.Nil(t, queued.Cap, body)
	require.Nil(t, queued.Headroom, body)
	require.Equal(t, limits.CapUnlimited, queued.BoundBy)
	require.Equal(t, int64(held), queued.Held)
}

// Test flow:
//  1. Read the queued-bytes block for a cap of 1000 with 1200 held, as after a reconfigure that lowered the cap under the queue.
//  2. Assert the headroom is zero and not negative.
//  3. Read it for a negative cap and assert it is unlimited, as the limiter enforces no cap for it.
func TestQueuedBytesHeadroomNeverGoesNegativeAndANegativeCapIsUnlimited(t *testing.T) {
	over := bytesOf(1_000, 1_200)
	require.NotNil(t, over.Headroom)
	require.Zero(t, *over.Headroom)
	require.Equal(t, limits.CapConfigured, over.BoundBy)

	negative := bytesOf(-1, 50)
	require.Nil(t, negative.Cap)
	require.Nil(t, negative.Headroom)
	require.Equal(t, limits.CapUnlimited, negative.BoundBy)
	require.Equal(t, int64(50), negative.Held)
}
