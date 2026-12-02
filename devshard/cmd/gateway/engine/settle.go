package engine

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"devshard/logging"
	"devshard/user"
)

// TimeoutPoster posts one nonce's vote and says when the protocol will accept it, so the queue can hold
// the vote without a goroutine sleeping for it. See README, "Timeout votes".
type TimeoutPoster interface {
	SettleTimeout(ctx context.Context, step TimeoutStep) (TimeoutVote, error)
	VoteDeadline(nonce uint64, startedAt time.Time) time.Time
	Voteable(nonce uint64) bool
}

// ScheduledVote is how a poster placed one step on the schedule.
type ScheduledVote uint8

const (
	// ScheduleMiss means the step is not a vote the schedule posts. A miss claim stays on the settle queue.
	ScheduleMiss ScheduledVote = iota
	// ScheduleExecution is a Started record. The race releases at the first try.
	ScheduleExecution
	// ScheduleRefusal is a Pending record, including one that already has a receipt.
	ScheduleRefusal
)

// voteScheduler registers a race's vote on the process schedule. VoteKind reads
// the record: Pending is a refusal, Started is an execution. ScheduleVote
// registers that action. tried fires with the group when the vote is first
// tried. release fires at the step's release point: the first try for an
// execution, and when the action leaves for a refusal. pay fires when a
// refusal is posted or given up, not when Stop drops it unposted.
type voteScheduler interface {
	VoteKind(step TimeoutStep) ScheduledVote
	ScheduleVote(step TimeoutStep, escrowMissing bool, tried, release, pay func()) bool
}

type TimeoutVote struct {
	Kind          TimeoutKind
	Detail        string
	Skipped       bool
	Unjudged      bool
	VerifyRejects []string
	Completeness  MissProofCompleteness
	Deferred      bool
	// Handoff means a refusal's record started. The execution vote belongs to the schedule.
	Handoff bool
}

type TimeoutEvent struct {
	RequestID     string
	EscrowID      string
	Participant   string
	Model         string
	Nonce         uint64
	Kind          TimeoutKind
	Action        TimeoutAction
	Reason        TimeoutReason
	VerifyRejects []string
	Completeness  MissProofCompleteness
}

// SettleKind is how a nonce is settled. See ../docs/race.md, "Error misses".
type SettleKind int

const (
	SettleByVote SettleKind = iota
	SettleByMissClaim
)

// TimeoutStep is one nonce's vote; StartedAt is the race's start, the stamp every nonce it commits carries, not the attempt's dispatch. See README, "Timeout votes".
type TimeoutStep struct {
	Nonce     uint64
	StartedAt time.Time
	Post      bool
	Kind      SettleKind
	Proof     *MissProof
	Event     TimeoutEvent
	Pace      func(ctx context.Context) error
}

func timeoutKind(a AttemptOutcome) TimeoutKind {
	if a.claimsMiss() {
		return TimeoutKindErrorMiss
	}
	if a.ReceiptTime.IsZero() {
		return TimeoutKindRefused
	}
	return TimeoutKindExecution
}

func timeoutVoteKind(vote, fallback TimeoutKind) TimeoutKind {
	switch vote {
	case TimeoutKindRefused, TimeoutKindExecution:
		return vote
	}
	return fallback
}

func (o RaceOutcome) nonceSettled(a AttemptOutcome) bool {
	return a.FinishApplied && !a.emptyStream() && !a.errorStream()
}

// timeoutSkipReason names every skip; a diverged escrow state is deliberately not one. See race.md, "Timeout votes".
func (o RaceOutcome) timeoutSkipReason(a AttemptOutcome) (TimeoutReason, bool) {
	if a.claimsMiss() {
		return TimeoutReasonUnset, false
	}
	switch {
	case a.PhaseTransitionAborted:
		return TimeoutReasonPhaseAborted, true
	case a.emptyStream() && a.FinishApplied:
		return TimeoutReasonEmptyStream, true
	case a.FinishApplied:
		return TimeoutReasonNonceFinished, true
	}
	return TimeoutReasonUnset, false
}

