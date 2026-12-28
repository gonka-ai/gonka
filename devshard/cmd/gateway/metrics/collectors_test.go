package metrics

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/perf"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/store"
)

const queueWaitYields = 10_000_000

var trackedPricing = limits.WindowPricing{
	FallbackContextTokens: 4_096,
	FallbackOutputTokens:  4_096,
}

func newLimitsHarness(clock *time.Time) (*limits.GatewayLimiter, *limits.Capacity, *limits.ParticipantLimiter) {
	limiter := limits.NewGatewayLimiter(limits.GatewayConfig{MaxConcurrent: 8, MaxInputTokens: 4000})
	participants := limits.NewParticipantLimiter(limits.ParticipantConfig{
		Pricing:       trackedPricing,
		Factors:       limits.CongestionFactors{Soft: 0.85, Hard: 0.70, Severe: 0.50, Cross: 0.90},
		AfterFailures: 1,
		BaseOpen:      time.Minute, MaxOpen: time.Minute,
	}, func() time.Time { return *clock })
	capacity := limits.NewCapacity(participants.Available)
	return limiter, capacity, participants
}

// servingCapacity is the composition root's wrapper reduced to what a collector reads.
type servingCapacity struct{ *limits.Capacity }

func (c servingCapacity) ModelWeights(model string) limits.ModelWeights {
	return c.Capacity.ModelWeights(model, false)
}

// Test flow:
//  1. Build a limits harness (`newLimitsHarness`) with no traffic yet and register a `LimitsCollector`.
//  2. Assert every gauge reports its configured cap or zero traffic: inflight requests, inflight tokens, effective concurrency and token caps, tracked/exhausted participants, and per-model inflight.
//  3. Assert no participant-breaker-state series exists yet.
func TestTheLimitsCollectorReportsTheConfiguredCapsBeforeAnyTraffic(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))

	expectGauge(t, telemetry, "devshard_gateway_inflight_requests", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_inflight_input_tokens", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_effective_max_concurrent_requests", labels{}, 8)
	expectGauge(t, telemetry, "devshard_gateway_effective_max_input_tokens_in_flight", labels{}, 4000)
	expectGauge(t, telemetry, "devshard_gateway_participants_tracked", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_participants_exhausted", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_inflight_requests_by_model", labels{"model": "qwen"}, 0)
	expectSeriesCount(t, telemetry, "devshard_gateway_participant_breaker_state", 0)
}

// Test flow:
//  1. Build a limits harness and register a `LimitsCollector` whose `OwedVotes` source starts at 7.
//  2. Assert the owed-timeout-votes gauge reports 7.
//  3. Change the source to 0 and assert the gauge follows it.
func TestTheLimitsCollectorReportsTheVotesTheShardStillOwes(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	owed := int64(7)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models:    func() []string { return []string{"qwen"} },
		OwedVotes: func() int64 { return owed },
	}))

	expectGauge(t, telemetry, "devshard_gateway_owed_timeout_votes", labels{}, 7)
	owed = 0
	expectGauge(t, telemetry, "devshard_gateway_owed_timeout_votes", labels{}, 0)
}

// Test flow:
//  1. Build a limits harness and register a `LimitsCollector` with no `OwedVotes` source configured.
//  2. Assert no owed-timeout-votes series exists.
func TestTheLimitsCollectorLeavesTheOwedVotesOffWithoutASource(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))

	expectSeriesCount(t, telemetry, "devshard_gateway_owed_timeout_votes", 0)
}

