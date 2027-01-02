package state

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"devshard/heightsync"
	"devshard/logging"
	"devshard/storage"
	"devshard/types"
)

const stateClockWindowFactor = 3

func autoSealInterval(cfg types.SessionConfig) uint64 {
	n := cfg.AutoSealEveryNNonces
	if n == 0 {
		return uint64(types.DefaultAutoSealEveryNNonces)
	}
	return uint64(n)
}

func (sm *StateMachine) autoSealIntervalLocked() uint64 {
	return autoSealInterval(sm.state.Config)
}

func shouldAutoSealAtNonce(interval uint64, nonce uint64) bool {
	if interval == 0 {
		return true
	}
	return nonce%interval == 0
}

func FinishedClockRequiredSeconds(graceSeconds, executionTimeout int64) int64 {
	if graceSeconds < 0 {
		graceSeconds = 0
	}
	if executionTimeout < 0 {
		executionTimeout = 0
	}
	if graceSeconds > math.MaxInt64-executionTimeout {
		return math.MaxInt64
	}
	return graceSeconds + executionTimeout
}

func AutoSealEveryNNonces() uint64 {
	return uint64(types.DefaultAutoSealEveryNNonces)
}

func ShouldAutoSealAtNonce(nonce uint64) bool {
	return shouldAutoSealAtNonce(AutoSealEveryNNonces(), nonce)
}

func NextAutoSealNonce(after uint64) uint64 {
	return nextAutoSealNonceAtInterval(AutoSealEveryNNonces(), after)
}

func nextAutoSealNonceAtInterval(interval uint64, after uint64) uint64 {
	n := after + 1
	if interval == 0 {
		return n
	}
	if r := n % interval; r != 0 {
		n += interval - r
	}
	return n
}

func cloneCommittedInferenceEntries(src map[uint64][]byte) map[uint64][]byte {
	if len(src) == 0 {
		return make(map[uint64][]byte)
	}
	dst := make(map[uint64][]byte, len(src))
	for id, entry := range src {
		dst[id] = append([]byte(nil), entry...)
	}
	return dst
}

func (sm *StateMachine) hasCommittedInferenceLocked(id uint64) bool {
	_, ok := sm.committedEntries[id]
	return ok
}

func (sm *StateMachine) updateCommittedEntryLocked(id uint64, rec *types.InferenceRecord) error {
	entry, err := marshalInferenceEntry(id, rec)
	if err != nil {
		return err
	}
	if prev, ok := sm.committedEntries[id]; ok {
		if bytes.Equal(prev, entry) {
			sm.syncOwedLocked(id)
			return nil
		}
		sm.subLiveEntryLocked(prev)
	}
	if j := sm.journal; j != nil {
		j.committed.touch(sm.committedEntries, id)
	}
	sm.addLiveEntryLocked(entry)
	sm.committedEntries[id] = entry
	sm.syncOwedLocked(id)
	return nil
}

func (sm *StateMachine) deleteCommittedEntryLocked(id uint64) {
	prev, ok := sm.committedEntries[id]
	if !ok {
		return
	}
	if j := sm.journal; j != nil {
		j.committed.touch(sm.committedEntries, id)
	}
	sm.subLiveEntryLocked(prev)
	delete(sm.committedEntries, id)
}

func (sm *StateMachine) addLiveEntryLocked(entry []byte) {
	addLivePoint(&sm.liveEntrySum, entry)
}

func (sm *StateMachine) subLiveEntryLocked(entry []byte) {
	subLivePoint(&sm.liveEntrySum, entry)
}

func (sm *StateMachine) applyCommittedMapDiffLocked(prev, next map[uint64][]byte) {
	for id, oldEntry := range prev {
		newEntry, ok := next[id]
		if !ok {
			sm.subLiveEntryLocked(oldEntry)
			continue
		}
		if !bytes.Equal(oldEntry, newEntry) {
			sm.subLiveEntryLocked(oldEntry)
			sm.addLiveEntryLocked(newEntry)
		}
	}
	for id, newEntry := range next {
		if _, ok := prev[id]; !ok {
			sm.addLiveEntryLocked(newEntry)
		}
	}
}

func (sm *StateMachine) rebuildCommittedEntriesLocked() {
	next := make(map[uint64][]byte, len(sm.state.Inferences))
	for id, rec := range sm.state.Inferences {
		entry, err := marshalInferenceEntry(id, rec)
		if err != nil {
			logging.Error("failed to rebuild committed inference entry",
				"subsystem", "state",
				"inference_id", id,
				"error", err,
			)
			continue
		}
		next[id] = entry
	}
	sm.liveEntrySum = sumLivePointsFromEntries(next)
	sm.committedEntries = next
	sm.rebuildOwedLocked()
}

