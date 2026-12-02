package api

import (
	"maps"
	"math"
	"net/http"
	"slices"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/escrow"
	"devshard/cmd/gateway/internal/safemath"
	"devshard/cmd/gateway/limits"
)

type capacityTotals struct {
	WindowTokens   float64 `json:"window_tokens"`
	InflightTokens int64   `json:"inflight_tokens"`
	HeadroomTokens int64   `json:"headroom_tokens"`
}

func (t *capacityTotals) add(other capacityTotals) {
	t.WindowTokens += other.WindowTokens
	t.InflightTokens = safemath.AddSaturating(t.InflightTokens, other.InflightTokens)
	t.HeadroomTokens = safemath.AddSaturating(t.HeadroomTokens, other.HeadroomTokens)
}

func totalsOf(windowTokens float64, inflight int64) capacityTotals {
	return capacityTotals{WindowTokens: windowTokens, InflightTokens: inflight, HeadroomTokens: hostHeadroom(windowTokens, inflight)}
}

func hostHeadroom(windowTokens float64, inflight int64) int64 {
	whole := int64(math.MaxInt64)
	if windowTokens < float64(math.MaxInt64) {
		whole = int64(math.Floor(windowTokens))
	}
	return max(whole-inflight, 0)
}

type capacitySide struct {
	FloorTokens        int64 `json:"floor_tokens"`
	InitialTokens      int64 `json:"initial_tokens"`
	StepTokens         int64 `json:"step_tokens"`
	PeakInflightTokens int64 `json:"peak_inflight_tokens"`
	HeadroomTokens     int64 `json:"headroom_tokens"`
}

type capacityHost struct {
	ParticipantKey   string       `json:"participant_key"`
	InflightRequests int64        `json:"inflight_requests"`
	Input            capacitySide `json:"input"`
	Output           capacitySide `json:"output"`
}

func hostOf(window limits.HostWindow) capacityHost {
	return capacityHost{
		ParticipantKey:   window.Participant,
		InflightRequests: window.InflightRequests,
		Input: capacitySide{
			FloorTokens: window.InputFloorTokens, InitialTokens: window.InputInitialTokens, StepTokens: window.InputStepTokens,
			PeakInflightTokens: window.PeakInputTokens, HeadroomTokens: hostHeadroom(window.InputWindowTokens, window.InflightInputTokens),
		},
		Output: capacitySide{
			FloorTokens: window.OutputFloorTokens, InitialTokens: window.OutputInitialTokens, StepTokens: window.OutputStepTokens,
			PeakInflightTokens: window.PeakOutputTokens, HeadroomTokens: hostHeadroom(window.OutputWindowTokens, window.InflightOutputTokens),
		},
	}
}

type capacityCutOff struct {
	Hosts                int   `json:"hosts"`
	InflightRequests     int64 `json:"inflight_requests"`
	InflightInputTokens  int64 `json:"inflight_input_tokens"`
	InflightOutputTokens int64 `json:"inflight_output_tokens"`
}

type capacityLimit struct {
	Cap      *int64           `json:"cap"`
	BoundBy  limits.CapSource `json:"bound_by"`
	Inflight int64            `json:"inflight"`
	Queued   int64            `json:"queued"`
	Headroom *int64           `json:"headroom"`
}

func limitOf(limit limits.Cap, inflight, queued int64) capacityLimit {
	answer := capacityLimit{BoundBy: limit.BoundBy, Inflight: inflight, Queued: queued}
	if limit.BoundBy != limits.CapUnlimited {
		room := max(limit.Limit-inflight, 0)
		answer.Cap, answer.Headroom = &limit.Limit, &room
	}
	return answer
}

type capacityQueuedBytes struct {
	Cap      *int64           `json:"cap"`
	BoundBy  limits.CapSource `json:"bound_by"`
	Held     int64            `json:"held"`
	Headroom *int64           `json:"headroom"`
}

