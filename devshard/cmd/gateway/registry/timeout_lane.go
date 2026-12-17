package registry

import (
	"context"
	"errors"
	"time"

	"devshard/cmd/gateway/quorum"
	"devshard/cmd/gateway/timeouts"
	"devshard/gatewayprotocol/timeoutclaim"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

const (
	executionRetryTick = 15 * time.Second
	refusalRetryDelay  = 30 * time.Second
	voteRoundLimit     = 3
	driveEveryFloor    = time.Second
)

// executionRetryDelay doubles the pause after every round that closed nothing.
func executionRetryDelay(failures int) time.Duration {
	return executionRetryTick << (failures - 1)
}

type timeoutLane struct {
	schedule *timeouts.Schedule
	registry *Registry
}

func (l *timeoutLane) Open(escrowID string) {
	l.schedule.Open(escrowID, timeouts.Lane{
		Drive: func(ctx context.Context) {
			session, release, ok := l.registry.sessionForVote(escrowID)
			if !ok {
				return
			}
			defer release()
			_ = session.UserSession().DriveTimeoutFloor(ctx)
		},
		Hold: func() (func(), bool) {
			_, release, ok := l.registry.holdForSweep(escrowID)
			return release, ok
		},
	})
}

func (l *timeoutLane) FloorMoved(escrowID string, floorMs int64) {
	l.schedule.FloorMoved(escrowID, floorMs)
}

func (l *timeoutLane) Handoff(escrowID string, nonce uint64, markMs int64, group []types.SlotAssignment, threshold uint32) {
	if !quorum.Voteable(group, threshold, nonce) {
		return
	}
	l.schedule.Handoff(timeouts.Refused, l.execution(escrowID, nonce, nil))
}

func (l *timeoutLane) Cancel(escrowID string, nonce uint64, kind types.TimeoutReason) {
	switch kind {
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		l.schedule.Cancel(escrowID, nonce, timeouts.Refused)
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		l.schedule.Cancel(escrowID, nonce, timeouts.Execution)
	}
}

func (l *timeoutLane) Close(escrowID string) {
	l.schedule.Close(escrowID)
}

func (l *timeoutLane) HoldUsageChallenge(escrowID string) (func(), bool) {
	_, release, ok := l.registry.HoldForVote(escrowID)
	return release, ok
}

func (l *timeoutLane) ReportUsageChallenge(event user.UsageChallengeEvent) {
	if report := l.registry.usageChallenges; report != nil {
		report(event)
	}
}

func (r *Registry) ensureTimeoutHold(escrowID string) {
	if r.schedule != nil {
		r.schedule.EnsureHold(escrowID)
	}
}

func (l *timeoutLane) execution(escrowID string, nonce uint64, prompt []byte) timeouts.Action {
	return timeouts.Action{
		EscrowID: escrowID,
		Nonce:    nonce,
		Kind:     timeouts.Execution,
		Run:      l.registry.ExecutionRun(escrowID, nonce, prompt),
	}
}

// ExecutionRun posts one execution timeout for escrowID, retries it with a growing delay and gives up after voteRoundLimit failures.
func (r *Registry) ExecutionRun(escrowID string, nonce uint64, prompt []byte) func(context.Context) timeouts.Result {
	var failures int
	var started bool
	every := r.retryEvery()
	return func(ctx context.Context) timeouts.Result {
		session, live, finish, stop, ready := r.beginVote(ctx, escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, every)
		if !ready {
			return stop
		}
		defer finish()
		report := r.voteReporter(session, escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		if !started {
			started = true
			report(VoteStarted, 0, "")
		}
		now := r.voteNow()
		payload := timeoutclaim.Payload(session.Inference, nonce, prompt, timeoutclaim.UnknownDispatchStart)
		result, needsWait, err := live.VoteTimeout(ctx, nonce, time.Time{}, payload, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		switch {
		case needsWait:
			_, deadline := live.TimeoutDeadline(nonce, time.Time{})
			return waitAgain(now, max(time.Until(deadline), every))
		case result.DetailReason == user.TimeoutDetailConfirmedBeforeVote:
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: now.Add(every)}
		case result.Applied || (err == nil && result.Outcome == user.TimeoutOutcomeApplied):
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		case voteSkipped(result):
			report(VoteSkipped, failures, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		}
		failures++
		if failures >= voteRoundLimit {
			report(VoteGaveUp, failures, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		}
		return timeouts.Result{Outcome: timeouts.Retry, RetryAt: now.Add(executionRetryDelay(failures))}
	}
}

// RefusalRun posts one refusal timeout for escrowID, retries it with a growing delay and gives up after voteRoundLimit failures, reporting the give-up. A run whose verifiers returned errors, while the floor is still below the proof-close mark, chains a successor at that mark instead of giving up. Past the proof window the verifier votes yes without contacting the executor.
func (r *Registry) RefusalRun(escrowID string, nonce uint64, prompt []byte, escrowMissing bool) func(context.Context) timeouts.Result {
	var failures int
	var started bool
	every := r.retryEvery()
	return func(ctx context.Context) timeouts.Result {
		session, live, finish, stop, ready := r.beginVote(ctx, escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED, every)
		if !ready {
			return stop
		}
		defer finish()
		report := r.voteReporter(session, escrowID, nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		if !started {
			started = true
			report(VoteStarted, 0, "")
		}
		now := r.voteNow()
		payload := timeoutclaim.Payload(session.Inference, nonce, prompt, timeoutclaim.UnknownDispatchStart)
		result, needsWait, err := live.VoteTimeout(ctx, nonce, time.Time{}, payload, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		switch {
		case needsWait && stillPending(session, nonce):
			_, deadline := live.TimeoutDeadline(nonce, time.Time{})
			return waitAgain(now, max(time.Until(deadline), every))
		case needsWait:
			report(VoteSkipped, failures, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		case result.DetailReason == user.TimeoutDetailConfirmedBeforeVote:
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: now.Add(every)}
		case result.Applied || result.Outcome == user.TimeoutOutcomeApplied:
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		case voteSkipped(result):
			report(VoteSkipped, failures, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		case escrowMissing:
			report(VoteGaveUp, failures+1, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		case err == nil:
			report(VoteSkipped, failures, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		case errors.Is(err, user.ErrTimeoutNotApplied) && !refusalRetried(live, result):
			report(VoteGaveUp, failures+1, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		}
		failures++
		if failures >= voteRoundLimit {
			if result.Outcome == user.TimeoutOutcomeVoteCollectionFailed {
				if next := r.refusalProofSuccessor(session, live, escrowID, nonce, prompt, escrowMissing); next != nil {
					return timeouts.Result{Outcome: timeouts.Done, Next: next}
				}
			}
			report(VoteGaveUp, failures, result.Outcome)
			return timeouts.Result{Outcome: timeouts.Done}
		}
		delay := refusalRetryDelay << (failures - 1)
		return timeouts.Result{Outcome: timeouts.Retry, RetryAt: now.Add(delay)}
	}
}

// refusalProofSuccessor is the vote that runs once the proof window closes. It is absent when the record has no proof mark, or the floor is already there: those rounds give up.
func (r *Registry) refusalProofSuccessor(session EscrowSession, live *user.Session, escrowID string, nonce uint64, prompt []byte, escrowMissing bool) *timeouts.Action {
	if r.schedule == nil || live == nil || live.StateMachine() == nil {
		return nil
	}
	record, tracked := session.Inference(nonce)
	if !tracked {
		return nil
	}
	proofMark, err := state.RefusalProofMarkMs(&record, live.StateMachine().Config())
	if err != nil || proofMark <= 0 || r.schedule.FloorMs(escrowID) >= proofMark {
		return nil
	}
	return &timeouts.Action{
		EscrowID:    escrowID,
		Nonce:       nonce,
		Kind:        timeouts.Refused,
		MarkMs:      proofMark,
		HoldRetries: true,
		Run:         r.RefusalRun(escrowID, nonce, prompt, escrowMissing),
	}
}

// acquireVoteSession holds the serving session and keeps finalize away from it until finish runs.
func (r *Registry) acquireVoteSession(ctx context.Context, escrowID string, every time.Duration, shared bool) (session EscrowSession, live *user.Session, finish func(), stop timeouts.Result, ready bool) {
	now := r.voteNow()
	finish = func() {}
	if ctx.Err() != nil {
		return nil, nil, finish, waitAgain(now, every), false
	}
	session, release, ok := r.sessionForVote(escrowID)
	if !ok || session.UserSession() == nil {
		if release != nil {
			release()
		}
		return nil, nil, finish, waitAgain(now, every), false
	}
	live = session.UserSession()
	if !live.ChainMaxKnown() {
		release()
		return nil, nil, finish, waitAgain(now, every), false
	}
	handle, isHandle := session.(sessionHandle)
	locked := false
	if isHandle && !timeouts.Flushing(ctx) {
		if shared {
			locked = handle.finalizing.TryShare()
		} else {
			locked = handle.finalizing.TryLock()
		}
		if !locked {
			release()
			return nil, nil, finish, waitAgain(now, every), false
		}
	}
	finish = func() {
		if locked {
			if shared {
				handle.finalizing.Unshare()
			} else {
				handle.finalizing.Unlock()
			}
		}
		release()
	}
	return session, live, finish, timeouts.Result{}, true
}

func (r *Registry) beginVote(ctx context.Context, escrowID string, nonce uint64, kind types.TimeoutReason, every time.Duration) (session EscrowSession, live *user.Session, finish func(), stop timeouts.Result, ready bool) {
	now := r.voteNow()
	session, live, finish, stop, ready = r.acquireVoteSession(ctx, escrowID, every, true)
	if !ready {
		return nil, nil, finish, stop, false
	}
	if session.Phase() != types.PhaseActive {
		finish()
		return nil, nil, func() {}, timeouts.Result{Outcome: timeouts.Done}, false
	}
	snapshot := session.SnapshotStateNoInferences()
	if !quorum.Voteable(snapshot.Group, session.VoteThreshold(), nonce) {
		finish()
		return nil, nil, func() {}, timeouts.Result{Outcome: timeouts.Done}, false
	}
	if deadline, open := live.OpenVoteDeadline(nonce, kind); open && time.Until(deadline) > 0 {
		finish()
		return nil, nil, func() {}, waitAgain(now, max(time.Until(deadline), every)), false
	}
	check := live.TimeoutReady(ctx, nonce, kind)
	switch {
	case check.Err != nil:
		finish()
		return nil, nil, func() {}, waitAgain(now, every), false
	case check.Handoff || check.Skipped.DetailReason != "":
		finish()
		return nil, nil, func() {}, timeouts.Result{Outcome: timeouts.Done}, false
	}
	return session, live, finish, timeouts.Result{}, true
}

func refusalRetried(live *user.Session, result user.TimeoutResult) bool {
	if result.Outcome == user.TimeoutOutcomeVoteCollectionFailed {
		return true
	}
	if result.Outcome != user.TimeoutOutcomeInsufficientVotes || live == nil || live.StateMachine() == nil {
		return false
	}
	return live.StateMachine().Config().HeightsyncTimeoutClock
}

func stillPending(session EscrowSession, nonce uint64) bool {
	record, tracked := session.Inference(nonce)
	return tracked && record.Status == types.StatusPending
}

func (r *Registry) retryEvery() time.Duration {
	if r.driveEvery > 0 {
		return r.driveEvery
	}
	return driveEveryFloor
}

func (r *Registry) voteNow() time.Time {
	if r.schedule != nil {
		return r.schedule.Now()
	}
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func waitAgain(now time.Time, every time.Duration) timeouts.Result {
	return timeouts.Result{Outcome: timeouts.Wait, RetryAt: now.Add(every)}
}

func voteSkipped(result user.TimeoutResult) bool {
	return result.Outcome == user.TimeoutOutcomeSkipped ||
		result.DetailReason == user.TimeoutDetailNonceClosed ||
		result.DetailReason == user.TimeoutDetailNonceCapReached ||
		result.DetailReason == user.TimeoutDetailNotArmed
}

func (r *Registry) sessionForVote(escrowID string) (EscrowSession, func(), bool) {
	r.mu.Lock()
	if temporary, open := r.ephemeral[escrowID]; open {
		temporary.users.Add(1)
		r.mu.Unlock()
		return temporary.session, temporary.users.Done, true
	}
	r.mu.Unlock()
	return r.holdForSweep(escrowID)
}
