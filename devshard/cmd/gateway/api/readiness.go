package api

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
)

type modelReadiness struct {
	Model  string          `json:"model"`
	Ready  bool            `json:"ready"`
	Reason readinessReason `json:"reason,omitempty"`
}

type readinessResponse struct {
	Ready  bool             `json:"ready"`
	Models []modelReadiness `json:"models"`
}

// ReadinessByModel is the reason each model is not served, empty for one that is. See README.md, "Readiness".
func (s *Server) ReadinessByModel() map[string]string {
	models := s.readiness()
	byModel := make(map[string]string, len(models))
	for _, model := range models {
		byModel[model.Model] = string(model.Reason)
	}
	return byModel
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	query := r.URL.Query()
	needsEveryModel := false
	if query.Has(readinessAllParameter) {
		parsed, err := strconv.ParseBool(query.Get(readinessAllParameter))
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%s must be true or false, got %q", readinessAllParameter, query.Get(readinessAllParameter)))
			return
		}
		needsEveryModel = parsed
	}
	models := s.readiness()
	if model := query.Get(readinessModelParameter); model != readinessModelAbsent {
		index := slices.IndexFunc(models, func(entry modelReadiness) bool { return entry.Model == model })
		if index < 0 {
			writeError(w, http.StatusNotFound, "unknown model")
			return
		}
		models = models[index : index+1]
	}
	response := readinessResponse{Ready: anyModelReady(models), Models: models}
	if needsEveryModel {
		response.Ready = everyModelReady(models)
	}
	status := http.StatusOK
	if !response.Ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, response)
}

func (s *Server) readiness() []modelReadiness {
	configuration := s.config.Load()
	snapshot := s.snapshots.Snapshot()
	gatewayReason := gatewayUnreadyReason(configuration, snapshot, admission(snapshot, configuration.Modes, s.now(), configuration.Chain.SnapshotMaxAgeSeconds))
	names := slices.Concat(configuration.ModelNames(), s.escrows.Models())
	slices.Sort(names)
	names = slices.Compact(names)
	models := make([]modelReadiness, 0, len(names))
	for _, name := range names {
		reason := gatewayReason
		if reason == readinessNone {
			reason = s.modelUnreadyReason(name, snapshot)
		}
		models = append(models, modelReadiness{Model: name, Ready: reason == readinessNone, Reason: reason})
	}
	return models
}

func (s *Server) modelUnreadyReason(model string, snapshot chain.PhaseSnapshot) readinessReason {
	if !s.escrows.Serves(model) {
		return readinessNoRoutableEscrow
	}
	if !s.limiter.RefusesEvery(model, s.capacity.ForModel(model)) {
		return readinessNone
	}
	if snapshot.RequestsBlocked {
		return readinessPoCNoCapacity
	}
	return readinessNoCapacity
}

func gatewayUnreadyReason(configuration *config.Config, snapshot chain.PhaseSnapshot, refusal error) readinessReason {
	if !configuration.Modes.Enabled {
		return readinessDisabled
	}
	if refusal == nil {
		return readinessNone
	}
	if reason := statusBlockReason(snapshot, refusal); reason != chain.BlockReasonNone {
		return readinessReason(reason)
	}
	return readinessRequestsBlocked
}

func anyModelReady(models []modelReadiness) bool {
	return slices.ContainsFunc(models, func(model modelReadiness) bool { return model.Ready })
}

func everyModelReady(models []modelReadiness) bool {
	return len(models) > 0 && !slices.ContainsFunc(models, func(model modelReadiness) bool { return !model.Ready })
}
