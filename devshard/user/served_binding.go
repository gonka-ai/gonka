package user

import (
	"bytes"
	"time"

	"devshard/types"
)

const (
	ServedBindingBound    ServedBinding = "bound"
	ServedBindingMismatch ServedBinding = "mismatch"
)

type ServedBinding string

type ServedBindingHandler func(nonce uint64, hostIndex int, participantKey string, verdict ServedBinding)

type servedFinishHashes struct {
	responseHash []byte
	servedHash   []byte
	inputTokens  uint64
	outputTokens uint64
}

type waitingReceivedStream struct {
	facts      ServedStreamFacts
	decision   UsageChallengeDecision
	receivedAt time.Time
}

type waitingAppliedFinish struct {
	hashes    servedFinishHashes
	appliedAt time.Time
}

func (s *Session) SetServedBindingHandler(handler ServedBindingHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.servedBindingHandler = handler
}

// BindServedStream pairs the completed attempt with the Finish for its own nonce.
func (s *Session) BindServedStream(nonce uint64, facts ServedStreamFacts, decision UsageChallengeDecision) {
	stream := waitingReceivedStream{facts: facts, decision: decision}
	s.mu.Lock()
	defer s.mu.Unlock()
	finish, isApplied := s.appliedFinishHashes[nonce]
	if !isApplied && s.sm != nil {
		if record, live := s.sm.Inference(nonce); live && record.Status == types.StatusFinished {
			finish.hashes = servedFinishHashes{responseHash: record.ResponseHash, servedHash: record.ServedHash, inputTokens: record.InputTokens, outputTokens: record.OutputTokens}
			isApplied = true
		}
	}
	if !isApplied {
		if len(stream.facts.Hashes) == 0 && stream.decision != UsageChallengeEligible {
			return
		}
		if s.receivedStreams == nil {
			s.receivedStreams = make(map[uint64]waitingReceivedStream)
		}
		now := s.nowLocked()
		stream.receivedAt = now
		s.receivedStreams[nonce] = stream
		s.forgetExpiredServedBindingsLocked(now)
		return
	}
	delete(s.appliedFinishHashes, nonce)
	s.bindServedPairLocked(nonce, stream, finish.hashes)
}

func projectServedFinish(finish *types.MsgFinishInference) servedFinishHashes {
	return servedFinishHashes{
		responseHash: finish.ResponseHash, servedHash: finish.ServedHash,
		inputTokens: finish.InputTokens, outputTokens: finish.OutputTokens,
	}
}

func (s *Session) bindAppliedFinishLocked(finish *types.MsgFinishInference) {
	nonce := finish.InferenceId
	hashes := projectServedFinish(finish)
	stream, isReceived := s.receivedStreams[nonce]
	if !isReceived {
		if s.appliedFinishHashes == nil {
			s.appliedFinishHashes = make(map[uint64]waitingAppliedFinish)
		}
		now := s.nowLocked()
		s.appliedFinishHashes[nonce] = waitingAppliedFinish{hashes: hashes, appliedAt: now}
		s.forgetExpiredServedBindingsLocked(now)
		return
	}
	delete(s.receivedStreams, nonce)
	s.bindServedPairLocked(nonce, stream, hashes)
}

func (s *Session) bindServedPairLocked(nonce uint64, stream waitingReceivedStream, finish servedFinishHashes) {
	verdict := judgeServedBinding(stream.facts.Hashes, finish)
	if len(stream.facts.Hashes) != 0 {
		s.reportServedBindingLocked(nonce, verdict)
	}
	if stream.decision != UsageChallengeEligible {
		return
	}
	if comparison := s.servedUsageChallengeReasonLocked(nonce, stream.facts, finish, verdict); comparison.Reason != types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED {
		s.openServedUsageChallengeLocked(nonce, comparison, stream.facts, finish.outputTokens)
	}
}

func (s *Session) reportServedBindingLocked(nonce uint64, verdict ServedBinding) {
	if s.servedBindingHandler == nil || len(s.group) == 0 {
		return
	}
	hostIndex := int(nonce % uint64(len(s.group)))
	s.servedBindingHandler(nonce, hostIndex, s.hostParticipantKeyLocked(hostIndex), verdict)
}

func (s *Session) forgetExpiredServedBindingsLocked(now time.Time) {
	var executionTimeoutSeconds int64
	if s.sm != nil {
		executionTimeoutSeconds = s.sm.Config().ExecutionTimeout
	}
	retention := servedBindingRetention(executionTimeoutSeconds)
	if now.Sub(s.servedBindingsPrunedAt) < retention {
		return
	}
	s.servedBindingsPrunedAt = now
	for nonce, stream := range s.receivedStreams {
		if now.Sub(stream.receivedAt) > retention && !s.finishCanStillApplyLocked(nonce) {
			delete(s.receivedStreams, nonce)
		}
	}
	for nonce, finish := range s.appliedFinishHashes {
		if now.Sub(finish.appliedAt) > retention {
			delete(s.appliedFinishHashes, nonce)
		}
	}
}

func (s *Session) finishCanStillApplyLocked(nonce uint64) bool {
	if s.sm == nil {
		return false
	}
	record, isTracked := s.sm.Inference(nonce)
	return isTracked && (record.Status == types.StatusPending || record.Status == types.StatusStarted)
}

func servedBindingRetention(executionTimeoutSeconds int64) time.Duration {
	return 2 * (time.Duration(executionTimeoutSeconds)*time.Second + TimeoutBuffer)
}

func judgeServedBinding(received [][32]byte, finish servedFinishHashes) ServedBinding {
	for _, sum := range received {
		if bytes.Equal(sum[:], finish.responseHash) || bytes.Equal(sum[:], finish.servedHash) {
			return ServedBindingBound
		}
	}
	return ServedBindingMismatch
}

func servedUsageChallengeReason(facts ServedStreamFacts, verdict ServedBinding) types.UsageChallengeReason {
	if facts.ProvesExecutorError && verdict == ServedBindingBound {
		return types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED
	}
	if facts.Empty && !facts.TokensBurned {
		return types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM
	}
	if verdict == ServedBindingMismatch {
		return types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND
	}
	return types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED
}

func (s *Session) servedUsageChallengeReasonLocked(nonce uint64, facts ServedStreamFacts, finish servedFinishHashes, verdict ServedBinding) UsageChallengeComparison {
	reason := servedUsageChallengeReason(facts, verdict)
	if reason != types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED || facts.ProvesExecutorError || facts.JudgeUsage == nil || s.sm == nil {
		return UsageChallengeComparison{Reason: reason}
	}
	record, ok := s.sm.Inference(nonce)
	if !ok {
		return UsageChallengeComparison{Reason: reason}
	}
	return facts.JudgeUsage(record, finish.inputTokens, finish.outputTokens)
}
