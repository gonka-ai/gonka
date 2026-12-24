package warmup

import (
	"context"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/modalities"
	"devshard/user"
)

type Timeouts interface {
	RecordTimeout(event engine.TimeoutEvent)
}

// Voter settles a nonce the gateway committed outside the scheduler's serving path, which nothing else ever would. With OnlyDue it leaves a nonce whose deadline is still ahead as deferred instead of waiting for it.
type Voter struct {
	Posters  Posters
	Timeouts Timeouts
	Pace     *VotePacer
	OnlyDue  bool

	MediaVotes *engine.MediaVotes
}

// Settle resolves a nonce no reply finished and reports the vote it posted; voted is false when no poster could be resolved, which it records as skipped.
func (v Voter) Settle(ctx context.Context, escrowID, model string, params user.InferenceParams, nonce uint64, acknowledged bool) (posted engine.TimeoutEvent, voted bool) {
	if v.Posters == nil {
		return engine.TimeoutEvent{}, false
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
		return engine.TimeoutEvent{}, false
	}
	if !poster.Voteable(nonce) {
		unvoteable := event
		unvoteable.Action, unvoteable.Reason = engine.TimeoutActionSkipped, engine.TimeoutReasonUnvoteable
		v.recordTimeout(unvoteable)
		return unvoteable, true
	}
	v.recordTimeout(event)

	posted = event
	step := engine.TimeoutStep{Nonce: nonce, StartedAt: time.Unix(params.StartedAt, 0)}
	if v.Pace != nil {
		step.Pace = v.Pace.Wait
	}
	mediaBytes := v.mediaBytes(params)
	vote, err := v.settleStep(ctx, poster, step, mediaBytes)
	for vote.Deferred && !v.OnlyDue {
		var carriesPrompt bool
		poster, carriesPrompt = engine.ShedPrompt(poster, nonce)
		wait := time.Until(poster.VoteDeadline(nonce, step.StartedAt))
		if carriesPrompt {
			wait = min(wait, engine.PromptRecheckDelay)
		}
		if err = SleepFor(ctx, wait); err != nil {
			vote = engine.TimeoutVote{}
			break
		}
		vote, err = v.settleStep(ctx, poster, step, mediaBytes)
	}
	posted.Action, posted.Reason = engine.TimeoutOutcome(vote, err, false)
	if vote.Deferred {
		posted.Action = engine.TimeoutActionDeferred
	}
	v.recordTimeout(posted)
	return posted, true
}

func (v Voter) mediaBytes(params user.InferenceParams) int {
	if v.MediaVotes == nil || !modalities.CarriesFile(params.Prompt) {
		return engine.NoMediaBytes
	}
	return len(params.Prompt)
}

func (v Voter) settleStep(ctx context.Context, poster engine.TimeoutPoster, step engine.TimeoutStep, mediaBytes int) (engine.TimeoutVote, error) {
	if mediaBytes == engine.NoMediaBytes {
		return poster.SettleTimeout(ctx, step)
	}
	release, pace := func() {}, step.Pace
	defer func() { release() }()
	step.Pace = func(ctx context.Context) (err error) {
		if pace != nil {
			if err := pace(ctx); err != nil {
				return err
			}
		}
		if _, carriesPrompt := engine.ShedPrompt(poster, step.Nonce); carriesPrompt {
			release, err = v.MediaVotes.Acquire(ctx, mediaBytes)
		}
		return err
	}
	return poster.SettleTimeout(ctx, step)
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