func (o RaceOutcome) releaseHeldFinishes() {
	for _, attempt := range o.Attempts {
		attempt.MissProof.releaseHeldFinish()
	}
}

func (o RaceOutcome) TimeoutPlan() []TimeoutStep {
	steps := make([]TimeoutStep, 0, len(o.Attempts))
	for _, attempt := range o.Attempts {
		if o.nonceSettled(attempt) {
			continue
		}
		step := TimeoutStep{
			Nonce:     attempt.Nonce,
			StartedAt: attempt.StartedAt,
			Event: TimeoutEvent{
				RequestID:   o.RequestID,
				EscrowID:    o.EscrowID,
				Participant: attempt.Participant,
				Model:       o.Model,
				Nonce:       attempt.Nonce,
				Kind:        timeoutKind(attempt),
				Action:      TimeoutActionSkipped,
			},
		}
		if reason, skip := o.timeoutSkipReason(attempt); skip {
			step.Event.Reason = reason
		} else {
			step.Post = true
			if attempt.claimsMiss() {
				step.Kind, step.Proof = SettleByMissClaim, attempt.MissProof
			}
			step.Event.Action = TimeoutActionStarted
			step.Event.Reason = TimeoutReasonNone
		}
		steps = append(steps, step)
	}
	return steps
}

type votePass struct {
	retries  []TimeoutStep
	deferred []TimeoutStep
}

func (p *votePass) take(step TimeoutStep, place voteFollowUp) {
	switch place {
	case followUpRetry:
		p.retries = append(p.retries, step)
	case followUpDeferred:
		p.deferred = append(p.deferred, step)
	}
}

func (p *votePass) pending() []TimeoutStep { return slices.Concat(p.retries, p.deferred) }

// settleSteps reports a posted vote's started event before the post and its result after, and returns the votes left to retry or defer. See README, "Timeout votes".
func settleSteps(ctx context.Context, poster TimeoutPoster, steps []TimeoutStep, escrowMissing bool, report func(TimeoutEvent)) votePass {
	var pass votePass
	for _, step := range steps {
		// A started event for a vote nobody attempts reads as a hung settle when no completion follows.
		if !step.Post || poster == nil {
			skipped := step.Event
			skipped.Action = TimeoutActionSkipped
			if skipped.Reason == TimeoutReasonNone {
				skipped.Reason = TimeoutReasonNoPoster
			}
			report(skipped)
			continue
		}
		pass.take(step, postTimeout(ctx, poster, step, escrowMissing, report))
	}
	return pass
}

var postAtOnce time.Time

type voteGroup struct {
	deadline time.Time
	steps    []TimeoutStep
}

func voteGroups(plan []TimeoutStep, poster TimeoutPoster) []voteGroup {
	var groups []voteGroup
	for _, step := range plan {
		due := voteDue(step, poster)
		index := slices.IndexFunc(groups, func(group voteGroup) bool { return group.deadline.Equal(due) })
		if index < 0 {
			groups = append(groups, voteGroup{deadline: due})
			index = len(groups) - 1
		}
		groups[index].steps = append(groups[index].steps, step)
	}
	return groups
}

func earliestDue(steps []TimeoutStep, poster TimeoutPoster) time.Time {
	earliest := voteDue(steps[0], poster)
	for _, step := range steps[1:] {
		if due := voteDue(step, poster); due.Before(earliest) {
			earliest = due
		}
	}
	return earliest
}

func voteDue(step TimeoutStep, poster TimeoutPoster) time.Time {
	if !step.Post || poster == nil {
		return postAtOnce
	}
	return poster.VoteDeadline(step.Nonce, step.StartedAt)
}

func afterAll(count int, done func()) func() {
	var remaining atomic.Int64
	remaining.Store(int64(count))
	return func() {
		if remaining.Add(-1) == 0 {
			done()
		}
	}
}