func (sm *StateMachine) hydrateCommittedInferenceLocked(id uint64) (*types.InferenceRecord, error) {
	entry, ok := sm.committedEntries[id]
	if !ok {
		return nil, fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, id)
	}
	entryID, rec, err := unmarshalInferenceEntry(entry)
	if err != nil {
		return nil, err
	}
	if entryID != id {
		return nil, fmt.Errorf("committed inference mismatch: entry %d, requested %d", entryID, id)
	}
	return rec, nil
}

type rootComponents struct {
	hostStatsHash  []byte
	inferencesHash []byte
	warmKeysHash   []byte
	heightSyncHash []byte
	restHash       []byte
	root           []byte
}

func (sm *StateMachine) rootComponentsLocked() (rootComponents, error) {
	st := sm.state
	hs := types.HeightSyncEscrowCommitFromState(st)
	acc := sealedAccBytes32(st.SealedAcc)
	hostStatsHash, err := computeHostStatsHash(st.HostStats)
	if err != nil {
		return rootComponents{}, err
	}
	liveHash, err := sm.liveInferencesHashLocked()
	if err != nil {
		return rootComponents{}, err
	}
	warmKeysHash := computeWarmKeysHash(st.WarmKeys)
	heightSyncHash := hashHeightSyncEscrow(hs)
	restHash := restHashFromV2Parts(st.Balance, acc, liveHash, warmKeysHash, heightSyncHash)
	return rootComponents{
		hostStatsHash:  hostStatsHash,
		inferencesHash: liveHash,
		warmKeysHash:   warmKeysHash,
		heightSyncHash: heightSyncHash,
		restHash:       restHash,
		root:           ComputeStateRootFromRestHash(hostStatsHash, restHash, st.Fees, st.Phase, st.StateRootAndProtocolVersion),
	}, nil
}

// See docs/state-root.md, "Live set".
func (sm *StateMachine) liveInferencesHashLocked() ([]byte, error) {
	live := sm.state.Inferences
	entries := sm.committedEntries
	if len(entries) != len(live) {
		return nil, fmt.Errorf("committed inference entries %d != live inferences %d", len(entries), len(live))
	}
	if j := sm.journal; j != nil {
		if err := sm.checkTouchedLiveCommittedLocked(j); err != nil {
			return nil, err
		}
	}
	enc := encodeLivePoint(&sm.liveEntrySum)
	out := make([]byte, len(enc))
	copy(out, enc[:])
	return out, nil
}

func (sm *StateMachine) checkTouchedLiveCommittedLocked(j *mutationJournal) error {
	check := func(id uint64) error {
		rec, liveOK := sm.state.Inferences[id]
		entry, entryOK := sm.committedEntries[id]
		if liveOK != entryOK {
			if liveOK {
				return fmt.Errorf("committed inference entries missing live inference %d", id)
			}
			return fmt.Errorf("committed inference entries has orphan inference %d not in live set", id)
		}
		if !liveOK {
			return nil
		}
		if rec == nil {
			return fmt.Errorf("committed inference entries missing live inference %d", id)
		}
		want, err := marshalInferenceEntry(id, rec)
		if err != nil {
			return fmt.Errorf("marshal live inference %d: %w", id, err)
		}
		if !bytes.Equal(want, entry) {
			return fmt.Errorf("committed inference entry for %d does not match live record", id)
		}
		return nil
	}
	for id := range j.inferences.pre {
		if err := check(id); err != nil {
			return err
		}
	}
	for id := range j.committed.pre {
		if j.inferences.seen(id) {
			continue
		}
		if err := check(id); err != nil {
			return err
		}
	}
	return nil
}

func (sm *StateMachine) auditLiveCommittedLocked() error {
	return auditLiveAgainst(sm.state.Inferences, sm.committedEntries)
}

func auditLiveAgainst(live map[uint64]*types.InferenceRecord, entries map[uint64][]byte) error {
	if len(entries) != len(live) {
		return fmt.Errorf("committed inference entries %d != live inferences %d", len(entries), len(live))
	}
	for id := range live {
		if _, ok := entries[id]; !ok {
			return fmt.Errorf("committed inference entries missing live inference %d", id)
		}
	}
	return nil
}

func (sm *StateMachine) computeStateRootLocked() ([]byte, error) {
	parts, err := sm.rootComponentsLocked()
	if err != nil {
		return nil, err
	}
	return parts.root, nil
}

func (sm *StateMachine) ExportCommittedEntries() map[uint64][]byte {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return cloneCommittedInferenceEntries(sm.committedEntries)
}

// See docs/state-root.md, "Live set".
func (sm *StateMachine) RestoreCommittedEntries(entries map[uint64][]byte) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if len(entries) == 0 {
		sm.rebuildCommittedEntriesLocked()
		return sm.auditLiveCommittedLocked()
	}
	next := cloneCommittedInferenceEntries(entries)
	for id, rec := range sm.state.Inferences {
		entry, err := marshalInferenceEntry(id, rec)
		if err != nil {
			logging.Error("failed to refresh live committed entry during restore",
				"subsystem", "state",
				"inference_id", id,
				"error", err,
			)
			continue
		}
		next[id] = entry
	}
	if err := auditLiveAgainst(sm.state.Inferences, next); err != nil {
		return err
	}
	sm.applyCommittedMapDiffLocked(sm.committedEntries, next)
	sm.committedEntries = next
	return nil
}