// Test flow:
//  1. Build a limits harness and register a `LimitsCollector`.
//  2. Acquire one request for "qwen" with 250 input and 120 reserved output tokens, a 0.5 scale factor and an output budget of 5000 tokens per 10000 weight on a model of weight 10000.
//  3. Assert the inflight requests, inflight input and output tokens, per-model inflight, and queue-depth gauges report the acquired traffic.
//  4. Assert the unlabelled effective caps still report the configured caps, while the per-model enforced caps report the model's own limits: the configured request ceiling once weight is known, the scaled input ceiling and the weight-derived output budget.
func TestTheLimitsCollectorMatchesTheLimiterAfterTraffic(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))

	if err := limiter.AcquireForModel(context.Background(), "qwen", limits.TokenCost{Input: 250, Output: 120}, 0, limits.ModelCapacity{ScaleFactor: 0.5, CurrentWeight: 10_000, BaselineWeight: 10_000, OutputTokensPer10000Weight: 5_000}); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	expectGauge(t, telemetry, "devshard_gateway_inflight_requests", labels{}, 1)
	expectGauge(t, telemetry, "devshard_gateway_inflight_input_tokens", labels{}, 250)
	expectGauge(t, telemetry, "devshard_gateway_inflight_output_tokens", labels{}, 120)
	expectGauge(t, telemetry, "devshard_gateway_inflight_requests_by_model", labels{"model": "qwen"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_inflight_input_tokens_by_model", labels{"model": "qwen"}, 250)
	expectGauge(t, telemetry, "devshard_gateway_inflight_output_tokens_by_model", labels{"model": "qwen"}, 120)
	expectGauge(t, telemetry, "devshard_gateway_limiter_queue_depth", labels{"model": "qwen"}, 0)
	expectGauge(t, telemetry, "devshard_gateway_effective_max_concurrent_requests", labels{}, 8)
	expectGauge(t, telemetry, "devshard_gateway_effective_max_input_tokens_in_flight", labels{}, 4000)
	expectGauge(t, telemetry, "devshard_gateway_enforced_max_concurrent_requests_by_model", labels{"model": "qwen"}, 8)
	expectGauge(t, telemetry, "devshard_gateway_enforced_max_input_tokens_by_model", labels{"model": "qwen"}, 2000)
	expectGauge(t, telemetry, "devshard_gateway_enforced_max_output_tokens_by_model", labels{"model": "qwen"}, 5000)
}

// Test flow:
//  1. Build a limits harness and register a `LimitsCollector` configured for models "llama" and "qwen".
//  2. Acquire traffic for "qwen" and for "mistral", a model with no configuration (a model can have traffic and be configured at once).
//  3. Assert the per-model series count is 3, and each model's inflight gauge matches its own traffic.
func TestTheLimitsCollectorReportsEveryModelOnce(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"llama", "qwen"} },
	}))

	for _, model := range []string{"qwen", "mistral"} {
		if err := limiter.AcquireForModel(context.Background(), model, limits.TokenCost{Input: 1}, 0, limits.ModelCapacity{ScaleFactor: 1}); err != nil {
			t.Fatalf("acquire %s: %v", model, err)
		}
	}

	expectSeriesCount(t, telemetry, "devshard_gateway_inflight_requests_by_model", 3)
	expectSeriesCount(t, telemetry, "devshard_gateway_capacity_scale_by_model", 3)
	expectGauge(t, telemetry, "devshard_gateway_inflight_requests_by_model", labels{"model": "qwen"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_inflight_requests_by_model", labels{"model": "mistral"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_inflight_requests_by_model", labels{"model": "llama"}, 0)
}

// Test flow:
//  1. Build a limits harness and register a `LimitsCollector` whose configured models list repeats "llama" twice.
//  2. Assert the per-model series count is 2, one per distinct model.
func TestTheLimitsCollectorReportsARepeatedConfiguredModelOnce(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"llama", "llama", "qwen"} },
	}))

	expectSeriesCount(t, telemetry, "devshard_gateway_inflight_requests_by_model", 2)
	expectSeriesCount(t, telemetry, "devshard_gateway_capacity_scale_by_model", 2)
}

