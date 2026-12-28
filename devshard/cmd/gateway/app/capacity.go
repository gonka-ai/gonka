package app

import (
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
)

// modelCapacity's per-weight allowance follows the raw chain phase: it bounds what the hosts can do.
type modelCapacity struct {
	capacity     *limits.Capacity
	snapshots    *chain.PhaseObserver
	config       *config.Holder
	participants *limits.ParticipantLimiter
}

func (m modelCapacity) ForModel(model string) limits.ModelCapacity {
	weights := m.ModelWeights(model)
	concurrency := m.config.Load().For(model).Limits.Concurrency
	budget := concurrency.Budget
	if m.snapshots.Snapshot().RequestsBlocked {
		budget = concurrency.PoCBudget
	}
	room := m.participants.ModelRoom(model)
	return limits.ModelCapacity{
		ScaleFactor:                weights.ScaleFactor,
		CurrentWeight:              weights.CurrentWeight,
		BaselineWeight:             weights.BaselineWeight,
		InputTokensPer10000Weight:  budget.InputTokensPer10000Weight,
		OutputTokensPer10000Weight: budget.OutputTokensPer10000Weight,
		HostRoom:                   room,
	}
}

// ModelWeights folds in relaxed mode first, or PoC zeroes every cap. See README.md, "Relaxed mode, in one place".
func (m modelCapacity) ModelWeights(model string) limits.ModelWeights {
	return m.capacity.ModelWeights(model, m.config.Load().Modes.BlocksRequests(m.snapshots.Snapshot()))
}

// participantWeightsOf is what each host earned for each model, taking the lower of the two views the chain
// keeps: a current weight above the full one must not buy a wider window. See capacity.md, "What a host's weight buys".
func participantWeightsOf(snapshot chain.PhaseSnapshot) map[string]map[string]float64 {
	weights := make(map[string]map[string]float64, len(snapshot.FullWeightsByModel))
	for model, full := range snapshot.FullWeightsByModel {
		current, byModel := snapshot.CurrentWeightsByModel[model]
		if !byModel {
			current = snapshot.CurrentWeights
		}
		earned := make(map[string]float64, len(full))
		for participant, fullWeight := range full {
			earned[participant] = min(fullWeight, current[participant])
		}
		weights[model] = earned
	}
	return weights
}

func pocPhaseOf(snapshot chain.PhaseSnapshot) limits.PoCPhase {
	if !snapshot.RequestsBlocked || (snapshot.BlockReason != chain.BlockReasonPoC && snapshot.BlockReason != chain.BlockReasonConfirmationPoC) {
		return limits.PoCPhaseOff
	}
	switch {
	case snapshot.Preservation == chain.PreservationSnapshot,
		snapshot.Preservation == chain.PreservationLegacy && snapshot.BlockReason == chain.BlockReasonPoC:
		return limits.PoCPhase{Source: limits.PoCCeilingPreserved}
	case snapshot.Preservation == chain.PreservationLegacy, snapshot.Preservation == chain.PreservationCarried:
		return limits.PoCPhase{Source: limits.PoCCeilingFloorOnly}
	}
	return limits.PoCPhaseOff
}

func hostsWeighed(weights map[string]map[string]float64) int {
	hosts := make(map[string]struct{})
	for _, byHost := range weights {
		for participant, weight := range byHost {
			if weight > 0 {
				hosts[participant] = struct{}{}
			}
		}
	}
	return len(hosts)
}

// contextWindowsOf is the context length governance reports per model. See capacity.md, "The participant limiter: IOCW".
func contextWindowsOf(snapshot chain.PhaseSnapshot) map[string]int64 {
	windows := make(map[string]int64, len(snapshot.Models))
	for model, params := range snapshot.Models {
		if params.ContextWindow > 0 && params.ContextWindow <= config.MaxContextTokens {
			windows[model] = int64(params.ContextWindow)
		}
	}
	return windows
}
