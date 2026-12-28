package metrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"devshard/cmd/gateway/limits"
)

var cutoffStates = limits.AllCutoffStates()

type LimiterSource interface {
	Snapshot() limits.LimiterSnapshot
}

type CapacitySource interface {
	ModelWeights(model string) limits.ModelWeights
}

type ParticipantSource interface {
	Snapshot() []limits.HostWindow
	PoCCeilingSource() limits.PoCCeilingSource
}

// LimitsSources is everything the limits collector reads; Models covers those no request has touched yet.
type LimitsSources struct {
	Limiter       LimiterSource
	Capacity      CapacitySource
	Participants  ParticipantSource
	Models        func() []string
	BufferedBytes func() int64
	OwedVotes     func() int64
	PoCRefusals   func() []limits.PoCRefusal
}

type LimitsCollector struct {
	sources LimitsSources

	inflightRequests               *prometheus.Desc
	bufferedResponseBytes          *prometheus.Desc
	owedTimeoutVotes               *prometheus.Desc
	inflightInputTokens            *prometheus.Desc
	inflightOutputTokens           *prometheus.Desc
	effectiveMaxConcurrent         *prometheus.Desc
	effectiveMaxTokens             *prometheus.Desc
	enforcedMaxConcurrentByModel   *prometheus.Desc
	enforcedMaxTokensByModel       *prometheus.Desc
	enforcedMaxOutputTokensByModel *prometheus.Desc
	inflightRequestsByModel        *prometheus.Desc
	inflightInputTokensByModel     *prometheus.Desc
	inflightOutputTokensByModel    *prometheus.Desc
	queueDepth                     *prometheus.Desc
	queuedInputTokensByModel       *prometheus.Desc
	queuedOutputTokensByModel      *prometheus.Desc
	capacityScale                  *prometheus.Desc
	capacityTotalWeight            *prometheus.Desc
	capacityBaselineWeight         *prometheus.Desc
	capacityWeightsUnobserved      *prometheus.Desc
	participantsTracked            *prometheus.Desc
	participantsExhausted          *prometheus.Desc
	cutoffState                    *prometheus.Desc
	pocCeilingSource               *prometheus.Desc
	pocCeilingTokens               *prometheus.Desc
	pocCeilingHostsAtCeiling       *prometheus.Desc
	pocCeilingRefusals             *prometheus.Desc
}