func postTimeouts(ctx context.Context, poster TimeoutPoster, steps []TimeoutStep, escrowMissing bool, report func(TimeoutEvent)) votePass {
	var pass votePass
	for _, step := range steps {
		pass.take(step, postTimeout(ctx, poster, step, escrowMissing, report))
	}
	return pass
}

func postTimeout(ctx context.Context, poster TimeoutPoster, step TimeoutStep, escrowMissing bool, report func(TimeoutEvent)) voteFollowUp {
	if !poster.Voteable(step.Nonce) {
		unvoteable := step.Event
		unvoteable.Action, unvoteable.Reason = TimeoutActionSkipped, TimeoutReasonUnvoteable
		report(unvoteable)
		return followUpNone
	}
	report(step.Event)
	vote, err := poster.SettleTimeout(ctx, step)
	if vote.Handoff {
		handed := step.Event
		handed.Action = TimeoutActionSkipped
		handed.Reason = firstNamed(vote.Detail, "confirmed_before_vote")
		report(handed)
		if eOwns, _ := ctx.Value(scheduleOwnsExecution{}).(bool); eOwns {
			return followUpNone
		}
		return followUpDeferred
	}
	if vote.Deferred {
		deferred := step.Event
		deferred.Action = TimeoutActionDeferred
		report(deferred)
		return followUpDeferred
	}
	posted := step.Event
	posted.Kind = timeoutVoteKind(vote.Kind, posted.Kind)
	posted.Action, posted.Reason = TimeoutOutcome(vote, err, escrowMissing)
	posted.VerifyRejects, posted.Completeness = vote.VerifyRejects, vote.Completeness
	report(posted)
	if step.Event.Kind == TimeoutKindRefused && posted.Kind == TimeoutKindRefused &&
		posted.Action == TimeoutActionFailed && !escrowMissing && (vote.Unjudged || !errors.Is(err, user.ErrTimeoutNotApplied)) {
		return followUpRetry
	}
	return followUpNone
}

// TimeoutOutcome classifies what a posted vote came back as, preferring the handler's own detail. See README, "Timeout votes".
func TimeoutOutcome(vote TimeoutVote, err error, escrowMissing bool) (action TimeoutAction, reason TimeoutReason) {
	switch {
	case errors.Is(err, user.ErrInferenceMissed):
		return TimeoutActionCompleted, TimeoutReasonNone
	case errors.Is(err, user.ErrNonceFinishedWhileWaiting):
		return TimeoutActionSkipped, TimeoutReasonNonceFinished
	case errors.Is(err, user.ErrTimeoutNotApplied):
		return TimeoutActionFailed, firstNamed(vote.Detail, TimeoutReasonNotApplied)
	case err != nil && escrowMissing:
		return TimeoutActionFailed, TimeoutReasonEscrowGone
	case err != nil:
		return TimeoutActionFailed, firstNamed(vote.Detail, TimeoutReasonCollectionError)
	case vote.Skipped:
		return TimeoutActionSkipped, skippedReason(vote.Detail)
	}
	return TimeoutActionCompleted, TimeoutReasonNone
}

func skippedReason(detail string) TimeoutReason {
	if detail == sessionDetailNonceClosed {
		return TimeoutReasonNonceFinished
	}
	return firstNamed(detail, TimeoutReasonNonceFinished)
}

func firstNamed(detail string, fallback TimeoutReason) TimeoutReason {
	if detail != "" {
		return TimeoutReason(detail)
	}
	return fallback
}

type scheduleOwnsExecution struct{}

// voteContext carries the request id and, when the schedule posts execution votes, the hand-off flag.
func (e *Engine) voteContext(requestID string) context.Context {
	ctx := settleContext(requestID)
	if e.deps.Schedule != nil {
		ctx = context.WithValue(ctx, scheduleOwnsExecution{}, true)
	}
	return ctx
}

// settleContext carries the race's request id into the shared session's timeout stages; an empty id adds none. See README, "Timeout votes".
func settleContext(requestID string) context.Context {
	if requestID == "" {
		return context.Background()
	}
	withRequest, _ := logging.WithRequestID(context.Background(), requestID)
	return withRequest
}