// Test flow:
//  1. Build a limits harness and update its capacity with a chain snapshot carrying current and full weights for "qwen".
//  2. Register a `LimitsCollector`.
//  3. Assert the total-weight, baseline-weight, and scale gauges for "qwen" report the values derived from that snapshot.
func TestTheLimitsCollectorReportsCapacityPerModel(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	capacity.Update(chain.PhaseSnapshot{
		CurrentWeightsByModel: map[string]map[string]float64{"qwen": {"gonka1a": 30, "gonka1b": 20}},
		FullWeightsByModel:    map[string]map[string]float64{"qwen": {"gonka1a": 60, "gonka1b": 40}},
	})
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))

	expectGauge(t, telemetry, "devshard_gateway_capacity_total_weight_by_model", labels{"model": "qwen"}, 50)
	expectGauge(t, telemetry, "devshard_gateway_capacity_baseline_weight_by_model", labels{"model": "qwen"}, 100)
	expectGauge(t, telemetry, "devshard_gateway_capacity_scale_by_model", labels{"model": "qwen"}, 0.5)
}

// Test flow:
//  1. Build a limits harness, set an escrow's membership shares before any chain weights arrive, and register a `LimitsCollector`.
//  2. Assert `EscrowWeight` returns the membership-share fallback and the weights-unobserved gauge reports 1.
//  3. Update the capacity with real chain weights.
//  4. Assert `EscrowWeight` now returns the chain-derived weight and the weights-unobserved gauge drops to 0.
func TestTheLimitsCollectorReportsWhileEscrowScoringRunsOnTheMembershipFallback(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	capacity.SetEscrowMembership("7", map[string]float64{"gonka1a": 0.5, "gonka1b": 0.25})
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))

	if weight := capacity.EscrowWeight("7", "qwen"); weight != 0.75 {
		t.Fatalf("EscrowWeight with no chain weights = %v, want the 0.75 membership share: this test never reached the fallback", weight)
	}
	expectGauge(t, telemetry, "devshard_gateway_capacity_weights_unobserved_by_model", labels{"model": "qwen"}, 1)

	capacity.Update(chain.PhaseSnapshot{
		CurrentWeightsByModel: map[string]map[string]float64{"qwen": {"gonka1a": 30, "gonka1b": 20}},
		FullWeightsByModel:    map[string]map[string]float64{"qwen": {"gonka1a": 60, "gonka1b": 40}},
	})

	if weight := capacity.EscrowWeight("7", "qwen"); weight != 20 {
		t.Fatalf("EscrowWeight after the chain reported = %v, want 20: scoring is still on the fallback", weight)
	}
	expectGauge(t, telemetry, "devshard_gateway_capacity_weights_unobserved_by_model", labels{"model": "qwen"}, 0)
}

// Test flow:
//  1. Build a limits harness with no configured models and register a `LimitsCollector`.
//  2. Report a transport-fault result for one participant via `OnResult`.
//  3. Assert the tracked and exhausted participant gauges both report 1, and the breaker-state gauge reports that participant open, not closed.
func TestTheLimitsCollectorReportsAnOpenCutoffAsExhausted(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return nil },
	}))

	participants.OnResult(limits.Result{Participant: "gonka1down", Model: "qwen", Verdict: limits.TransportFault})

	expectGauge(t, telemetry, "devshard_gateway_participants_tracked", labels{}, 1)
	expectGauge(t, telemetry, "devshard_gateway_participants_exhausted", labels{}, 1)
	expectGauge(t, telemetry, "devshard_gateway_participant_breaker_state",
		labels{"participant_key": "gonka1down", "model": "qwen", "state": "open"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_participant_breaker_state",
		labels{"participant_key": "gonka1down", "model": "qwen", "state": "closed"}, 0)
}

