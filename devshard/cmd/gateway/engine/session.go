package engine

import (
	"context"
	"time"

	"devshard/cmd/gateway/quorum"
	"devshard/gatewayprotocol/timeoutclaim"
	"devshard/host"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

// The session's own words for a skip: the shared package exports no constant for any of them.
const (
	sessionOutcomeSkipped            = "skipped"
	sessionDetailNonceClosed         = "nonce_closed"
	sessionDetailContextCanceled     = "context_canceled"
	sessionDetailConfirmedBeforeVote = "confirmed_before_vote"
)

// timeoutHandler is the session's protocol-timeout entry point; *user.Session satisfies it.
type timeoutHandler interface {
	timeoutclaim.FinishSource
	HandleErrorMiss(ctx context.Context, nonce uint64, finishTx, responsePayload []byte) (user.TimeoutResult, error)
	TimeoutDeadline(nonce uint64, sendTime time.Time) (string, time.Time)
	IsNonceCanonicalFinished(nonce uint64) bool
	WaitTimeoutDeadline(ctx context.Context, nonce uint64, sendTime time.Time) (reason types.TimeoutReason, ready bool, skipped user.TimeoutResult, err error)
	VoteTimeout(ctx context.Context, nonce uint64, sendTime time.Time, payload *host.InferencePayload, reason types.TimeoutReason) (result user.TimeoutResult, needsWait bool, err error)
}

// SessionTimeouts posts the chain vote that settles one escrow's unfinished nonces.
type SessionTimeouts struct {
	handler timeoutHandler
	payload *host.InferencePayload
	machine *state.StateMachine
}

func NewSessionTimeouts(session *user.Session, payload *host.InferencePayload) *SessionTimeouts {
	return &SessionTimeouts{handler: session, payload: payload, machine: session.StateMachine()}
}

// Voteable is false for a nonce no round of votes can apply. See ../quorum/README.md.
func (s *SessionTimeouts) Voteable(nonce uint64) bool {
	if s.machine == nil {
		return true
	}
	return quorum.Voteable(s.machine.SnapshotStateNoInferences().Group, s.machine.VoteThreshold(), nonce)
}

// VoteDeadline is the moment the handler's own wait would end, read before the wait rather than inside it.
func (s *SessionTimeouts) VoteDeadline(nonce uint64, startedAt time.Time) time.Time {
	_, deadline := s.handler.TimeoutDeadline(nonce, startedAt)
	return deadline
}

// SettleTimeout reads the handler's own record of whether the vote landed: the error alone cannot tell. A vote whose nonce had its Finish applied while it waited is not sent, and one whose deadline is still ahead comes back deferred instead of waited out. See README, "Timeout votes".
func (s *SessionTimeouts) SettleTimeout(ctx context.Context, step TimeoutStep) (TimeoutVote, error) {
	if step.Kind == SettleByVote && s.handler.IsNonceCanonicalFinished(step.Nonce) {
		return TimeoutVote{Completeness: step.Proof.completeness()}, user.ErrNonceFinishedWhileWaiting
	}
	result, deferred, handoff, err := s.settle(ctx, step)
	if deferred {
		return TimeoutVote{Deferred: true}, nil
	}
	if handoff {
		return TimeoutVote{Handoff: true, Kind: TimeoutKind(result.Reason), Detail: result.DetailReason}, nil
	}
	vote := TimeoutVote{
		Kind:          TimeoutKind(result.Reason),
		Detail:        result.DetailReason,
		Skipped:       result.Outcome == sessionOutcomeSkipped,
		Unjudged:      result.Outcome == user.TimeoutOutcomeVoteCollectionFailed,
		VerifyRejects: result.VerifyRejects,
		Completeness:  step.Proof.completeness(),
	}
	if result.Applied {
		return vote, nil
	}
	return vote, err
}

func (s *SessionTimeouts) settle(ctx context.Context, step TimeoutStep) (result user.TimeoutResult, deferred, handoff bool, err error) {
	if step.Kind == SettleByMissClaim && step.Proof != nil {
		if finishTx := timeoutclaim.FinishTx(step.Proof.finishTx, step.Nonce, s.handler); timeoutclaim.ClaimsMiss(finishTx) {
			result, err = s.handler.HandleErrorMiss(ctx, step.Nonce, finishTx, step.Proof.ResponsePayload)
			return result, false, false, err
		}
	}
	if ctx.Err() == nil && s.VoteDeadline(step.Nonce, step.StartedAt).After(time.Now()) {
		return user.TimeoutResult{}, true, false, nil
	}
	reason, ready, skipped, err := s.handler.WaitTimeoutDeadline(ctx, step.Nonce, step.StartedAt)
	if !ready {
		return skipped, false, false, err
	}
	if step.Pace != nil {
		if err := step.Pace(ctx); err != nil {
			return user.TimeoutResult{Outcome: sessionOutcomeSkipped, DetailReason: sessionDetailContextCanceled}, false, false, err
		}
	}
	result, needsWait, err := s.handler.VoteTimeout(ctx, step.Nonce, step.StartedAt, s.payload, reason)
	if needsWait {
		// A schedule already holds the execution vote, so the refusal ends here.
		// Without one, the same step is queued again and waited out, as before.
		if owns, _ := ctx.Value(scheduleOwnsExecution{}).(bool); owns {
			return result, false, true, nil
		}
		return result, true, false, nil
	}
	return result, false, false, err
}
