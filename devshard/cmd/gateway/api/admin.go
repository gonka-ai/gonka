package api

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/heightsync"
	"devshard/hostevents"
	"devshard/logging"
)

func (s *Server) handleAdminState(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet) {
		return
	}
	records, err := s.control.ListDevshards(r.Context())
	if writeControlFailure(w, err) {
		return
	}
	statuses, err := s.control.LoadRotationStatuses(r.Context())
	if writeControlFailure(w, err) {
		return
	}
	overrides, err := s.control.LoadOverrides(r.Context())
	if writeControlFailure(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":      s.version,
		"devshards":    devshardViews(records),
		"rotation":     rotationViews(statuses),
		"overrides":    overrides,
		"participants": participantViews(s.config.Load()),
		"status":       s.status(s.routableEscrows()),
	})
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodPut, http.MethodPost) {
		return
	}
	if r.Method == http.MethodGet {
		overrides, err := s.control.LoadOverrides(r.Context())
		if writeControlFailure(w, err) {
			return
		}
		writeJSON(w, http.StatusOK, overrides)
		return
	}
	body, err := readBody(w, r, adminIngestLimit, nil)
	if err != nil {
		s.writeErrorFor(w, err)
		return
	}
	s.settingsWrites.Lock()
	defer s.settingsWrites.Unlock()
	overrides, parseErr, err := s.settingsToApply(r, body)
	if writeControlFailure(w, err) {
		return
	}
	if parseErr != nil {
		writeError(w, http.StatusBadRequest, parseErr.Error())
		return
	}
	if err := s.operations.Reconfigure(r.Context(), overrides); err != nil {
		s.writeErrorFor(w, err)
		return
	}
	if written, err := config.ParseOverrides(body); err == nil {
		written.WarnLegacyKeys()
	}
	inForce := s.config.Load()
	auditAdmin("settings written",
		logkey.Method, r.Method,
		logkey.OpenModels, inForce.OpenModels(),
		logkey.GatewayEnabled, inForce.Modes.Enabled,
		logkey.ParticipantsTrust, inForce.Scheduler.Participants.Trust,
		logkey.ParticipantsShadow, inForce.Scheduler.Participants.Shadow,
		logkey.ParticipantsUnthrottled, inForce.Scheduler.Participants.Unthrottled,
		logkey.ParticipantsByModel, participantViews(inForce).Models,
	)
	writeJSON(w, http.StatusOK, overrides)
}

// settingsToApply reads a PUT as the whole document and a POST as a patch over the stored one. See ../docs/configuration.md.
func (s *Server) settingsToApply(r *http.Request, body []byte) (overrides config.Overrides, parseErr, loadErr error) {
	if r.Method == http.MethodPut {
		overrides, parseErr = config.ParseOverrides(body)
		return overrides, parseErr, nil
	}
	stored, err := s.control.LoadOverrides(r.Context())
	if err != nil {
		return config.Overrides{}, nil, err
	}
	overrides, parseErr = stored.Merged(body)
	return overrides, parseErr, nil
}

// auditAdmin carries the action and its subject, never a request body and never a key value.
func auditAdmin(action string, fields ...any) {
	logging.Info("admin: "+action, fields...)
}

func (s *Server) handleAdminEscrows(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	var request CreateEscrowRequest
	if err := decodeAdminBody(w, r, &request); err != nil {
		s.writeErrorFor(w, badRequestUnlessOversized(err))
		return
	}
	if strings.TrimSpace(request.Model) == "" || request.Amount == 0 {
		writeError(w, http.StatusBadRequest, "model_id and a non-zero amount are required")
		return
	}
	if strings.TrimSpace(request.PrivateKeyEnv) == "" {
		writeError(w, http.StatusBadRequest, ErrPrivateKeyEnvRequired.Error())
		return
	}
	result, err := s.operations.CreateEscrow(r.Context(), request)
	if err != nil {
		s.writeErrorFor(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type suspiciousHostRequest struct {
	ParticipantKey string `json:"participant_key"`
}

func (s *Server) handleAdminSuspiciousHosts(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodPost, http.MethodDelete) {
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"suspicious_hosts": s.suspicious.List()})
		return
	}
	var request suspiciousHostRequest
	if err := decodeAdminBody(w, r, &request); err != nil {
		s.writeErrorFor(w, badRequestUnlessOversized(err))
		return
	}
	participantKey := strings.TrimSpace(request.ParticipantKey)
	if participantKey == "" {
		writeError(w, http.StatusBadRequest, "participant_key is required")
		return
	}
	apply, action := s.markSuspicious, "participant added to the never-trust list"
	if r.Method == http.MethodDelete {
		apply, action = s.suspicious.Remove, "participant removed from the never-trust list"
	}
	if writeControlFailure(w, apply(r.Context(), participantKey)) {
		return
	}
	auditAdmin(action, "participant", participantKey)
	writeJSON(w, http.StatusOK, map[string]any{"suspicious_hosts": s.suspicious.List()})
}

func (s *Server) markSuspicious(ctx context.Context, participantKey string) error {
	if err := s.suspicious.Add(ctx, participantKey); err != nil {
		return err
	}
	s.cache.invalidateParticipant(participantKey)
	return nil
}