func (sm *StateMachine) ExportSealedNonces() map[uint64]uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if len(sm.sealedNonces) == 0 {
		return nil
	}
	out := make(map[uint64]uint64, len(sm.sealedNonces))
	for id, n := range sm.sealedNonces {
		out[id] = n
	}
	return out
}

func (sm *StateMachine) RestoreSealedNonces(nonces map[uint64]uint64) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.sealedNonces = make(map[uint64]uint64, len(nonces))
	for id, n := range nonces {
		sm.sealedNonces[id] = n
	}
}

func (sm *StateMachine) GetCommittedRecord(id uint64) (types.InferenceRecord, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if rec, ok := sm.state.Inferences[id]; ok {
		return *rec, true
	}
	rec, err := sm.hydrateCommittedInferenceLocked(id)
	if err != nil {
		return types.InferenceRecord{}, false
	}
	return *rec, true
}

func (sm *StateMachine) drainLiveIntoSealedAccLocked(sealNonce uint64) error {
	if len(sm.state.Inferences) == 0 {
		return nil
	}

	ids := make([]uint64, 0, len(sm.state.Inferences))
	for id := range sm.state.Inferences {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	due := make(map[uint64]bool, len(ids))
	for _, id := range ids {
		ok, err := sm.liveTimeoutDueAtDrainLocked(sm.state.Inferences[id], sealNonce)
		if err != nil {
			return fmt.Errorf("drain live inference %d: %w", id, err)
		}
		due[id] = ok
	}

	cur := sealedAccBytes32(sm.state.SealedAcc)

	for _, id := range ids {
		rec, _ := sm.inferenceForWriteLocked(id)
		sm.settleLiveRecordLocked(rec, due[id])
		if err := sm.updateCommittedEntryLocked(id, rec); err != nil {
			return fmt.Errorf("drain live inference %d: %w", id, err)
		}
		entry := append([]byte(nil), sm.committedEntries[id]...)
		cur = FoldSealedAccumulator(cur, sealNonce, id, entry)
		sm.setSealedNonceLocked(id, sealNonce)
		sm.deleteCommittedEntryLocked(id)
		if err := sm.upsertInferenceObsLocked(id, sealNonce, rec); err != nil {
			return fmt.Errorf("persist sealed inference %d during drain: %w", id, err)
		}
		sm.deleteInferenceLocked(id)
	}
	sm.state.SealedAcc = append([]byte(nil), cur[:]...)
	return nil
}

func sealEligibleStatus(s types.InferenceStatus) bool {
	switch s {
	case types.StatusFinished, types.StatusValidated, types.StatusInvalidated, types.StatusTimedOut:
		return true
	default:
		return false
	}
}

func terminalAutoSealStatus(s types.InferenceStatus) bool {
	switch s {
	case types.StatusValidated, types.StatusInvalidated, types.StatusTimedOut:
		return true
	default:
		return false
	}
}

type StateClockWindow struct {
	ClockMs          int64
	MinConfirmedAtMs int64
	MaxConfirmedAtMs int64
	Known            bool
}

func (sm *StateMachine) confirmHeaderMsLocked(rec *types.InferenceRecord) (int64, bool, error) {
	if rec == nil || rec.ConfirmedAtHeight == 0 || rec.ConfirmedAtTimeMs <= 0 {
		return 0, false, nil
	}
	return rec.ConfirmedAtTimeMs, true, nil
}

func (sm *StateMachine) stateClockLocked(sealNonce uint64) (StateClockWindow, error) {
	floor, err := sm.settledFloorPointLocked(sealNonce)
	if err != nil {
		if errors.Is(err, types.ErrFloorTimeMissing) {
			return StateClockWindow{}, nil
		}
		return StateClockWindow{}, err
	}
	if floor.Height == 0 {
		return StateClockWindow{}, nil
	}
	clockMs, err := sm.floorTimeMsLocked(floor)
	if err != nil {
		if errors.Is(err, types.ErrFloorTimeMissing) {
			return StateClockWindow{}, nil
		}
		return StateClockWindow{}, err
	}
	if clockMs <= 0 {
		return StateClockWindow{}, nil
	}
	win := StateClockWindow{ClockMs: clockMs, Known: true}
	if len(sm.state.Inferences) == 0 {
		return win, nil
	}
	window := len(sm.state.Group) * stateClockWindowFactor
	if window <= 0 {
		window = stateClockWindowFactor
	}
	ids := make([]uint64, 0, len(sm.state.Inferences))
	for id := range sm.state.Inferences {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	start := 0
	if len(ids) > window {
		start = len(ids) - window
	}
	confirmed := 0
	for _, id := range ids[start:] {
		c, ok, err := sm.confirmHeaderMsLocked(sm.state.Inferences[id])
		if err != nil {
			return StateClockWindow{}, err
		}
		if !ok {
			continue
		}
		if confirmed == 0 {
			win.MinConfirmedAtMs = c
			win.MaxConfirmedAtMs = c
			confirmed++
			continue
		}
		confirmed++
		if c < win.MinConfirmedAtMs {
			win.MinConfirmedAtMs = c
		}
		if c > win.MaxConfirmedAtMs {
			win.MaxConfirmedAtMs = c
		}
	}
	return win, nil
}

func (sm *StateMachine) AutoSealStateClock() StateClockWindow {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	win, err := sm.stateClockLocked(sm.state.LatestNonce + 1)
	if err != nil {
		return StateClockWindow{}
	}
	return win
}

type autoSealCandidate struct {
	ID               uint64 `json:"id"`
	Status           uint8  `json:"status"`
	ConfirmedAtMs    int64  `json:"confirmed_at_time_ms"`
	NonceGateOK      bool   `json:"nonce_gate_ok"`
	ClockGateSkipped bool   `json:"clock_gate_skipped"`
	ClockGateOK      bool   `json:"clock_gate_ok"`
	GraceRemainingMs int64  `json:"grace_remaining_ms,omitempty"`
	Eligible         bool   `json:"eligible"`
}

func (sm *StateMachine) logAutoSealDiagnosticLocked(
	side string,
	sealNonce uint64,
	clockWin StateClockWindow,
	sealGraceNonces uint64,
	graceSeconds int64,
	stateClockMs int64,
	candidates []autoSealCandidate,
	sealed []uint64,
) {
	if len(candidates) == 0 && len(sealed) == 0 {
		return
	}
	executionTimeout := sm.state.Config.ExecutionTimeout
	args := []any{
		"subsystem", side,
		"diagnostic", "auto_seal",
		"escrow_id", sm.state.EscrowID,
		"seal_nonce", sealNonce,
		"latest_nonce", sm.state.LatestNonce,
		"inference_seal_grace_nonces", sealGraceNonces,
		"inference_seal_grace_seconds", graceSeconds,
		"execution_timeout", executionTimeout,
		"finished_clock_required_ms", secondsToMs(FinishedClockRequiredSeconds(graceSeconds, executionTimeout)),
		"state_clock_confirmed_at_ms", stateClockMs,
		"candidates_count", len(candidates),
		"sealed_count", len(sealed),
		"live_inferences_count", len(sm.state.Inferences),
	}
	if clockWin.Known {
		args = append(args,
			"window_min_confirmed_at_ms", clockWin.MinConfirmedAtMs,
			"window_max_confirmed_at_ms", clockWin.MaxConfirmedAtMs,
		)
	}
	logging.Info("auto-seal evaluation", args...)
}

// See docs/state-root.md, "Sealing".
func (sm *StateMachine) autoSealLocked(side string, sealNonce uint64) ([]uint64, StateClockWindow, error) {
	if len(sm.state.Inferences) == 0 {
		return nil, StateClockWindow{}, nil
	}
	sealGraceNonces := uint64(sm.state.Config.InferenceSealGraceNonces)
	graceSeconds := int64(sm.state.Config.InferenceSealGraceSeconds)
	executionTimeout := sm.state.Config.ExecutionTimeout
	requiredMs := secondsToMs(FinishedClockRequiredSeconds(graceSeconds, executionTimeout))
	clockWin, err := sm.stateClockLocked(sealNonce)
	if err != nil {
		return nil, StateClockWindow{}, err
	}
	stateClockMs := clockWin.ClockMs

	var candidates []autoSealCandidate
	var eligible []uint64
	for id, rec := range sm.state.Inferences {
		if !sealEligibleStatus(rec.Status) {
			continue
		}
		confirmMs, haveConfirm, err := sm.confirmHeaderMsLocked(rec)
		if err != nil {
			return nil, StateClockWindow{}, err
		}
		candidate := autoSealCandidate{
			ID:            id,
			Status:        uint8(rec.Status),
			ConfirmedAtMs: confirmMs,
		}
		candidate.NonceGateOK = sealNonce >= id+sealGraceNonces
		if !candidate.NonceGateOK {
			candidates = append(candidates, candidate)
			continue
		}
		if terminalAutoSealStatus(rec.Status) {
			candidate.ClockGateSkipped = true
			candidate.ClockGateOK = true
			candidate.Eligible = true
			candidates = append(candidates, candidate)
			eligible = append(eligible, id)
			continue
		}
		if !haveConfirm {
			candidates = append(candidates, candidate)
			continue
		}
		var elapsed int64
		if stateClockMs > confirmMs {
			elapsed = stateClockMs - confirmMs
		}
		if elapsed < requiredMs {
			candidate.GraceRemainingMs = requiredMs - elapsed
		}
		candidate.ClockGateOK = clockWin.Known && candidate.GraceRemainingMs == 0
		candidate.Eligible = candidate.ClockGateOK
		candidates = append(candidates, candidate)
		if !candidate.ClockGateOK {
			continue
		}
		eligible = append(eligible, id)
	}
	slices.SortFunc(candidates, func(a, b autoSealCandidate) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		default:
			return 0
		}
	})
	if len(eligible) == 0 {
		sm.logAutoSealDiagnosticLocked(side, sealNonce, clockWin, sealGraceNonces, graceSeconds, stateClockMs, candidates, nil)
		return nil, clockWin, nil
	}
	slices.Sort(eligible)

	cur := sealedAccBytes32(sm.state.SealedAcc)
	for _, id := range eligible {
		rec := sm.state.Inferences[id]
		if err := sm.updateCommittedEntryLocked(id, rec); err != nil {
			return nil, clockWin, fmt.Errorf("auto-seal inference %d: %w", id, err)
		}
		entry := append([]byte(nil), sm.committedEntries[id]...)
		cur = FoldSealedAccumulator(cur, sealNonce, id, entry)
		sm.setSealedNonceLocked(id, sealNonce)
		sm.deleteCommittedEntryLocked(id)
		if err := sm.upsertInferenceObsLocked(id, sealNonce, rec); err != nil {
			logging.Warn("failed to persist sealed inference obs during auto-seal",
				"subsystem", "state",
				"escrow_id", sm.state.EscrowID,
				"inference_id", id,
				"error", err,
			)
		}
		sm.deleteInferenceLocked(id)
	}
	sm.state.SealedAcc = append([]byte(nil), cur[:]...)
	sm.logAutoSealDiagnosticLocked(side, sealNonce, clockWin, sealGraceNonces, graceSeconds, stateClockMs, candidates, eligible)
	return eligible, clockWin, nil
}