// Test flow:
//  1. Build a participant limiter with idle eviction and register a `LimitsCollector` over it (the collector reads the limiter's own snapshot, not a copy).
//  2. Acquire and release for one participant, then acquire for a second, busy participant; assert the breaker-state series count and tracked-participants gauge cover both.
//  3. Advance the clock past the idle-eviction window and acquire again for the busy participant.
//  4. Assert the forgotten participant's series are gone and only the busy participant remains.
func TestTheLimitsCollectorStopsReportingAPairTheLimiterForgot(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	participants := limits.NewParticipantLimiter(limits.ParticipantConfig{
		Pricing:       trackedPricing,
		Factors:       limits.CongestionFactors{Soft: 0.85, Hard: 0.70, Severe: 0.50, Cross: 0.90},
		AfterFailures: 1,
		BaseOpen:      time.Minute, MaxOpen: time.Minute, IdleEviction: time.Hour,
	}, func() time.Time { return clock })
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter:      limits.NewGatewayLimiter(limits.GatewayConfig{MaxConcurrent: 8, MaxInputTokens: 4000}),
		Capacity:     servingCapacity{limits.NewCapacity(participants.Available)},
		Participants: participants,
		Models:       func() []string { return nil },
	}))
	attemptCost := limits.TokenCost{Input: 1_024, Output: 256}
	releaseForgotten, _ := participants.Acquire("gonka1gone", "qwen", attemptCost)
	releaseForgotten()
	participants.Acquire("gonka1busy", "qwen", attemptCost)
	expectSeriesCount(t, telemetry, "devshard_gateway_participant_breaker_state", 6)
	expectGauge(t, telemetry, "devshard_gateway_participants_tracked", labels{}, 2)

	clock = clock.Add(time.Hour + time.Minute)
	participants.Acquire("gonka1busy", "qwen", attemptCost)

	expectSeriesCount(t, telemetry, "devshard_gateway_participant_breaker_state", 3)
	expectGauge(t, telemetry, "devshard_gateway_participants_tracked", labels{}, 1)
}

// Test flow:
//  1. Build a perf tracker and register a `PerfCollector` over it.
//  2. Assert no host-ejected series exists before any sample.
//  3. Record a responsive sample and an acquire for one host; assert the ejected and inflight-requests gauges report it.
//  4. Assert the seconds-per-output-token gauge is absent for a host with no timing samples yet (unmeasured hosts publish no series, so a scrape never shows an invented zero).
//  5. Record ten timed samples and assert the seconds-per-output-token gauge reports their average.
func TestThePerfCollectorMatchesTheTracker(t *testing.T) {
	configuration := config.Defaults()
	clock := time.Unix(1700000000, 0)
	tracker := perf.NewTracker(config.NewHolder(&configuration), func() time.Time { return clock })
	telemetry := New()
	telemetry.Register(NewPerfCollector(tracker))

	expectSeriesCount(t, telemetry, "devshard_gateway_host_ejected", 0)

	tracker.RecordSample(perf.Sample{ParticipantKey: "gonka1host", Model: "qwen", Responsive: true})
	tracker.Acquire("gonka1host", "model-a")

	expectGauge(t, telemetry, "devshard_gateway_host_ejected", labels{"participant_key": "gonka1host", "model": "qwen"}, 0)
	expectGauge(t, telemetry, "devshard_gateway_host_inflight_requests", labels{"participant_key": "gonka1host"}, 1)

	expectSeriesCount(t, telemetry, "devshard_gateway_host_seconds_per_output_token", 0)

	for range 10 {
		tracker.RecordSample(perf.Sample{ParticipantKey: "gonka1host", Model: "qwen", Responsive: true, TimePerOutputToken: 25 * time.Millisecond})
	}

	expectGauge(t, telemetry, "devshard_gateway_host_seconds_per_output_token",
		labels{"participant_key": "gonka1host", "model": "qwen"}, 0.025)
}

type fixedEscrows struct{ states []registry.EscrowState }

func (f fixedEscrows) Snapshot() []registry.EscrowState { return f.states }