func (s *Server) handleAdminUnquarantine(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	var request suspiciousHostRequest
	if err := decodeAdminBody(w, r, &request); err != nil {
		s.writeErrorFor(w, badRequestUnlessOversized(err))
		return
	}
	participantKey := strings.TrimSpace(request.ParticipantKey)
	if participantKey == "" {
		writeError(w, http.StatusBadRequest, "participant_key is required")
		return
	}
	if err := s.operations.Unquarantine(r.Context(), participantKey); err != nil {
		s.writeErrorFor(w, err)
		return
	}
	auditAdmin("participant cutoff cleared", "participant", participantKey)
	writeJSON(w, http.StatusOK, map[string]any{"participant_key": participantKey})
}

func (s *Server) handleAdminResetAccountingEpoch(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	epoch, err := strconv.ParseUint(r.PathValue("epoch"), 10, 64)
	if err != nil || epoch == 0 {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid epoch %q", r.PathValue("epoch")))
		return
	}
	cleared, err := s.operations.ResetAccountingEpoch(r.Context(), epoch)
	if err != nil {
		s.writeErrorFor(w, err)
		return
	}
	auditAdmin("accounting epoch reset", "epoch", epoch, "escrows", cleared)
	writeJSON(w, http.StatusOK, map[string]any{"reset": true, "epoch": epoch, "escrows_removed": cleared})
}

func (s *Server) handleDebugRotation(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet) {
		return
	}
	statuses, err := s.control.LoadRotationStatuses(r.Context())
	if writeControlFailure(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"latest": rotationViews(statuses)})
}

// See ../heights/README.md.
func (s *Server) handleDebugHeightSync(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet) {
		return
	}
	held := s.escrows.Snapshot()
	views := make([]heightsync.OperatorView, 0, len(held))
	for _, state := range held {
		session, live := s.escrows.RoutableSession(state.ID)
		if !live {
			continue
		}
		view := session.HeightSyncView()
		if view.DevshardID == "" {
			view.DevshardID = state.ID
		}
		views = append(views, view)
	}
	headerTime := hostevents.HeaderTimeView{}
	if s.headerTime != nil {
		headerTime = s.headerTime()
	}
	writeJSON(w, http.StatusOK, map[string]any{"escrows": views, "header_time": headerTime})
}

// timeoutClockEscrowDebug is one escrow's clock mode on GET /v1/debug/timeout-clock.
type timeoutClockEscrowDebug struct {
	Escrow                 string                          `json:"escrow"`
	HeightsyncTimeoutClock bool                            `json:"heightsync_timeout_clock"`
	LastMismatch           *headertime.ClockMismatchSample `json:"last_mismatch,omitempty"`
}

// timeoutClockDebugBody is the legacy/stamp divergence snapshot.
// heightsync_timeout_clock is the process mode, set only when one escrow is
// routable. mismatch_total is the process sum of
// devshard_timeout_clock_mismatch_total; /metrics is the rollout series and
// this JSON is that same sum. The top-level last_mismatch is the process's
// latest sample and carries its own escrow id. Each escrow entry repeats the
// sample only when the ids match, so one escrow's mode is not read as
// another's divergence.
type timeoutClockDebugBody struct {
	MismatchTotal          float64                         `json:"mismatch_total"`
	LastMismatch           *headertime.ClockMismatchSample `json:"last_mismatch,omitempty"`
	HeightsyncTimeoutClock *bool                           `json:"heightsync_timeout_clock,omitempty"`
	Escrows                []timeoutClockEscrowDebug       `json:"escrows"`
}

// handleDebugTimeoutClock reports each routable escrow's timeout clock mode and the process mismatch counter. Admin-gated via /v1/debug/. Not a Prometheus series.
func (s *Server) handleDebugTimeoutClock(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet) {
		return
	}
	snap := headertime.TimeoutClockDebug()
	escrows := make([]timeoutClockEscrowDebug, 0)
	for _, state := range s.escrows.Snapshot() {
		session, live := s.escrows.RoutableSession(state.ID)
		if !live {
			continue
		}
		reader, readable := session.(sessionConfigReader)
		if !readable {
			continue
		}
		entry := timeoutClockEscrowDebug{
			Escrow:                 state.ID,
			HeightsyncTimeoutClock: reader.SessionConfig().HeightsyncTimeoutClock,
		}
		if snap.LastMismatch != nil && snap.LastMismatch.Escrow == state.ID {
			entry.LastMismatch = snap.LastMismatch
		}
		escrows = append(escrows, entry)
	}
	body := timeoutClockDebugBody{
		MismatchTotal: snap.MismatchTotal,
		LastMismatch:  snap.LastMismatch,
		Escrows:       escrows,
	}
	if len(escrows) == 1 {
		mode := escrows[0].HeightsyncTimeoutClock
		body.HeightsyncTimeoutClock = &mode
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) handleDebugMemstats(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	memory, err := readMemory()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"alloc":           memory.HeapAlloc,
		"total_alloc":     memory.TotalAlloc,
		"sys":             memory.Sys,
		"heap_alloc":      memory.HeapAlloc,
		"heap_sys":        memory.HeapSys,
		"heap_idle":       memory.HeapIdle,
		"heap_inuse":      memory.HeapInuse,
		"heap_released":   memory.HeapReleased,
		"heap_objects":    memory.HeapObjects,
		"stack_inuse":     memory.StackInuse,
		"next_gc":         memory.NextGC,
		"num_gc":          memory.NumGC,
		"loaded_runtimes": len(s.routableEscrows()),
		"num_goroutine":   runtime.NumGoroutine(),
		"gc_cpu_fraction": memory.GCCPUFraction,
	})
}
