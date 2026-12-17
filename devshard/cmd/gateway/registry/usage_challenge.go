package registry

import (
	"context"

	"devshard/cmd/gateway/timeouts"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

func pruneUsageChallengePolls(session EscrowSession) {
	if live := session.UserSession(); live != nil {
		live.PruneUsageChallengePolls()
	}
}

func (l *timeoutLane) RegisterUsageChallenge(escrowID string, nonce uint64, reason types.UsageChallengeReason, markMs int64, release func()) bool {
	poll := usageChallengePolling{lane: l, escrowID: escrowID, nonce: nonce, reason: reason}
	action := poll.action(markMs)
	if release != nil {
		action.Tried = func() {
			defer release()
			l.schedule.EnsureHold(escrowID)
		}
	}
	return l.schedule.RegisterIfAbsent(action)
}

func (l *timeoutLane) CancelUsageChallenge(escrowID string, nonce uint64, detail string) {
	l.schedule.CancelWithDetail(escrowID, nonce, timeouts.UsageChallenge, detail)
}

type usageChallengePolling struct {
	lane             *timeoutLane
	escrowID         string
	nonce            uint64
	reason           types.UsageChallengeReason
	rounds           int
	assignedEndMs    int64
	assignedFailures int
}

func (p *usageChallengePolling) action(markMs int64) timeouts.Action {
	return timeouts.Action{
		EscrowID:    p.escrowID,
		Nonce:       p.nonce,
		Kind:        timeouts.UsageChallenge,
		MarkMs:      markMs,
		HoldRetries: true,
		Run:         p.run,
		Finished: func(detail string) {
			p.lane.ReportUsageChallenge(user.UsageChallengeEvent{
				EscrowID: p.escrowID, Nonce: p.nonce, Reason: p.reason,
				Stage: user.UsageChallengeFinished, Detail: detail,
			})
		},
	}
}

// settlesTemporarily reports a session rehydrated for one settlement. Its
// checks run only inside that settlement's sweep.
func (r *Registry) settlesTemporarily(escrowID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, open := r.ephemeral[escrowID]
	return open
}

func (p *usageChallengePolling) run(ctx context.Context) timeouts.Result {
	registry := p.lane.registry
	_, live, finish, stop, ready := registry.acquireVoteSession(ctx, p.escrowID, registry.retryEvery(), false)
	if !ready {
		return stop
	}
	defer finish()
	if !timeouts.Flushing(ctx) && registry.settlesTemporarily(p.escrowID) {
		return waitAgain(registry.voteNow(), registry.retryEvery())
	}

	step, blocked := live.UsageChallengePollStep(p.nonce)
	if blocked.Outcome != user.UsageChallengePollReady {
		return p.stopped(blocked)
	}
	if !step.Due() {
		next := p.action(step.MarkMs)
		return timeouts.Result{Outcome: timeouts.Wait, Next: &next}
	}

	startedAt := registry.voteNow()
	var result user.UsageChallengePollResult
	if step.Group {
		last := p.rounds == voteRoundLimit-1 || timeouts.Flushing(ctx)
		result = live.PollUsageChallengeGroup(ctx, p.nonce, last)
	} else {
		result = live.PollUsageChallengeAssigned(ctx, p.nonce)
	}
	if ctx.Err() != nil && !result.Applied {
		return waitAgain(registry.voteNow(), registry.retryEvery())
	}

	switch result.Outcome {
	case user.UsageChallengePollNext:
		p.assignedEndMs = 0
		next := p.action(result.NextMarkMs)
		return timeouts.Result{Applied: result.Applied, Next: &next}
	case user.UsageChallengePollRepeat:
		if !step.Group {
			// The floor can cross another window while a retry waits on the wall clock.
			if p.assignedEndMs != result.NextMarkMs {
				p.assignedEndMs = result.NextMarkMs
				p.assignedFailures = 0
			}
			p.assignedFailures++
			retryAt := startedAt.Add(executionRetryDelay(p.assignedFailures))
			endAt := startedAt.Add(state.UsageChallengeWindowRemaining(result.NextMarkMs, result.AttemptFloorMs))
			if p.assignedFailures >= voteRoundLimit || !retryAt.Before(endAt) || !registry.voteNow().Before(endAt) {
				next := p.action(result.NextMarkMs)
				return timeouts.Result{Applied: result.Applied, Next: &next}
			}
			return timeouts.Result{Outcome: timeouts.Retry, Applied: result.Applied, RetryAt: retryAt}
		}
		p.rounds++
		if p.rounds == voteRoundLimit {
			live.ForgetUsageChallengePoll(p.nonce, user.UsageChallengeDetailNoSignedVotes)
			return timeouts.Result{Applied: result.Applied, Detail: user.UsageChallengeDetailNoSignedVotes}
		}
		return timeouts.Result{Outcome: timeouts.Retry, Applied: result.Applied, RetryAt: startedAt.Add(executionRetryDelay(p.rounds))}
	default:
		return p.stopped(result)
	}
}

func (p *usageChallengePolling) stopped(result user.UsageChallengePollResult) timeouts.Result {
	if result.Outcome != user.UsageChallengePollWait {
		return timeouts.Result{Applied: result.Applied, Detail: result.Detail}
	}
	wait := waitAgain(p.lane.registry.voteNow(), p.lane.registry.retryEvery())
	wait.Applied = result.Applied
	return wait
}