// Test flow:
//  1. Register a `RegistryCollector` backed by `fixedEscrows` reporting two escrows, one accepting traffic and one not, plus escrow-weight, availability, and drain-close-failure sources.
//  2. Assert the active, active-requests, escrow-weight, and blocked-participants gauges report each escrow's own state.
//  3. Assert the drain-close-failures counter reports the source's value.
//  4. Assert no participant-limited series exists.
func TestTheRegistryCollectorReportsEveryPublishedEscrow(t *testing.T) {
	telemetry := New()
	telemetry.Register(NewRegistryCollector(RegistrySources{
		Escrows: fixedEscrows{states: []registry.EscrowState{
			{ID: "7", Model: "qwen", Accepting: true, InFlight: 3, Participants: []string{"gonka1a", "gonka1b"}},
			{ID: "9", Model: "qwen", Accepting: false, InFlight: 0, Participants: []string{"gonka1a"}},
		}},
		EscrowWeight: func(escrowID, _ string) float64 {
			if escrowID == "7" {
				return 42
			}
			return 0
		},
		Available:          func(participant, _ string) bool { return participant != "gonka1b" },
		DrainCloseFailures: func() int64 { return 4 },
	}))

	expectGauge(t, telemetry, "devshard_runtime_active", labels{"devshard_id": "7", "model": "qwen"}, 1)
	expectGauge(t, telemetry, "devshard_runtime_active", labels{"devshard_id": "9", "model": "qwen"}, 0)
	expectGauge(t, telemetry, "devshard_runtime_active_requests", labels{"devshard_id": "7", "model": "qwen"}, 3)
	expectGauge(t, telemetry, "devshard_gateway_escrow_weight", labels{"devshard_id": "7"}, 42)
	expectGauge(t, telemetry, "devshard_gateway_escrow_blocked_participants", labels{"devshard_id": "7", "model": "qwen"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_escrow_blocked_participants", labels{"devshard_id": "9", "model": "qwen"}, 0)
	expectCounter(t, telemetry, "devshard_gateway_escrow_drain_close_failures_total", labels{}, 4)
	expectAbsent(t, telemetry, "devshard_gateway_escrow_participant_limited")
}

// Test flow:
//  1. Register a `RegistryCollector` backed by an empty `fixedEscrows`.
//  2. Assert the active and escrow-weight series counts are both zero.
func TestTheRegistryCollectorIsSilentOnAnEmptyRegistry(t *testing.T) {
	telemetry := New()
	telemetry.Register(NewRegistryCollector(RegistrySources{Escrows: fixedEscrows{}}))

	expectSeriesCount(t, telemetry, "devshard_runtime_active", 0)
	expectSeriesCount(t, telemetry, "devshard_gateway_escrow_weight", 0)
}

type fixedPhases struct{ snapshot chain.PhaseSnapshot }

func (f fixedPhases) Snapshot() chain.PhaseSnapshot { return f.snapshot }

// Test flow:
//  1. Register a `ChainCollector` backed by a `fixedPhases` snapshot carrying a block height, epoch, a blocked-requests reason, a max nonce, and a stale `LastUpdatedAt`.
//  2. Assert every chain gauge (block height, epoch switch height, epoch index, max nonce, requests blocked, snapshot age, snapshot health) reports the snapshot's own values.
//  3. Assert the epoch-phase and block-reason gauges report only the snapshot's own phase and reason as 1, every other value as 0.
func TestTheChainCollectorMatchesThePublishedSnapshot(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	telemetry := New()
	telemetry.Register(NewChainCollector(fixedPhases{snapshot: chain.PhaseSnapshot{
		BlockHeight:            904,
		EpochSwitchBlockHeight: 1000,
		EpochIndex:             12,
		EpochPhase:             chain.EpochPhasePoCValidate,
		RequestsBlocked:        true,
		BlockReason:            chain.BlockReasonPoC,
		MaxNonce:               19800,
		LastUpdatedAt:          clock.Add(-3 * time.Second),
		LastError:              "dial tcp: refused",
	}}, func() time.Time { return clock }))

	expectGauge(t, telemetry, "devshard_gateway_chain_block_height", labels{}, 904)
	expectGauge(t, telemetry, "devshard_gateway_chain_epoch_switch_block_height", labels{}, 1000)
	expectGauge(t, telemetry, "devshard_gateway_chain_epoch_index", labels{}, 12)
	expectGauge(t, telemetry, "devshard_gateway_chain_max_nonce", labels{}, 19800)
	expectGauge(t, telemetry, "devshard_gateway_chain_requests_blocked", labels{}, 1)
	expectGauge(t, telemetry, "devshard_gateway_chain_snapshot_age_seconds", labels{}, 3)
	expectGauge(t, telemetry, "devshard_gateway_chain_snapshot_healthy", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_chain_epoch_phase", labels{"phase": "PoCValidate"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_chain_epoch_phase", labels{"phase": "Inference"}, 0)
	expectGauge(t, telemetry, "devshard_gateway_chain_block_reason", labels{"reason": "poc"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_chain_block_reason", labels{"reason": "none"}, 0)
}

// Test flow:
//  1. Register a `ChainCollector` backed by a zero-value `fixedPhases` snapshot.
//  2. Assert the block-height, requests-blocked, and snapshot-age gauges report zero, the snapshot-healthy gauge reports 1, and the block-reason gauge reports "none".
func TestTheChainCollectorReportsTheZeroSnapshot(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	telemetry := New()
	telemetry.Register(NewChainCollector(fixedPhases{}, func() time.Time { return clock }))

	expectGauge(t, telemetry, "devshard_gateway_chain_block_height", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_chain_requests_blocked", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_chain_snapshot_age_seconds", labels{}, 0)
	expectGauge(t, telemetry, "devshard_gateway_chain_snapshot_healthy", labels{}, 1)
	expectGauge(t, telemetry, "devshard_gateway_chain_block_reason", labels{"reason": "none"}, 1)
}

type fixedLedger struct{ stats store.LedgerStats }

func (f fixedLedger) Stats() store.LedgerStats { return f.stats }

// Test flow:
//  1. Register an `AccountingCollector` backed by a `fixedLedger` reporting written, dropped, failed, and sweep-failed counts.
//  2. Assert the rows-written counter reports the written count.
//  3. Assert the rows-lost counter reports the dropped count under cause "shed" and the failed count under cause "write_failed".
//  4. Assert the retention-sweeps-failed counter reports its own count.
func TestTheAccountingCollectorReportsEveryRowTheLedgerLost(t *testing.T) {
	telemetry := New()
	telemetry.Register(NewAccountingCollector(fixedLedger{
		stats: store.LedgerStats{Written: 91, Dropped: 7, Failed: 2, SweepFailed: 3},
	}))

	expectCounter(t, telemetry, "devshard_gateway_accounting_rows_written_total", labels{}, 91)
	expectCounter(t, telemetry, "devshard_gateway_accounting_rows_lost_total", labels{"cause": "shed"}, 7)
	expectCounter(t, telemetry, "devshard_gateway_accounting_rows_lost_total", labels{"cause": "write_failed"}, 2)
	expectCounter(t, telemetry, "devshard_gateway_accounting_retention_sweeps_failed_total", labels{}, 3)
}

type fixedOwedVotes struct{ stats store.OwedVoteStats }

func (f fixedOwedVotes) Stats() store.OwedVoteStats { return f.stats }

// Test flow:
//  1. Register an `OwedVotesCollector` backed by a `fixedOwedVotes` reporting dropped, failed and refused-prune counts.
//  2. Assert the writes-lost counter reports the dropped count under cause "shed" and the failed count under cause "write_failed", and the refused prunes have their own counter.
func TestTheOwedVotesCollectorReportsEveryWriteTheStoreLost(t *testing.T) {
	telemetry := New()
	telemetry.Register(NewOwedVotesCollector(fixedOwedVotes{stats: store.OwedVoteStats{Dropped: 5, Failed: 3, PruneFailed: 2}}))

	expectCounter(t, telemetry, "devshard_gateway_owed_vote_writes_lost_total", labels{"cause": "shed"}, 5)
	expectCounter(t, telemetry, "devshard_gateway_owed_vote_writes_lost_total", labels{"cause": "write_failed"}, 3)
	expectCounter(t, telemetry, "devshard_gateway_owed_vote_prunes_failed_total", labels{}, 2)
}

// Test flow:
//  1. Build a limits harness and register a `LimitsCollector`.
//  2. Acquire one request for a participant and model (a window is per participant and per model), keeping it held.
//  3. Gather every metric family.
//  4. Assert no family name is a per-host window series or carries "participant_window", since that state belongs to the admin hosts endpoint rather than the scrape.
func TestTheLimitsCollectorKeepsHostWindowsOffTheScrape(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	limiter, capacity, participants := newLimitsHarness(&clock)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))
	release, admitted := participants.Acquire("gonka1a", "qwen", limits.TokenCost{Input: 1_024, Output: 256})
	if admitted != limits.AdmissionOpen {
		t.Fatal("the harness limiter refused the first request")
	}
	defer release()

	gathered, err := telemetry.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	for _, family := range gathered {
		if strings.HasPrefix(family.GetName(), "devshard_gateway_host_") || strings.Contains(family.GetName(), "participant_window") {
			t.Errorf("family %s is on the scrape: per-host window state belongs to /v1/admin/hosts, where its cardinality costs nothing", family.GetName())
		}
	}
}

// Test flow:
//  1. Build a limits harness with a limiter that admits one request at a time and waits up to five seconds for a slot, and register a `LimitsCollector`.
//  2. Hold the only slot and queue a second "qwen" request of 30 input and 9 reserved output tokens.
//  3. Assert the queue-depth gauge is 1 and the queued input and output token gauges report the waiter's 30 and 9 tokens.
//  4. Release the slot, wait for the queued request, and assert the queued token gauges return to 0.
func TestTheLimitsCollectorReportsTheTokensOfTheRequestsWaitingForASlot(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	_, capacity, participants := newLimitsHarness(&clock)
	limiter := limits.NewGatewayLimiter(limits.GatewayConfig{MaxConcurrent: 1, MaxInputTokens: 4000, AcquireWait: 5 * time.Second})
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))
	scale := limits.ModelCapacity{ScaleFactor: 1}
	if err := limiter.AcquireForModel(context.Background(), "qwen", limits.TokenCost{Input: 1}, 0, scale); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	queued := make(chan error, 1)
	go func() {
		queued <- limiter.AcquireForModel(context.Background(), "qwen", limits.TokenCost{Input: 30, Output: 9}, 0, scale)
	}()
	for yields := 0; limiter.Snapshot().Total.QueueDepth != 1; yields++ {
		if yields == queueWaitYields {
			t.Fatalf("the second request never reached the limiter's queue within %d scheduler yields", queueWaitYields)
		}
		runtime.Gosched()
	}

	expectGauge(t, telemetry, "devshard_gateway_limiter_queue_depth", labels{"model": "qwen"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_limiter_queued_input_tokens_by_model", labels{"model": "qwen"}, 30)
	expectGauge(t, telemetry, "devshard_gateway_limiter_queued_output_tokens_by_model", labels{"model": "qwen"}, 9)

	limiter.ReleaseForModel("qwen", limits.TokenCost{Input: 1})
	if err := <-queued; err != nil {
		t.Fatalf("queued acquire = %v, want nil once the slot was released", err)
	}
	expectGauge(t, telemetry, "devshard_gateway_limiter_queued_input_tokens_by_model", labels{"model": "qwen"}, 0)
	expectGauge(t, telemetry, "devshard_gateway_limiter_queued_output_tokens_by_model", labels{"model": "qwen"}, 0)
	limiter.ReleaseForModel("qwen", limits.TokenCost{Input: 30, Output: 9})
}

// Test flow:
//  1. Build a participant limiter whose PoC rate buys one 4096-token request per 10000 weight, observe a weight of 10000 for "qwen" under a preserved PoC phase, and register a `LimitsCollector` over it.
//  2. Take the one request the ceiling allows, then refuse a plain acquire and a forced send past it.
//  3. Assert the per-model gauges report the preserved source, the 4096-token ceilings, one host at its ceiling, and one refusal on each path.
//  4. Assert every new family is labelled by model, never by participant.
func TestTheLimitsCollectorReportsThePoCCeilingPerModel(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	participants := limits.NewParticipantLimiter(limits.ParticipantConfig{
		Pricing: limits.WindowPricing{
			InputTokensPer10000Weight: 8_192, OutputTokensPer10000Weight: 8_192,
			PoCInputTokensPer10000Weight: 4_096, PoCOutputTokensPer10000Weight: 4_096,
			FallbackContextTokens: 4_096, FallbackOutputTokens: 4_096,
		},
		Factors: limits.CongestionFactors{Soft: 0.85, Hard: 0.70, Severe: 0.50, Cross: 0.90},
	}, func() time.Time { return clock })
	limiter := limits.NewGatewayLimiter(limits.GatewayConfig{MaxConcurrent: 8, MaxInputTokens: 4000})
	capacity := limits.NewCapacity(participants.Available)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} }, PoCRefusals: participants.PoCRefusals,
	}))
	participants.ObserveWeights(map[string]map[string]float64{"qwen": {"gonka1aaaa": 10_000}},
		limits.PoCPhase{Source: limits.PoCCeilingPreserved})
	request := limits.TokenCost{Input: 4_096, Output: 4_096}
	release, admission := participants.Acquire("gonka1aaaa", "qwen", request)
	if admission != limits.AdmissionOpen {
		t.Fatalf("the first request = %q, want it admitted", admission)
	}
	defer release()
	if _, admission = participants.Acquire("gonka1aaaa", "qwen", request); admission != limits.AdmissionWindowFull {
		t.Fatalf("the second acquire = %q, want the full window", admission)
	}
	if _, admission = participants.Overdraft("gonka1aaaa", "qwen", request); admission != limits.AdmissionPoCCeiling {
		t.Fatalf("the forced send = %q, want the PoC ceiling", admission)
	}

	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_source_by_model", labels{"model": "qwen", "source": "preserved"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_source_by_model", labels{"model": "qwen", "source": "off"}, 0)
	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_tokens_by_model", labels{"model": "qwen", "direction": "input"}, 4_096)
	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_tokens_by_model", labels{"model": "qwen", "direction": "output"}, 4_096)
	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_hosts_at_ceiling_by_model", labels{"model": "qwen"}, 1)
	expectCounter(t, telemetry, "devshard_gateway_poc_ceiling_refusals_total", labels{"model": "qwen", "path": "acquire"}, 1)
	expectCounter(t, telemetry, "devshard_gateway_poc_ceiling_refusals_total", labels{"model": "qwen", "path": "overdraft"}, 1)
	gathered, err := telemetry.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range gathered {
		if !strings.HasPrefix(family.GetName(), "devshard_gateway_poc_ceiling_") {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "model", "source", "direction", "path":
				default:
					t.Errorf("family %s carries the label %q, want model-level labels only", family.GetName(), label.GetName())
				}
			}
		}
	}
}

