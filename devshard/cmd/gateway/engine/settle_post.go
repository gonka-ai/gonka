package engine

import (
	"context"
	"time"
)

// settle posts the chain vote for every nonce the race left unfinished. Execution
// and refusal votes go on the schedule; a miss claim stays on the settle queue.
// See race.md, "Timeout votes".
func (e *Engine) settle(outcome RaceOutcome, params any, registration *raceRegistration) {
	plan := outcome.TimeoutPlan()
	if len(plan) == 0 {
		outcome.releaseHeldFinishes()
		registration.release()
		return
	}
	poster := e.poster(outcome.EscrowID, params)
	scheduler, _ := poster.(voteScheduler)
	var queued, scheduled []TimeoutStep
	for _, step := range plan {
		switch {
		case step.Kind == SettleByMissClaim:
			queued = append(queued, step)
		case e.schedulable(scheduler, step):
			scheduled = append(scheduled, step)
		default:
			e.reportUnscheduled(step, poster)
		}
	}
	if len(scheduled) > 0 {
		tried := afterAll(len(scheduled), func() {
			e.decideHeldWinners(outcome.EscrowID, scheduled, registration)
			outcome.releaseHeldFinishes()
		})
		releaseRace := afterAll(len(scheduled), registration.release)
		for _, step := range scheduled {
			if !poster.Voteable(step.Nonce) {
				e.reportUnvoteable(step)
				tried()
				releaseRace()
				continue
			}
			kind := scheduler.VoteKind(step)
			pay := e.payRefusal(outcome.EscrowID, step.Nonce)
			if scheduler.ScheduleVote(step, outcome.Lifecycle.EscrowMissing, tried, releaseRace, pay) {
				if kind == ScheduleRefusal {
					e.oweScheduledRefusal(outcome, params, step)
				}
				registration.releaseClaim(step.Nonce)
				continue
			}
			tried()
			releaseRace()
		}
		if len(queued) == 0 {
			registration.releaseBarrier()
			return
		}
	}
	if len(queued) == 0 {
		outcome.releaseHeldFinishes()
		registration.release()
		return
	}
	groups := voteGroups(queued, poster)
	markPosted := afterAll(len(groups), outcome.releaseHeldFinishes)
	markSettled := afterAll(len(groups), registration.release)
	for _, group := range groups {
		e.oweRefusals(outcome, params, poster, group.steps)
		e.queueVotes(outcome, poster, registration, group.steps, func() {
			e.decideHeldWinners(outcome.EscrowID, group.steps, registration)
			markPosted()
		}, markSettled, firstVoteRound)
	}
}

// reportUnscheduled records a step the schedule does not post. A planned vote whose poster has no
// live schedule behind it stays unreported: the settle queue no longer carries it. A vote the
// schedule refuses because the record closed since the plan is a skip, reported as the settle
// queue's nonce-finished skip was.
func (e *Engine) reportUnscheduled(step TimeoutStep, poster TimeoutPoster) {
	scheduler, _ := poster.(voteScheduler)
	if step.Post && poster != nil && (scheduler == nil || e.deps.Schedule == nil) {
		return
	}
	skipped := step.Event
	skipped.Action = TimeoutActionSkipped
	if skipped.Reason == TimeoutReasonNone {
		skipped.Reason = TimeoutReasonNoPoster
		if step.Post && poster != nil {
			skipped.Reason = TimeoutReasonNonceFinished
		}
	}
	e.reportTimeout(skipped)
}

func (e *Engine) reportUnvoteable(step TimeoutStep) {
	skipped := step.Event
	skipped.Action = TimeoutActionSkipped
	skipped.Reason = TimeoutReasonUnvoteable
	e.reportTimeout(skipped)
}

func (e *Engine) schedulable(scheduler voteScheduler, step TimeoutStep) bool {
	return e.deps.Schedule != nil && scheduler != nil && step.Post && step.Kind == SettleByVote && scheduler.VoteKind(step) != ScheduleMiss
}

