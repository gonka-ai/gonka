package warmup

import (
	"context"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/user"
)

type Timeouts interface {
	RecordTimeout(event engine.TimeoutEvent)
}

// Voter settles a nonce the gateway committed outside the scheduler's serving path, which nothing else ever would.
type Voter struct {
	Posters  Posters
	Timeouts Timeouts
	Pace     *VotePacer
	Queue    *engine.VoteQueue
}

type owedVote struct {
	voter    Voter
	escrowID string
	params   user.InferenceParams
	poster   engine.TimeoutPoster
	event    engine.TimeoutEvent
	step     engine.TimeoutStep
}

// Settle resolves a nonce no reply finished and reports the vote it posted, waiting on the calling goroutine for each deadline; voted is false when no poster could be resolved, which it records as skipped.
func (v Voter) Settle(ctx context.Context, escrowID, model string, params user.InferenceParams, nonce uint64, acknowledged bool) (posted engine.TimeoutEvent, voted bool) {
	owed, posted, voted := v.open(escrowID, model, params, nonce, acknowledged)
	if owed == nil {
		return posted, voted
	}
	vote, err := owed.poster.SettleTimeout(ctx, owed.step)
	for vote.Deferred {
		if err = waitUntil(ctx, owed.deadline()); err != nil {
			vote = engine.TimeoutVote{}
			break
		}
		vote, err = owed.poster.SettleTimeout(ctx, owed.step)
	}
	return owed.finish(vote, err), true
}

// Owe votes the nonce as Settle does but holds it in the queue until its deadline instead of waiting on a goroutine, and calls done exactly once when the vote has its outcome or is skipped; wake being done ends the wait at once, as it ends Settle's.
func (v Voter) Owe(wake context.Context, escrowID, model string, params user.InferenceParams, nonce uint64, acknowledged bool, done func()) {
	owed, _, _ := v.open(escrowID, model, params, nonce, acknowledged)
	if owed == nil {
		done()
		return
	}
	owed.hold(wake, done)
}

func (v Voter) open(escrowID, model string, params user.InferenceParams, nonce uint64, acknowledged bool) (owed *owedVote, posted engine.TimeoutEvent, voted bool) {
	if v.Posters == nil {
		return nil, engine.TimeoutEvent{}, false
	}
	kind := engine.TimeoutKindRefused
	if acknowledged {
		kind = engine.TimeoutKindExecution
	}
	event := engine.TimeoutEvent{
		EscrowID: escrowID,
		Model:    model,
		Nonce:    nonce,
		Kind:     kind,
		Action:   engine.TimeoutActionStarted,
	}

	poster, resolved := v.Posters(escrowID, params)
	if !resolved {
		v.recordTimeout(engine.TimeoutEvent{
			EscrowID: escrowID, Model: model, Nonce: nonce, Kind: kind,
			Action: engine.TimeoutActionSkipped, Reason: engine.TimeoutReasonNoPoster,
		})
		return nil, engine.TimeoutEvent{}, false
	}
	if !poster.Voteable(nonce) {
		unvoteable := event
		unvoteable.Action, unvoteable.Reason = engine.TimeoutActionSkipped, engine.TimeoutReasonUnvoteable
		v.recordTimeout(unvoteable)
		return nil, unvoteable, true
	}
	v.recordTimeout(event)

	step := engine.TimeoutStep{Nonce: nonce, StartedAt: time.Unix(params.StartedAt, 0)}
	if v.Pace != nil {
		step.Pace = v.Pace.Wait
	}
	return &owedVote{voter: v, escrowID: escrowID, params: params, poster: poster, event: event, step: step}, event, true
}

func (o *owedVote) deadline() time.Time {
	return o.poster.VoteDeadline(o.step.Nonce, o.step.StartedAt)
}

func (o *owedVote) finish(vote engine.TimeoutVote, err error) engine.TimeoutEvent {
	posted := o.event
	posted.Action, posted.Reason = engine.TimeoutOutcome(vote, err, false)
	o.voter.recordTimeout(posted)
	return posted
}

func (o *owedVote) hold(wake context.Context, done func()) {
	o.voter.Queue.Add(o.deadline, wake, func() { o.post(wake, done) })
}

func (o *owedVote) post(wake context.Context, done func()) {
	if err := wake.Err(); err != nil {
		o.finish(engine.TimeoutVote{}, err)
		done()
		return
	}
	vote, err := o.poster.SettleTimeout(wake, o.step)
	if vote.Deferred {
		o.releasePrompt(vote.Kind)
		o.hold(wake, done)
		return
	}
	o.finish(vote, err)
	done()
}

func (o *owedVote) releasePrompt(waitingFor engine.TimeoutKind) {
	if waitingFor != engine.TimeoutKindExecution {
		return
	}
	o.params.Prompt = nil
	if poster, resolved := o.voter.Posters(o.escrowID, o.params); resolved {
		o.poster = poster
	}
}

func (v Voter) recordTimeout(event engine.TimeoutEvent) {
	if v.Timeouts != nil {
		v.Timeouts.RecordTimeout(event)
	}
}

// settleUnfinishedProbe resolves a nonce committed outside the scheduler, which nothing else ever would.
func (w *Prober) settleUnfinishedProbe(ctx context.Context, escrowID, model string, params user.InferenceParams, nonce uint64, acknowledged bool) {
	posted, voted := Voter{Posters: w.posters, Timeouts: w.timeouts}.Settle(ctx, escrowID, model, params, nonce, acknowledged)
	if voted && w.narrator != nil {
		w.narrator.WarmupVoted(escrowID, nonce, posted.Action, posted.Reason)
	}
}

func (w *Prober) owe(escrowID, model string, nonce uint64, params user.InferenceParams) {
	if w.owed != nil {
		w.owed.Owe(engine.OwedVote{EscrowID: escrowID, Nonce: nonce, StartedAt: time.Unix(params.StartedAt, 0), Model: model, Params: params})
	}
}

func (w *Prober) paid(escrowID string, nonce uint64) {
	if w.owed != nil {
		w.owed.Paid(escrowID, nonce)
	}
}

func waitUntil(ctx context.Context, deadline time.Time) error {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