// Test flow:
//  1. Build a participant limiter that tracks no host, observe a weight for "qwen" under a floor-only PoC phase, and register a `LimitsCollector` over it that reports "qwen".
//  2. Assert the ceiling source gauge names floor-only for "qwen" and not off, because it reads the limiter's phase, not the hosts it tracks.
//  3. Lift the phase and assert the gauge returns to off.
func TestThePoCCeilingSourceFollowsThePhaseForAModelWithNoTrackedHost(t *testing.T) {
	participants := limits.NewParticipantLimiter(limits.ParticipantConfig{}, time.Now)
	limiter := limits.NewGatewayLimiter(limits.GatewayConfig{MaxConcurrent: 8, MaxInputTokens: 4000})
	capacity := limits.NewCapacity(participants.Available)
	telemetry := New()
	telemetry.Register(NewLimitsCollector(LimitsSources{
		Limiter: limiter, Capacity: servingCapacity{capacity}, Participants: participants,
		Models: func() []string { return []string{"qwen"} },
	}))
	weights := map[string]map[string]float64{"qwen": {"gonka1aaaa": 10_000}}

	participants.ObserveWeights(weights, limits.PoCPhase{Source: limits.PoCCeilingFloorOnly})
	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_source_by_model", labels{"model": "qwen", "source": "floor_only"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_source_by_model", labels{"model": "qwen", "source": "off"}, 0)

	participants.ObserveWeights(weights, limits.PoCPhaseOff)
	expectGauge(t, telemetry, "devshard_gateway_poc_ceiling_source_by_model", labels{"model": "qwen", "source": "off"}, 1)
}
