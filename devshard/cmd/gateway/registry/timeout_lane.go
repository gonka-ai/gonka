package registry

import (
	"context"
	"errors"
	"time"

	"devshard/cmd/gateway/quorum"
	"devshard/cmd/gateway/timeouts"
	"devshard/gatewayprotocol/timeoutclaim"
	"devshard/types"
	"devshard/user"
)

const (
	executionRetryTick = 15 * time.Second
	executionRetryCap  = 128
	refusalRetryDelay  = 30 * time.Second
	refusalGiveUpAfter = 5
)

// timeoutLane is the schedule, as a session's TimeoutSink. Calls arrive under
// the session lock. Drive, Hold, and Run do not: the schedule runs them later.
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

func (l *timeoutLane) Handoff(escrowID string, nonce uint64, markMs int64) {
	l.schedule.Handoff(types.TimeoutReason_TIMEOUT_REASON_REFUSED, l.execution(escrowID, nonce, markMs, nil))
}

func (l *timeoutLane) Cancel(escrowID string, nonce uint64, kind types.TimeoutReason) {
	l.schedule.Cancel(escrowID, nonce, kind)
}

func (l *timeoutLane) Close(escrowID string) {
	l.schedule.Close(escrowID)
}

func (l *timeoutLane) execution(escrowID string, nonce uint64, markMs int64, prompt []byte) timeouts.Action {
	return timeouts.Action{
		EscrowID: escrowID,
		Nonce:    nonce,
		Kind:     types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		MarkMs:   markMs,
		Run:      l.registry.ExecutionRun(escrowID, nonce, prompt),
	}
}