func bytesOf(limit, held int64) capacityQueuedBytes {
	if limit <= 0 {
		return capacityQueuedBytes{BoundBy: limits.CapUnlimited, Held: held}
	}
	room := max(limit-held, 0)
	return capacityQueuedBytes{Cap: &limit, BoundBy: limits.CapConfigured, Held: held, Headroom: &room}
}

type capacityGateway struct {
	NoLiveWeight bool                `json:"no_live_weight"`
	Requests     capacityLimit       `json:"requests"`
	InputTokens  capacityLimit       `json:"input_tokens"`
	OutputTokens capacityLimit       `json:"output_tokens"`
	QueuedBytes  capacityQueuedBytes `json:"queued_bytes"`
}

type capacityHeadroom struct {
	InputTokens   int64          `json:"input_tokens"`
	InputBoundBy  headroomSource `json:"input_bound_by"`
	OutputTokens  int64          `json:"output_tokens"`
	OutputBoundBy headroomSource `json:"output_bound_by"`
}

func headroomOf(hostRoom int64, gateway capacityLimit) (int64, headroomSource) {
	if gateway.Headroom != nil && *gateway.Headroom < hostRoom {
		return *gateway.Headroom, headroomBoundByGateway
	}
	return hostRoom, headroomBoundByHosts
}

type capacityRoom struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

type capacityModel struct {
	Model            string            `json:"model"`
	LiveHosts        int               `json:"live_hosts"`
	CutOff           capacityCutOff    `json:"cut_off"`
	InflightRequests int64             `json:"inflight_requests"`
	Input            capacityTotals    `json:"input"`
	Output           capacityTotals    `json:"output"`
	Gateway          capacityGateway   `json:"gateway"`
	Headroom         capacityHeadroom  `json:"headroom"`
	Rejections       map[string]uint64 `json:"limiter_rejections"`
	Hosts            []capacityHost    `json:"hosts,omitzero"`
}

type capacityNetwork struct {
	InflightRequests int64             `json:"inflight_requests"`
	Input            capacityTotals    `json:"input"`
	Output           capacityTotals    `json:"output"`
	Headroom         capacityRoom      `json:"headroom"`
	Rejections       map[string]uint64 `json:"limiter_rejections"`
}

type capacityAnswer struct {
	Epoch   uint64           `json:"epoch"`
	Network *capacityNetwork `json:"network,omitempty"`
	Models  []capacityModel  `json:"models"`
}

func (s *Server) handleAdminCapacity(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet) {
		return
	}
	if s.limiter == nil || s.capacity == nil || s.hostWindows == nil {
		writeError(w, http.StatusServiceUnavailable, "capacity is not available")
		return
	}
	query := r.URL.Query()
	model, participant := query.Get("model"), query.Get("participant")

	windows := map[string][]limits.HostWindow{}
	for _, window := range s.hostWindows.Snapshot() {
		windows[window.Model] = append(windows[window.Model], window)
	}
	state := s.limiter.Snapshot()
	known := s.capacityModels(windows, state)
	if model != unfiltered && !slices.Contains(known, model) {
		writeError(w, http.StatusNotFound, "unknown model")
		return
	}

	var epoch uint64
	if s.snapshots != nil {
		epoch = escrow.EffectiveEpoch(s.snapshots.Snapshot())
	}
	answer := capacityAnswer{Epoch: epoch, Models: []capacityModel{}}
	filtered := model != unfiltered || participant != unfiltered
	for _, name := range known {
		if (model != unfiltered && name != model) || (participant != unfiltered && !hasParticipant(windows[name], participant)) {
			continue
		}
		entry := s.capacityOf(name, windows[name], state, epoch)
		if filtered {
			entry.Hosts = hostRows(windows[name], participant)
		}
		answer.Models = append(answer.Models, entry)
	}
	if participant != unfiltered && len(answer.Models) == 0 {
		writeError(w, http.StatusNotFound, "unknown participant")
		return
	}
	if !filtered {
		answer.Network = s.networkOf(answer.Models, epoch)
	}
	writeJSON(w, http.StatusOK, answer)
}