func (sm *StateMachine) SealInference(id uint64) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	rec, ok := sm.state.Inferences[id]
	if !ok {
		return nil
	}
	if err := sm.updateCommittedEntryLocked(id, rec); err != nil {
		return err
	}
	entry := append([]byte(nil), sm.committedEntries[id]...)
	sealedNonce := sm.state.LatestNonce
	sm.setSealedNonceLocked(id, sealedNonce)

	cur := sealedAccBytes32(sm.state.SealedAcc)
	cur = FoldSealedAccumulator(cur, sealedNonce, id, entry)
	sm.state.SealedAcc = append([]byte(nil), cur[:]...)
	sm.deleteCommittedEntryLocked(id)
	sm.deleteInferenceLocked(id)

	return sm.upsertInferenceObsLocked(id, sealedNonce, rec)
}

// See docs/state-root.md, "The sealed-inference index".
func (sm *StateMachine) LookupSealedInference(id uint64) (types.InferenceRecord, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.lookupSealedInferenceLocked(id)
}

func (sm *StateMachine) ExportAllInferenceRecords() map[uint64]types.InferenceRecord {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	out := make(map[uint64]types.InferenceRecord, len(sm.state.Inferences)+len(sm.sealedNonces))
	for id, rec := range sm.state.Inferences {
		out[id] = *rec
	}
	for id := range sm.sealedNonces {
		if _, live := out[id]; live {
			continue
		}
		if rec, ok := sm.lookupSealedInferenceLocked(id); ok {
			out[id] = rec
			continue
		}
		if rec, err := sm.hydrateCommittedInferenceLocked(id); err == nil && rec != nil {
			out[id] = *rec
		}
	}
	return out
}

