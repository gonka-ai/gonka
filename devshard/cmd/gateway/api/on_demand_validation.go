package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"devshard/cmd/gateway/store"
)

const onDemandValidationOff = "on-demand validation is off; turn it on with on_demand_validation_enabled in /v1/admin/settings"

// OnDemandValidations has finished answers validated by another host; *ondemand.Service satisfies it.
type OnDemandValidations interface {
	Request(ctx context.Context, escrowID string, nonce uint64) (store.OnDemandValidation, error)
	Find(ctx context.Context, escrowID string, nonce uint64) (store.OnDemandValidation, bool, error)
}

type onDemandValidationResponse struct {
	EscrowID      string              `json:"escrow_id"`
	Nonce         uint64              `json:"nonce"`
	State         store.OnDemandState `json:"state"`
	Reason        store.OnDemandNote  `json:"reason,omitempty"`
	VotesValid    uint32              `json:"votes_valid"`
	VotesInvalid  uint32              `json:"votes_invalid"`
	VoteThreshold uint32              `json:"vote_threshold"`
	RequestedAt   string              `json:"requested_at"`
	UpdatedAt     string              `json:"updated_at"`
	Executor      string              `json:"executor"`
	Requests      int64               `json:"requests"`
	HostAnswers   map[string]string   `json:"host_answers"`
}

func onDemandValidationView(validation store.OnDemandValidation) onDemandValidationResponse {
	return onDemandValidationResponse{
		EscrowID: validation.EscrowID, Nonce: validation.Nonce, State: validation.State, Reason: validation.Reason,
		VotesValid: validation.VotesValid, VotesInvalid: validation.VotesInvalid, VoteThreshold: validation.VoteThreshold,
		RequestedAt: validation.RequestedAt.UTC().Format(time.RFC3339), UpdatedAt: validation.UpdatedAt.UTC().Format(time.RFC3339),
		Executor: validation.Executor, Requests: validation.Requests, HostAnswers: validation.HostAnswers,
	}
}

func (s *Server) handleAdminOnDemandValidation(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost, http.MethodGet, http.MethodHead) {
		return
	}
	escrowID := r.PathValue("id")
	nonce, err := strconv.ParseUint(r.PathValue("nonce"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "nonce must be a whole number")
		return
	}
	if r.Method == http.MethodPost {
		if !s.config.Load().Modes.OnDemandValidationEnabled {
			writeError(w, http.StatusConflict, onDemandValidationOff)
			return
		}
		auditAdmin("on-demand validation requested", "escrow", escrowID, "nonce", nonce)
		validation, err := s.onDemand.Request(r.Context(), escrowID, nonce)
		if err != nil {
			s.writeOnDemandFailure(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, onDemandValidationView(validation))
		return
	}
	validation, found, err := s.onDemand.Find(r.Context(), escrowID, nonce)
	if err != nil {
		s.writeOnDemandFailure(w, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "no on-demand validation was requested for this answer")
		return
	}
	writeJSON(w, http.StatusOK, onDemandValidationView(validation))
}
