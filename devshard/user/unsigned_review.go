package user

import (
	"context"

	"devshard"
	"devshard/host"
	"devshard/state"
	"devshard/types"
)

// ReviewUnsigned is the gateway's Case 3 start for a body with no content
// tokens. The other hosts render the prompt. A legal refusal, an unknown
// limit, a near-limit abstain, and a render error leave the Finish. Anything
// else queues MsgEmptyResponse. A body with tokens does not pay and does not
// ask hosts to validate. Paid validation stays closed until one validator is
// selected.
func (s *Session) ReviewUnsigned(ctx context.Context, inferenceID uint64, request, payload []byte) (TimeoutResult, error) {
	result := TimeoutResult{Reason: "unsigned"}
	if s == nil || s.sm == nil || inferenceID == 0 || len(payload) == 0 {
		return result, nil
	}
	if !state.ResponseHasNoTokens(payload) {
		return result, nil
	}
	rec, ok := s.sm.GetInference(inferenceID)
	if !ok {
		return result, nil
	}
	if rec.Status == types.StatusCancelled || rec.Status == types.StatusFailed {
		result.Accepted = true
		result.Reason = "empty_response"
		return result, nil
	}
	return s.reviewUnsignedEmpty(ctx, inferenceID, request, payload)
}

func (s *Session) reviewUnsignedEmpty(ctx context.Context, inferenceID uint64, request, payload []byte) (TimeoutResult, error) {
	result := TimeoutResult{Reason: "empty_response"}
	withheld := false
	if rec, ok := s.sm.GetInference(inferenceID); ok && rec.Status == types.StatusPending {
		s.WithholdFinishForStrike(inferenceID)
		withheld = true
		if _, err := s.sendPendingDiff(ctx, nil, nil); err != nil {
			s.ReleaseStrikeFinishWithhold(inferenceID)
			return result, err
		}
	}
	stop := s.unsignedStop(ctx, inferenceID, request, payload)
	queued := false
	if !stop {
		queued = s.QueueEmptyResponse(inferenceID, payload)
	}
	if withheld {
		s.ReleaseStrikeFinishWithhold(inferenceID)
	}
	if queued || s.pendingFinishMsg(inferenceID) != nil {
		if _, err := s.sendPendingDiff(ctx, nil, []uint64{inferenceID}); err != nil {
			return result, err
		}
	}
	rec, ok := s.sm.GetInference(inferenceID)
	if !ok {
		return result, nil
	}
	if rec.Status == types.StatusCancelled || rec.Status == types.StatusFinished {
		result.Accepted = true
	}
	if stop {
		result.Reason = "legal_refusal"
	}
	return result, nil
}

// unsignedStop reports that a host refused to cancel the empty body.
func (s *Session) unsignedStop(ctx context.Context, inferenceID uint64, request, payload []byte) bool {
	sawCancel := false
	sawAnswer := false
	for _, cause := range s.askUnsigned(ctx, inferenceID, request, payload, false) {
		sawAnswer = true
		switch cause {
		case host.ChallengeCauseLegalRefusal, host.ChallengeCauseContextLimitAbstain, host.ChallengeCauseRenderError, host.ChallengeCauseHashMismatch:
			return true
		case host.ChallengeCauseEmptyResponse:
			sawCancel = true
		}
	}
	return !sawAnswer || !sawCancel
}

func (s *Session) askUnsigned(ctx context.Context, inferenceID uint64, request, payload []byte, paid bool) []string {
	canon := request
	if c, err := devshard.CanonicalizeJSON(request); err == nil {
		canon = c
	}
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Validation{Validation: &types.ValidationEvidence{
		InferenceId: inferenceID,
		Paid:        paid,
		Response:    payload,
		Request:     canon,
	}}}
	finishTx := s.FinishTxFor(inferenceID)
	executor := int(inferenceID % uint64(len(s.group)))
	var causes []string
	for idx, client := range s.clients {
		if idx == executor {
			continue
		}
		verifier, ok := client.(ChallengeVerifier)
		if !ok {
			continue
		}
		catchUp, err := s.catchUpDiffsForVerifier(ctx, idx)
		if err != nil {
			continue
		}
		_, _, cause, err := verifier.VerifyChallenge(ctx, inferenceID, types.ChallengeKind_CHALLENGE_KIND_VALIDATION, ev, catchUp, finishTx)
		if err != nil {
			continue
		}
		causes = append(causes, cause)
	}
	return causes
}