func (sm *StateMachine) lookupSealedInferenceLocked(id uint64) (types.InferenceRecord, bool) {
	row, ok, err := sm.inferenceStore.GetSealedInference(sm.state.EscrowID, id)
	if err != nil || !ok || !row.ObsPresent {
		return types.InferenceRecord{}, false
	}
	return inferenceRecordFromObsRow(row), true
}

func cloneInferenceRecord(rec *types.InferenceRecord) *types.InferenceRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if len(rec.PromptHash) > 0 {
		cp.PromptHash = append([]byte(nil), rec.PromptHash...)
	}
	if len(rec.ResponseHash) > 0 {
		cp.ResponseHash = append([]byte(nil), rec.ResponseHash...)
	}
	if len(rec.ServedHash) > 0 {
		cp.ServedHash = append([]byte(nil), rec.ServedHash...)
	}
	return &cp
}

func (sm *StateMachine) RebuildSealedInferenceIndex() error {
	_, err := sm.FillSealedInferenceIndexGaps()
	return err
}

func (sm *StateMachine) SealedAtOrBefore(ids []uint64, nonce uint64) map[uint64]struct{} {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	sealed := make(map[uint64]struct{})
	for _, id := range ids {
		if sealNonce, ok := sm.sealedNonces[id]; ok && sealNonce <= nonce {
			sealed[id] = struct{}{}
		}
	}
	return sealed
}