// ExecutionRun posts one execution vote for escrowID. prompt is the race's prompt; a session-opened action passes nil.
// The retry count lives in the closure, so a new session after a restart starts it again at one tick.
func (r *Registry) ExecutionRun(escrowID string, nonce uint64, prompt []byte) func(context.Context) timeouts.Result {
	var failures int
	every := r.driveEvery
	if every <= 0 {
		every = time.Second
	}
	return func(ctx context.Context) timeouts.Result {
		if ctx.Err() != nil {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		session, release, ok := r.sessionForVote(escrowID)
		if !ok {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		defer release()
		live := session.UserSession()
		if !live.ChainMaxKnown() {
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: time.Now().Add(every)}
		}
		handle, isHandle := session.(sessionHandle)
		if isHandle && !timeouts.Flushing(ctx) && !handle.finalizing.TryLock() {
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: time.Now().Add(every)}
		}
		if isHandle && !timeouts.Flushing(ctx) {
			defer handle.finalizing.Unlock()
		}
		if session.Phase() != types.PhaseActive {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		snapshot := session.SnapshotStateNoInferences()
		if !quorum.Voteable(snapshot.Group, session.VoteThreshold(), nonce) {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		check := live.TimeoutReady(ctx, nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		switch {
		case check.Err != nil:
			return timeouts.Result{Outcome: timeouts.Done}
		case check.Handoff || check.Skipped.DetailReason != "":
			return timeouts.Result{Outcome: timeouts.Done}
		case check.AwaitFloor:
			return timeouts.Result{Outcome: timeouts.Wait}
		}
		payload := timeoutclaim.Payload(session.Inference, nonce, prompt, 0)
		result, needsWait, err := live.VoteTimeout(ctx, nonce, time.Time{}, payload, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		switch {
		case needsWait || result.DetailReason == "confirmed_before_vote":
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: time.Now().Add(every)}
		case result.Applied:
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		case result.Outcome == "skipped" || result.DetailReason == "nonce_closed" || result.DetailReason == "nonce_cap_reached" || result.DetailReason == "timeout_not_armed":
			return timeouts.Result{Outcome: timeouts.Done}
		case err == nil && result.Outcome == "applied":
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		}
		failures++
		shift := failures - 1
		if shift > 7 {
			shift = 7
		}
		delay := time.Duration(1<<shift) * executionRetryTick
		if delay > time.Duration(executionRetryCap)*executionRetryTick {
			delay = time.Duration(executionRetryCap) * executionRetryTick
		}
		return timeouts.Result{Outcome: timeouts.Retry, RetryAt: time.Now().Add(delay)}
	}
}

// RefusalRun posts one refusal. prompt is the race's prompt. The book is paid
// by the caller when the result is Done and the context is still live: a
// judged vote, a give-up on the fifth failure, or an escrow that is gone.
// The fifth failure is the one that stops; the four before it wait
// 30s, 60s, 120s, and 240s.
func (r *Registry) RefusalRun(escrowID string, nonce uint64, prompt []byte, escrowMissing bool) func(context.Context) timeouts.Result {
	var failures int
	every := r.driveEvery
	if every <= 0 {
		every = time.Second
	}
	return func(ctx context.Context) timeouts.Result {
		if ctx.Err() != nil {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		session, release, ok := r.sessionForVote(escrowID)
		if !ok || session.UserSession() == nil {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		defer release()
		live := session.UserSession()
		if !live.ChainMaxKnown() {
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: time.Now().Add(every)}
		}
		handle, isHandle := session.(sessionHandle)
		if isHandle && !timeouts.Flushing(ctx) && !handle.finalizing.TryLock() {
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: time.Now().Add(every)}
		}
		if isHandle && !timeouts.Flushing(ctx) {
			defer handle.finalizing.Unlock()
		}
		if session.Phase() != types.PhaseActive {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		snapshot := session.SnapshotStateNoInferences()
		if !quorum.Voteable(snapshot.Group, session.VoteThreshold(), nonce) {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		check := live.TimeoutReady(ctx, nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		switch {
		case check.Err != nil || check.Handoff || check.Skipped.DetailReason != "":
			return timeouts.Result{Outcome: timeouts.Done}
		case check.AwaitFloor:
			return timeouts.Result{Outcome: timeouts.Wait}
		}
		payload := timeoutclaim.Payload(session.Inference, nonce, prompt, 0)
		result, needsWait, err := live.VoteTimeout(ctx, nonce, time.Time{}, payload, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		switch {
		case needsWait:
			return timeouts.Result{Outcome: timeouts.Done}
		case result.DetailReason == "confirmed_before_vote":
			return timeouts.Result{Outcome: timeouts.Wait, RetryAt: time.Now().Add(every)}
		case result.Applied || result.Outcome == "applied":
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		case result.Outcome == "skipped" || result.DetailReason == "nonce_closed" || result.DetailReason == "nonce_cap_reached" || result.DetailReason == "timeout_not_armed":
			return timeouts.Result{Outcome: timeouts.Done}
		case escrowMissing:
			return timeouts.Result{Outcome: timeouts.Done}
		case errors.Is(err, user.ErrTimeoutNotApplied) && result.Outcome != user.TimeoutOutcomeVoteCollectionFailed:
			return timeouts.Result{Outcome: timeouts.Done}
		case err == nil:
			return timeouts.Result{Outcome: timeouts.Done}
		}
		failures++
		if failures >= refusalGiveUpAfter {
			return timeouts.Result{Outcome: timeouts.Done}
		}
		delay := refusalRetryDelay << (failures - 1)
		return timeouts.Result{Outcome: timeouts.Retry, RetryAt: time.Now().Add(delay)}
	}
}

// sessionForVote returns the session a vote runs against. A settlement
// rehydrate is not in the live set, so the vote uses the session the
// rehydrate opened. Any other session is held the way a sweep held it.
func (r *Registry) sessionForVote(escrowID string) (EscrowSession, func(), bool) {
	r.mu.Lock()
	if session, open := r.ephemeral[escrowID]; open {
		r.mu.Unlock()
		return session, func() {}, true
	}
	r.mu.Unlock()
	return r.holdForSweep(escrowID)
}
