package user

import (
	"devshard/state"
	"devshard/types"
)

// TimeoutSink is the gateway's schedule, seen from a session. Every call is
// made under the session lock, and the sink must not call back into the session.
// A nil sink registers nothing. The gateway attaches the schedule after recover.
type TimeoutSink interface {
	Open(escrowID string)
	FloorMoved(escrowID string, floorMs int64)
	Handoff(escrowID string, nonce uint64, markMs int64)
	Cancel(escrowID string, nonce uint64, kind types.TimeoutReason)
	Close(escrowID string)
}

// AttachTimeoutSink opens the lane for a session built before the gateway
// could pass the sink into NewSession, which is every recovered session.
// A second attach is ignored.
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

// ChainMaxKnown reports that the chain has told this session its max nonce.
// Zero is the unknown value SetChainMaxNonce has not replaced.
func (s *Session) ChainMaxKnown() bool {
	return s.chainMaxNonce.Load() != 0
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
			continue
		}
		s.handoffExecutionLocked(id, rec)
	}
}

func (s *Session) closeTimeoutLaneLocked() {
	if s.timeoutSink == nil || !s.timeoutLaneOpen {
		return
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
	s.timeoutSink.Handoff(s.escrowID, nonce, mark)
}

func (s *Session) cancelTimeoutLocked(nonce uint64) {
	delete(s.timeoutHanded, nonce)
	s.timeoutSink.Cancel(s.escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	s.timeoutSink.Cancel(s.escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
}