func (e *Engine) payRefusal(escrowID string, nonce uint64) func() {
	return func() {
		if e.deps.OwedVotes != nil {
			e.deps.OwedVotes.Paid(escrowID, nonce)
		}
	}
}

func (e *Engine) poster(escrowID string, params any) TimeoutPoster {
	if e.deps.Timeouts == nil {
		return nil
	}
	if resolved, ok := e.deps.Timeouts(escrowID, params); ok {
		return resolved
	}
	return nil
}

func (e *Engine) queueVotes(outcome RaceOutcome, poster TimeoutPoster, registration *raceRegistration, steps []TimeoutStep, afterPost, markSettled func(), round int) {
	due := func() time.Time { return earliestDue(steps, poster) }
	deadline := e.finishRechecked(steps, registration, due)
	unripe := func() bool { return deadline().After(e.settles.now()) }
	task := settleTask{
		deadline: deadline,
		wake:     e.stopping,
		post: func() {
			// A vote not yet due at Stop is left owed in the store or to the next boot's sweep.
			if e.stopping.Err() != nil && unripe() {
				markSettled()
				return
			}
			ctx, release := e.cancelUnripeOnStop(e.voteContext(outcome.RequestID), unripe)
			defer release()
			pass := settleSteps(ctx, poster, steps, outcome.Lifecycle.EscrowMissing, e.reportTimeout)
			if ctx.Err() != nil {
				markSettled()
				return
			}
			e.payRefusals(outcome.EscrowID, steps, pass.pending())
			e.followVotes(outcome, poster, registration, pass, afterPost, markSettled, round)
		},
	}
	e.settles.Add(task, int(e.deps.Config.Load().Engine.MaxConcurrentTimeoutVotes))
}

func (e *Engine) cancelUnripeOnStop(ctx context.Context, unripe func() bool) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.stopping, func() {
		if unripe() {
			cancel()
		}
	})
	return ctx, func() { stop(); cancel() }
}

func (e *Engine) followVotes(outcome RaceOutcome, poster TimeoutPoster, registration *raceRegistration, pass votePass, afterPost, markSettled func(), round int) {
	groups := voteGroups(pass.deferred, poster)
	if len(groups) == 0 {
		afterPost()
		e.retryRefusedVotes(outcome, poster, registration, pass.retries, markSettled, round)
		return
	}
	deferredPosted := afterAll(len(groups), afterPost)
	settled := afterAll(len(groups)+1, markSettled)
	for _, group := range groups {
		e.queueVotes(outcome, poster, registration, group.steps, deferredPosted, settled, round)
	}
	e.retryRefusedVotes(outcome, poster, registration, pass.retries, settled, round)
}

func (e *Engine) retryRefusedVotes(outcome RaceOutcome, poster TimeoutPoster, registration *raceRegistration, steps []TimeoutStep, markSettled func(), round int) {
	if len(steps) == 0 || round >= refusedVoteRetries || e.stopping.Err() != nil {
		if e.stopping.Err() == nil {
			e.payRefusals(outcome.EscrowID, steps, nil)
		}
		markSettled()
		return
	}
	retryAt := e.settles.now().Add(refusedVoteFirstRetryDelay << round)
	task := settleTask{
		deadline: func() time.Time { return retryAt },
		wake:     e.stopping,
		post: func() {
			pass := postTimeouts(e.voteContext(outcome.RequestID), poster, steps, outcome.Lifecycle.EscrowMissing, e.reportTimeout)
			e.payRefusals(outcome.EscrowID, steps, pass.pending())
			e.followVotes(outcome, poster, registration, pass, func() {}, markSettled, round+1)
		},
	}
	e.settles.Add(task, int(e.deps.Config.Load().Engine.MaxConcurrentTimeoutVotes))
}

func (e *Engine) reportTimeout(event TimeoutEvent) {
	if e.deps.Metrics != nil {
		e.deps.Metrics.RecordTimeout(event)
	}
}