func (sm *StateMachine) SealedNonceCount() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return len(sm.sealedNonces)
}

func (sm *StateMachine) InferenceSealed(id uint64) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	_, ok := sm.sealedNonces[id]
	return ok
}

// See docs/state-root.md, "The sealed-inference index".
func (sm *StateMachine) FillSealedInferenceIndexGaps() (int, error) {
	sm.mu.RLock()
	store := sm.inferenceStore
	escrowID := sm.state.EscrowID
	sealedNonces := maps.Clone(sm.sealedNonces)
	live := make(map[uint64]struct{}, len(sm.state.Inferences))
	for id := range sm.state.Inferences {
		live[id] = struct{}{}
	}
	sm.mu.RUnlock()

	existing, err := store.SealedInferenceIDs(escrowID)
	if err != nil {
		return 0, err
	}
	ids := make([]uint64, 0, len(sealedNonces))
	for id := range sealedNonces {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	missing := 0
	isGap := func(id uint64) bool {
		if _, isLive := live[id]; isLive {
			return false
		}
		_, stored := existing[id]
		return !stored
	}
	for _, id := range ids {
		if isGap(id) {
			missing++
		}
	}
	if missing == 0 {
		return 0, nil
	}
	rows := make([]storage.InferenceRow, 0, missing)
	for _, id := range ids {
		if isGap(id) {
			rows = append(rows, storage.InferenceRow{InferenceID: id, SealedNonce: sealedNonces[id]})
		}
	}
	if err := store.InsertSealedInferences(escrowID, rows); err != nil {
		return 0, err
	}
	return len(rows), nil
}

func (sm *StateMachine) RebuildSealedInferenceIndexFromDiffs(store storage.Storage, records []types.DiffRecord) error {
	if store == nil {
		store = sm.inferenceStore
	}

	sm.mu.RLock()
	escrowID := sm.state.EscrowID
	group := append([]types.SlotAssignment(nil), sm.state.Group...)
	price := sm.state.Config.TokenPrice
	threshold := sm.state.Config.VoteThreshold
	sealedNonces := maps.Clone(sm.sealedNonces)
	live := make(map[uint64]*types.InferenceRecord, len(sm.state.Inferences))
	for id, rec := range sm.state.Inferences {
		live[id] = cloneInferenceRecord(rec)
	}
	sm.mu.RUnlock()

	folded := sm.foldInferenceRecordsFromDiffs(group, price, threshold, records)
	return writeFoldedSealedIndex(store, escrowID, sealedNonces, live, folded)
}

// See docs/state-root.md, "The sealed-inference index".
func (sm *StateMachine) RebuildSealedInferenceIndexFromRange(store storage.Storage, from, to uint64) error {
	if store == nil {
		store = sm.inferenceStore
	}

	sm.mu.RLock()
	escrowID := sm.state.EscrowID
	group := append([]types.SlotAssignment(nil), sm.state.Group...)
	price := sm.state.Config.TokenPrice
	threshold := sm.state.Config.VoteThreshold
	sealedNonces := maps.Clone(sm.sealedNonces)
	live := make(map[uint64]*types.InferenceRecord, len(sm.state.Inferences))
	for id, rec := range sm.state.Inferences {
		live[id] = cloneInferenceRecord(rec)
	}
	sm.mu.RUnlock()

	folded := make(map[uint64]*types.InferenceRecord)
	if len(group) > 0 && from <= to {
		if err := storage.ReadDiffPages(store, escrowID, from, to, func(page []types.DiffRecord) error {
			sm.foldInferenceRecordsInto(group, price, threshold, page, folded)
			return nil
		}); err != nil {
			return err
		}
	}
	return writeFoldedSealedIndex(store, escrowID, sealedNonces, live, folded)
}

func writeFoldedSealedIndex(store storage.Storage, escrowID string, sealedNonces map[uint64]uint64, live map[uint64]*types.InferenceRecord, folded map[uint64]*types.InferenceRecord) error {
	if err := store.DeleteSealedInferences(escrowID); err != nil {
		return err
	}

	ids := make([]uint64, 0, len(sealedNonces))
	for id := range sealedNonces {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	rows := make([]storage.InferenceRow, 0, len(sealedNonces)+len(live))
	for _, id := range ids {
		if _, isLive := live[id]; isLive {
			continue
		}
		nonce := sealedNonces[id]
		if rec, ok := folded[id]; ok {
			rows = append(rows, inferenceObsRow(id, nonce, rec))
		} else {
			rows = append(rows, storage.InferenceRow{InferenceID: id, SealedNonce: nonce})
		}
	}
	liveIDs := make([]uint64, 0, len(live))
	for id := range live {
		liveIDs = append(liveIDs, id)
	}
	slices.Sort(liveIDs)
	for _, id := range liveIDs {
		rows = append(rows, inferenceObsRow(id, 0, live[id]))
	}
	return store.BulkInsertSealedInferences(escrowID, rows)
}

func (sm *StateMachine) foldInferenceRecordsFromDiffs(group []types.SlotAssignment, price uint64, threshold uint32, records []types.DiffRecord) map[uint64]*types.InferenceRecord {
	out := make(map[uint64]*types.InferenceRecord)
	sm.foldInferenceRecordsInto(group, price, threshold, records, out)
	return out
}

// See docs/state-root.md, "The sealed-inference index".
func (sm *StateMachine) foldInferenceRecordsInto(group []types.SlotAssignment, price uint64, threshold uint32, records []types.DiffRecord, out map[uint64]*types.InferenceRecord) {
	if len(group) == 0 || out == nil {
		return
	}
	groupLen := uint64(len(group))
	for _, rec := range records {
		for _, tx := range rec.Txs {
			switch inner := tx.GetTx().(type) {
			case *types.DevshardTx_StartInference:
				msg := inner.StartInference
				if msg == nil {
					continue
				}
				if _, exists := out[msg.InferenceId]; exists {
					continue
				}
				reserved, err := tokenCost(msg.InputLength, msg.MaxTokens, price)
				if err != nil {
					continue
				}
				out[msg.InferenceId] = &types.InferenceRecord{
					Status:       types.StatusPending,
					ExecutorSlot: group[msg.InferenceId%groupLen].SlotID,
					Model:        msg.Model,
					PromptHash:   append([]byte(nil), msg.PromptHash...),
					InputLength:  msg.InputLength,
					MaxTokens:    msg.MaxTokens,
					ReservedCost: reserved,
				}
				if heightsync.StampPresent(msg.ObservedBlockHash) {
					out[msg.InferenceId].StartedAtHeight = msg.ObservedHeight
					out[msg.InferenceId].StartedAtBlockHash = append([]byte(nil), msg.ObservedBlockHash...)
				}
			case *types.DevshardTx_ConfirmStart:
				msg := inner.ConfirmStart
				if msg == nil {
					continue
				}
				inf := out[msg.InferenceId]
				if inf == nil {
					continue
				}
				inf.Status = types.StatusStarted
				if heightsync.StampPresent(msg.ObservedBlockHash) {
					inf.ConfirmedAtHeight = msg.ObservedHeight
					inf.ConfirmedAtBlockHash = append([]byte(nil), msg.ObservedBlockHash...)
				}
			case *types.DevshardTx_FinishInference:
				msg := inner.FinishInference
				if msg == nil {
					continue
				}
				inf := out[msg.InferenceId]
				if inf == nil {
					continue
				}
				actual, err := tokenCost(msg.InputTokens, msg.OutputTokens, price)
				if err != nil {
					continue
				}
				if actual > inf.ReservedCost {
					actual = inf.ReservedCost
				}
				inf.Status = types.StatusFinished
				inf.ResponseHash = append([]byte(nil), msg.ResponseHash...)
				inf.InputTokens = msg.InputTokens
				inf.OutputTokens = msg.OutputTokens
				inf.ActualCost = actual
			case *types.DevshardTx_TimeoutInference:
				msg := inner.TimeoutInference
				if msg == nil {
					continue
				}
				inf := out[msg.InferenceId]
				if inf == nil {
					continue
				}
				inf.Status = types.StatusTimedOut
			case *types.DevshardTx_Validation:
				msg := inner.Validation
				if msg == nil {
					continue
				}
				inf := out[msg.InferenceId]
				if inf == nil {
					continue
				}
				if found, _ := sm.addressHasValidated(inf, msg.ValidatorSlot); found {
					continue
				}
				validatorAddr := sm.slotToAddress[msg.ValidatorSlot]
				weight := sm.addressToSlotCount[validatorAddr]
				switch inf.Status {
				case types.StatusFinished:
					inf.ValidatedBy.Set(msg.ValidatorSlot)
					if msg.Valid {
						inf.VotesValid += weight
					} else {
						inf.VotesInvalid += weight
						inf.Status = types.StatusChallenged
					}
				case types.StatusChallenged:
					for _, slot := range sm.addressToSlots[validatorAddr] {
						inf.ValidatedBy.Set(slot)
					}
					if msg.Valid {
						inf.VotesValid += weight
					} else {
						inf.VotesInvalid += weight
					}
					resolveFoldedChallenge(inf, threshold)
				default:
					inf.ValidatedBy.Set(msg.ValidatorSlot)
				}
			case *types.DevshardTx_ValidationVote:
				msg := inner.ValidationVote
				if msg == nil {
					continue
				}
				inf := out[msg.InferenceId]
				if inf == nil {
					continue
				}
				if inf.Status == types.StatusValidated || inf.Status == types.StatusInvalidated {
					continue
				}
				if inf.Status != types.StatusChallenged {
					continue
				}
				if found, _ := sm.addressHasValidated(inf, msg.VoterSlot); found {
					continue
				}
				voterAddr := sm.slotToAddress[msg.VoterSlot]
				weight := sm.addressToSlotCount[voterAddr]
				for _, slot := range sm.addressToSlots[voterAddr] {
					inf.ValidatedBy.Set(slot)
				}
				if msg.VoteValid {
					inf.VotesValid += weight
				} else {
					inf.VotesInvalid += weight
				}
				resolveFoldedChallenge(inf, threshold)
			}
		}
	}
}

func resolveFoldedChallenge(inf *types.InferenceRecord, threshold uint32) {
	if inf == nil || inf.Status != types.StatusChallenged {
		return
	}
	if inf.VotesInvalid > threshold {
		inf.Status = types.StatusInvalidated
	} else if inf.VotesValid > threshold {
		inf.Status = types.StatusValidated
	}
}

func (sm *StateMachine) persistLiveInferenceObsLocked(id uint64, rec *types.InferenceRecord) error {
	sealNonce, _ := sm.sealedNonces[id]
	return sm.upsertInferenceObsLocked(id, sealNonce, rec)
}

// See docs/state-root.md, "The sealed-inference index".
func (sm *StateMachine) persistLiveInferenceObsBestEffortLocked(id uint64, rec *types.InferenceRecord) {
	if err := sm.persistLiveInferenceObsLocked(id, rec); err != nil {
		logging.Warn("failed to persist live inference obs; continuing (best-effort, recovery rebuilds from diffs)",
			"subsystem", "state",
			"escrow_id", sm.state.EscrowID,
			"inference_id", id,
			"error", err,
		)
	}
}

func (sm *StateMachine) upsertInferenceObsLocked(id, sealedNonce uint64, rec *types.InferenceRecord) error {
	row := inferenceObsRow(id, sealedNonce, rec)
	if sm.obsDeferred != nil {
		*sm.obsDeferred = append(*sm.obsDeferred, deferredObsWrite{id: id, row: row, drain: sealedNonce > 0})
		return nil
	}
	if err := sm.inferenceStore.InsertSealedInference(sm.state.EscrowID, row); err != nil {
		return err
	}
	if sealedNonce > 0 {
		if err := sm.inferenceStore.DrainInferenceValidationObs(sm.state.EscrowID, id); err != nil {
			return fmt.Errorf("drain validation obs: %w", err)
		}
	}
	return nil
}

func inferenceObsRow(id, sealedNonce uint64, rec *types.InferenceRecord) storage.InferenceRow {
	row := storage.InferenceRow{
		InferenceID:             id,
		SealedNonce:             sealedNonce,
		ObsPresent:              true,
		SealedStatus:            uint32(rec.Status),
		SealedExecutorSlot:      rec.ExecutorSlot,
		SealedVotesValid:        rec.VotesValid,
		SealedVotesInvalid:      rec.VotesInvalid,
		SealedModel:             rec.Model,
		SealedInputLength:       rec.InputLength,
		SealedMaxTokens:         rec.MaxTokens,
		SealedInputTokens:       rec.InputTokens,
		SealedOutputTokens:      rec.OutputTokens,
		SealedReservedCost:      rec.ReservedCost,
		SealedActualCost:        rec.ActualCost,
		SealedStartedAtHeight:   int64(rec.StartedAtHeight),
		SealedConfirmedAtHeight: int64(rec.ConfirmedAtHeight),
	}
	if len(rec.PromptHash) > 0 {
		row.SealedPromptHash = append([]byte(nil), rec.PromptHash...)
	}
	if len(rec.ResponseHash) > 0 {
		row.SealedResponseHash = append([]byte(nil), rec.ResponseHash...)
	}
	if vb := rec.ValidatedBy.Bytes(); len(vb) > 0 {
		row.SealedValidatedBy = append([]byte(nil), vb...)
	}
	return row
}

func inferenceRecordFromObsRow(row storage.InferenceRow) types.InferenceRecord {
	return types.InferenceRecord{
		Status:            types.InferenceStatus(row.SealedStatus),
		ExecutorSlot:      row.SealedExecutorSlot,
		Model:             row.SealedModel,
		PromptHash:        append([]byte(nil), row.SealedPromptHash...),
		ResponseHash:      append([]byte(nil), row.SealedResponseHash...),
		InputLength:       row.SealedInputLength,
		MaxTokens:         row.SealedMaxTokens,
		InputTokens:       row.SealedInputTokens,
		OutputTokens:      row.SealedOutputTokens,
		ReservedCost:      row.SealedReservedCost,
		ActualCost:        row.SealedActualCost,
		StartedAtHeight:   uint64(row.SealedStartedAtHeight),
		ConfirmedAtHeight: uint64(row.SealedConfirmedAtHeight),
		VotesValid:        row.SealedVotesValid,
		VotesInvalid:      row.SealedVotesInvalid,
		ValidatedBy:       types.Bitmap128FromBytes(row.SealedValidatedBy),
	}
}
