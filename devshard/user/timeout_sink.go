package user

import (
	"devshard/state"
	"devshard/types"
)

const unknownChainMaxNonce uint32 = 0

// TimeoutSink receives a session's timeout facts under the session lock.
type TimeoutSink interface {
	Open(escrowID string)
	FloorMoved(escrowID string, floorMs int64)
	Handoff(escrowID string, nonce uint64, markMs int64, group []types.SlotAssignment, threshold uint32)
	Cancel(escrowID string, nonce uint64, kind types.TimeoutReason)
	Close(escrowID string)
	HoldUsageChallenge(escrowID string) (release func(), ok bool)
	// RegisterUsageChallenge takes ownership of release only when it accepts the opening.
	RegisterUsageChallenge(escrowID string, nonce uint64, reason types.UsageChallengeReason, markMs int64, release func()) bool
	CancelUsageChallenge(escrowID string, nonce uint64, detail string)
	ReportUsageChallenge(event UsageChallengeEvent)
}

// AttachTimeoutSink opens one timeout lane on a recovered session. A second attach is ignored.
func (s *Session) AttachTimeoutSink(sink TimeoutSink) {
	if sink == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timeoutSink != nil || s.timeoutLaneOpen {
		return
	}
	s.timeoutSink = sink
	s.openTimeoutLaneLocked()
}

// ChainMaxKnown reports that SetChainMaxNonce has replaced the unknown value.
func (s *Session) ChainMaxKnown() bool {
	return s.chainMaxNonce.Load() != unknownChainMaxNonce
}

func (s *Session) openTimeoutLane() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.openTimeoutLaneLocked()
}

func (s *Session) openTimeoutLaneLocked() {
	if s.timeoutSink == nil || s.timeoutLaneOpen {
		return
	}
	s.timeoutSink.Open(s.escrowID)
	s.timeoutLaneOpen = true
	s.reportTimeoutFloorLocked()
	for id, rec := range s.sm.SnapshotState().Inferences {
		if rec == nil || rec.Status != types.StatusStarted {
			s.registerUsagePollLocked(id, rec, nil)
			continue
		}
		s.handoffExecutionLocked(id, rec)
	}
}

func (s *Session) closeTimeoutLaneLocked() {
	if s.timeoutSink == nil || !s.timeoutLaneOpen {
		return
	}
	for nonce, opening := range s.usageChallengeOpenings {
		s.discardUsageChallengeLocked(nonce, opening, UsageChallengeDetailSessionClosed)
	}
	for nonce, poll := range s.usageChallengePolls {
		s.finishUsageChallengePollLocked(nonce, poll, UsageChallengeDetailSessionClosed, true)
	}
	s.timeoutSink.Close(s.escrowID)
	s.timeoutLaneOpen = false
}

// noteTimeoutDiffLocked tells the sink what an applied diff changed. compose
// holds the session lock.
func (s *Session) noteTimeoutDiffLocked(applied []*types.DevshardTx) {
	if s.timeoutSink == nil || !s.timeoutLaneOpen {
		return
	}
	s.reportTimeoutFloorLocked()
	for _, tx := range applied {
		switch {
		case tx.GetConfirmStart() != nil:
			id := tx.GetConfirmStart().InferenceId
			rec, ok := s.sm.GetInference(id)
			if ok && rec.Status == types.StatusStarted {
				s.handoffExecutionLocked(id, &rec)
			}
		case tx.GetFinishInference() != nil:
			s.cancelTimeoutLocked(tx.GetFinishInference().InferenceId)
		case tx.GetTimeoutInference() != nil:
			s.cancelTimeoutLocked(tx.GetTimeoutInference().InferenceId)
		case tx.GetErrorMiss() != nil:
			s.cancelTimeoutLocked(tx.GetErrorMiss().InferenceId)
		case tx.GetUsageChallenge() != nil:
			s.noteUsageChallengeAppliedLocked(tx.GetUsageChallenge())
		}
	}
}

func (s *Session) reportTimeoutFloorLocked() {
	floor, err := s.sm.TimeoutFloorMs()
	if err != nil || floor == s.timeoutFloorMs {
		return
	}
	s.timeoutFloorMs = floor
	s.timeoutSink.FloorMoved(s.escrowID, floor)
}

func (s *Session) handoffExecutionLocked(nonce uint64, rec *types.InferenceRecord) {
	if _, done := s.timeoutHanded[nonce]; done {
		return
	}
	mark, err := state.TimeoutMarkMs(rec, s.sm.Config(), types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	if err != nil {
		return
	}
	if s.timeoutHanded == nil {
		s.timeoutHanded = make(map[uint64]struct{})
	}
	s.timeoutHanded[nonce] = struct{}{}
	group := s.sm.SnapshotStateNoInferences().Group
	s.timeoutSink.Handoff(s.escrowID, nonce, mark, group, s.sm.VoteThreshold())
}

func (s *Session) cancelTimeoutLocked(nonce uint64) {
	delete(s.timeoutHanded, nonce)
	s.timeoutSink.Cancel(s.escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	s.timeoutSink.Cancel(s.escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
}