func NewLimitsCollector(sources LimitsSources) *LimitsCollector {
	return &LimitsCollector{
		sources:                sources,
		inflightRequests:       gaugeDesc("devshard_gateway_inflight_requests", "Current in-flight requests tracked by the gateway limiter."),
		bufferedResponseBytes:  gaugeDesc("devshard_gateway_buffered_response_bytes", "Bytes held for non-streaming replies being assembled, across every request at once."),
		owedTimeoutVotes:       gaugeDesc("devshard_gateway_owed_timeout_votes", "Error-miss claims taken from finished races and not yet posted, waiting out a protocol deadline or a free poster; the execution and refusal votes waiting on the process schedule are not counted."),
		inflightInputTokens:    gaugeDesc("devshard_gateway_inflight_input_tokens", "Current in-flight input tokens tracked by the gateway limiter."),
		inflightOutputTokens:   gaugeDesc("devshard_gateway_inflight_output_tokens", "Current in-flight reserved output tokens tracked by the gateway limiter."),
		effectiveMaxConcurrent: gaugeDesc("devshard_gateway_effective_max_concurrent_requests", "Configured concurrent-request cap, before per-model overrides and capacity scaling."),
		effectiveMaxTokens:     gaugeDesc("devshard_gateway_effective_max_input_tokens_in_flight", "Configured input-token cap, before per-model overrides and capacity scaling."),

		enforcedMaxConcurrentByModel:   gaugeDesc("devshard_gateway_enforced_max_concurrent_requests_by_model", "Concurrent-request cap a model's requests are judged against: its max_concurrent_requests, scaled by capacity only while no baseline weight is known.", "model"),
		enforcedMaxTokensByModel:       gaugeDesc("devshard_gateway_enforced_max_input_tokens_by_model", "Input-token cap a model's requests are judged against: the tighter of the configured cap and the weight-derived one.", "model"),
		enforcedMaxOutputTokensByModel: gaugeDesc("devshard_gateway_enforced_max_output_tokens_by_model", "Output-token cap a model's requests are judged against, derived from the model's weight.", "model"),

		inflightRequestsByModel:     gaugeDesc("devshard_gateway_inflight_requests_by_model", "Current in-flight requests per model.", "model"),
		inflightInputTokensByModel:  gaugeDesc("devshard_gateway_inflight_input_tokens_by_model", "Current in-flight input tokens per model.", "model"),
		inflightOutputTokensByModel: gaugeDesc("devshard_gateway_inflight_output_tokens_by_model", "Current in-flight reserved output tokens per model.", "model"),
		queueDepth:                  gaugeDesc("devshard_gateway_limiter_queue_depth", "Requests waiting for a free slot, per model.", "model"),
		queuedInputTokensByModel:    gaugeDesc("devshard_gateway_limiter_queued_input_tokens_by_model", "Input tokens of the requests waiting for a free slot, per model.", "model"),
		queuedOutputTokensByModel:   gaugeDesc("devshard_gateway_limiter_queued_output_tokens_by_model", "Reserved output tokens of the requests waiting for a free slot, per model.", "model"),
		capacityScale:               gaugeDesc("devshard_gateway_capacity_scale_by_model", "Ratio of current to baseline host weight per model (1.0 = full capacity).", "model"),
		capacityTotalWeight:         gaugeDesc("devshard_gateway_capacity_total_weight_by_model", "Current availability-filtered host weight per model.", "model"),
		capacityBaselineWeight:      gaugeDesc("devshard_gateway_capacity_baseline_weight_by_model", "Baseline steady-state host weight per model.", "model"),
		capacityWeightsUnobserved:   gaugeDesc("devshard_gateway_capacity_weights_unobserved_by_model", "1 while escrow scoring for a model runs on the membership-share fallback because the chain has reported no weights.", "model"),

		participantsTracked:   gaugeDesc("devshard_gateway_participants_tracked", "Participant/model pairs the per-host limiter is tracking."),
		participantsExhausted: gaugeDesc("devshard_gateway_participants_exhausted", "Tracked participant/model pairs that would currently refuse an attempt."),
		cutoffState:           gaugeDesc("devshard_gateway_participant_breaker_state", "Whether a host is currently cut off after repeated faults it never answered, or a failed half-open probe (1 for the current state).", "participant_key", "model", "state"),

		pocCeilingSource:         gaugeDesc("devshard_gateway_poc_ceiling_source_by_model", "1 for the source pricing a model's per-host PoC ceilings: off, preserved weight, or one request per host.", "model", "source"),
		pocCeilingTokens:         gaugeDesc("devshard_gateway_poc_ceiling_tokens_by_model", "Sum of the armed per-host PoC ceilings of a model's hosts, in input or output tokens.", "model", "direction"),
		pocCeilingHostsAtCeiling: gaugeDesc("devshard_gateway_poc_ceiling_hosts_at_ceiling_by_model", "Hosts of a model whose window equals its PoC ceiling.", "model"),
		pocCeilingRefusals:       counterDesc("devshard_gateway_poc_ceiling_refusals_total", "Attempts a host refused at its PoC ceiling, by the path that asked: acquire or overdraft.", "model", "path"),
	}
}

func (c *LimitsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{
		c.inflightRequests, c.bufferedResponseBytes, c.owedTimeoutVotes, c.inflightInputTokens, c.inflightOutputTokens, c.effectiveMaxConcurrent, c.effectiveMaxTokens,
		c.inflightRequestsByModel, c.inflightInputTokensByModel, c.inflightOutputTokensByModel, c.queueDepth, c.queuedInputTokensByModel, c.queuedOutputTokensByModel,
		c.enforcedMaxConcurrentByModel, c.enforcedMaxTokensByModel, c.enforcedMaxOutputTokensByModel,
		c.capacityScale, c.capacityTotalWeight, c.capacityBaselineWeight, c.capacityWeightsUnobserved,
		c.participantsTracked, c.participantsExhausted, c.cutoffState,
		c.pocCeilingSource, c.pocCeilingTokens, c.pocCeilingHostsAtCeiling, c.pocCeilingRefusals,
	} {
		ch <- desc
	}
}