func (s *Server) capacityModels(windows map[string][]limits.HostWindow, state limits.LimiterSnapshot) []string {
	names := map[string]bool{}
	for _, name := range s.config.Load().ModelNames() {
		names[name] = true
	}
	for name := range windows {
		names[name] = true
	}
	for name := range state.ByModel {
		names[name] = true
	}
	return slices.Sorted(maps.Keys(names))
}

func hasParticipant(windows []limits.HostWindow, participant string) bool {
	return slices.ContainsFunc(windows, func(window limits.HostWindow) bool { return window.Participant == participant })
}

func hostRows(windows []limits.HostWindow, participant string) []capacityHost {
	rows := make([]capacityHost, 0, len(windows))
	for _, window := range windows {
		if participant == unfiltered || window.Participant == participant {
			rows = append(rows, hostOf(window))
		}
	}
	return rows
}

func (s *Server) capacityOf(model string, windows []limits.HostWindow, state limits.LimiterSnapshot, epoch uint64) capacityModel {
	entry := capacityModel{Model: model}
	for _, window := range windows {
		if window.Cutoff == limits.CutoffOpen {
			entry.CutOff.Hosts++
			entry.CutOff.InflightRequests = safemath.AddSaturating(entry.CutOff.InflightRequests, window.InflightRequests)
			entry.CutOff.InflightInputTokens = safemath.AddSaturating(entry.CutOff.InflightInputTokens, window.InflightInputTokens)
			entry.CutOff.InflightOutputTokens = safemath.AddSaturating(entry.CutOff.InflightOutputTokens, window.InflightOutputTokens)
			continue
		}
		entry.LiveHosts++
		entry.InflightRequests = safemath.AddSaturating(entry.InflightRequests, window.InflightRequests)
		entry.Input.add(totalsOf(window.InputWindowTokens, window.InflightInputTokens))
		entry.Output.add(totalsOf(window.OutputWindowTokens, window.InflightOutputTokens))
	}

	caps := s.limiter.Caps(model, s.capacity.ForModel(model))
	held := state.ByModel[model]
	entry.Gateway = capacityGateway{
		NoLiveWeight: caps.NoLiveWeight,
		Requests:     limitOf(caps.Concurrency, held.Requests, int64(held.QueueDepth)),
		InputTokens:  limitOf(caps.InputTokens, held.InputTokens, held.QueuedInputTokens),
		OutputTokens: limitOf(caps.OutputTokens, held.OutputTokens, held.QueuedOutputTokens),
		QueuedBytes:  bytesOf(state.ConfiguredMaxQueuedBytes, state.QueuedBytes),
	}
	entry.Headroom.InputTokens, entry.Headroom.InputBoundBy = headroomOf(entry.Input.HeadroomTokens, entry.Gateway.InputTokens)
	entry.Headroom.OutputTokens, entry.Headroom.OutputBoundBy = headroomOf(entry.Output.HeadroomTokens, entry.Gateway.OutputTokens)
	if s.limiterBook != nil {
		entry.Rejections = s.limiterBook.LimiterRejectionsFor(epoch, model)
	}
	return entry
}

func (s *Server) networkOf(models []capacityModel, epoch uint64) *capacityNetwork {
	network := &capacityNetwork{}
	for _, entry := range models {
		network.InflightRequests = safemath.AddSaturating(network.InflightRequests, entry.InflightRequests)
		network.Input.add(entry.Input)
		network.Output.add(entry.Output)
		network.Headroom.InputTokens = safemath.AddSaturating(network.Headroom.InputTokens, entry.Headroom.InputTokens)
		network.Headroom.OutputTokens = safemath.AddSaturating(network.Headroom.OutputTokens, entry.Headroom.OutputTokens)
	}
	if s.limiterBook != nil {
		network.Rejections = s.limiterBook.LimiterRejectionsFor(epoch, accounting.AllModels)
	}
	return network
}