func (c *LimitsCollector) Collect(ch chan<- prometheus.Metric) {
	snapshot := c.sources.Limiter.Snapshot()
	gauge(ch, c.inflightRequests, float64(snapshot.Total.Requests))
	if c.sources.BufferedBytes != nil {
		gauge(ch, c.bufferedResponseBytes, float64(c.sources.BufferedBytes()))
	}
	if c.sources.OwedVotes != nil {
		gauge(ch, c.owedTimeoutVotes, float64(c.sources.OwedVotes()))
	}
	gauge(ch, c.inflightInputTokens, float64(snapshot.Total.InputTokens))
	gauge(ch, c.inflightOutputTokens, float64(snapshot.Total.OutputTokens))
	gauge(ch, c.effectiveMaxConcurrent, float64(snapshot.ConfiguredMaxConcurrentRequests))
	gauge(ch, c.effectiveMaxTokens, float64(snapshot.ConfiguredMaxInputTokensInFlight))

	for _, model := range c.reportedModels(snapshot) {
		inFlight := snapshot.ByModel[model]
		gauge(ch, c.inflightRequestsByModel, float64(inFlight.Requests), model)
		gauge(ch, c.inflightInputTokensByModel, float64(inFlight.InputTokens), model)
		gauge(ch, c.inflightOutputTokensByModel, float64(inFlight.OutputTokens), model)
		gauge(ch, c.queueDepth, float64(inFlight.QueueDepth), model)
		gauge(ch, c.queuedInputTokensByModel, float64(inFlight.QueuedInputTokens), model)
		gauge(ch, c.queuedOutputTokensByModel, float64(inFlight.QueuedOutputTokens), model)
		enforced := snapshot.EnforcedByModel[model]
		gauge(ch, c.enforcedMaxConcurrentByModel, float64(enforced.MaxConcurrentRequests), model)
		gauge(ch, c.enforcedMaxTokensByModel, float64(enforced.MaxInputTokensInFlight), model)
		gauge(ch, c.enforcedMaxOutputTokensByModel, float64(enforced.MaxOutputTokensInFlight), model)
		weights := c.sources.Capacity.ModelWeights(model)
		gauge(ch, c.capacityScale, weights.ScaleFactor, model)
		gauge(ch, c.capacityTotalWeight, weights.CurrentWeight, model)
		gauge(ch, c.capacityBaselineWeight, weights.BaselineWeight, model)
		gauge(ch, c.capacityWeightsUnobserved, boolGauge(weights.WeightsUnobserved), model)
	}

	windows := c.sources.Participants.Snapshot()
	exhausted := 0
	for _, window := range windows {
		if !window.Available {
			exhausted++
		}
		for _, state := range cutoffStates {
			gauge(ch, c.cutoffState, boolGauge(window.Cutoff == state), window.Participant, window.Model, string(state))
		}
	}
	gauge(ch, c.participantsTracked, float64(len(windows)))
	gauge(ch, c.participantsExhausted, float64(exhausted))
	c.collectPoCCeilings(ch, c.reportedModels(snapshot), windows, c.sources.Participants.PoCCeilingSource())
}

func (c *LimitsCollector) collectPoCCeilings(ch chan<- prometheus.Metric, models []string, windows []limits.HostWindow, phaseSource limits.PoCCeilingSource) {
	type ceilings struct {
		input, output  int64
		hostsAtCeiling int
	}
	byModel := make(map[string]*ceilings, len(models))
	for _, window := range windows {
		total, seen := byModel[window.Model]
		if !seen {
			total = &ceilings{}
			byModel[window.Model] = total
		}
		total.input += window.PoCCeilingInputTokens
		total.output += window.PoCCeilingOutputTokens
		if window.AtPoCCeiling() {
			total.hostsAtCeiling++
		}
	}
	for _, model := range models {
		total, tracked := byModel[model]
		if !tracked {
			total = &ceilings{}
		}
		for _, source := range limits.AllPoCCeilingSources() {
			gauge(ch, c.pocCeilingSource, boolGauge(phaseSource == source), model, string(source))
		}
		gauge(ch, c.pocCeilingTokens, float64(total.input), model, directionInput)
		gauge(ch, c.pocCeilingTokens, float64(total.output), model, directionOutput)
		gauge(ch, c.pocCeilingHostsAtCeiling, float64(total.hostsAtCeiling), model)
	}
	if c.sources.PoCRefusals == nil {
		return
	}
	for _, refusal := range c.sources.PoCRefusals() {
		counter(ch, c.pocCeilingRefusals, float64(refusal.Count), refusal.Model, string(refusal.Path))
	}
}

// reportedModels folds the configured list into the live one, so an idle model still reports its capacity.
func (c *LimitsCollector) reportedModels(snapshot limits.LimiterSnapshot) []string {
	var configured []string
	if c.sources.Models != nil {
		configured = c.sources.Models()
	}
	models := make([]string, 0, len(snapshot.ByModel)+len(configured))
	for model := range snapshot.ByModel {
		models = append(models, model)
	}
	added := make(map[string]struct{}, len(configured))
	for _, model := range configured {
		_, live := snapshot.ByModel[model]
		_, alreadyAdded := added[model]
		if live || alreadyAdded {
			continue
		}
		added[model] = struct{}{}
		models = append(models, model)
	}
	return models
}
