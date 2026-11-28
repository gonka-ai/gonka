package warmup

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/user"
)

const oweWait = 30 * time.Millisecond

type oweTimeouts struct {
	mu     sync.Mutex
	events []engine.TimeoutEvent
}

func (o *oweTimeouts) RecordTimeout(event engine.TimeoutEvent) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, event)
}

func (o *oweTimeouts) last() engine.TimeoutEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.events[len(o.events)-1]
}

type scriptedPoster struct {
	deadline atomic.Value
	votes    chan engine.TimeoutVote
	calls    atomic.Int64
}

func newScriptedPoster(deadline time.Time, votes ...engine.TimeoutVote) *scriptedPoster {
	poster := &scriptedPoster{votes: make(chan engine.TimeoutVote, len(votes)+1)}
	poster.deadline.Store(deadline)
	for _, vote := range votes {
		poster.votes <- vote
	}
	return poster
}

func (p *scriptedPoster) VoteDeadline(uint64, time.Time) time.Time {
	return p.deadline.Load().(time.Time)
}

func (p *scriptedPoster) Voteable(uint64) bool { return true }

func (p *scriptedPoster) SettleTimeout(context.Context, engine.TimeoutStep) (engine.TimeoutVote, error) {
	p.calls.Add(1)
	vote := <-p.votes
	if vote.Deferred {
		p.deadline.Store(time.Now().Add(oweWait))
	}
	return vote, nil
}

type unvoteablePoster struct{ *scriptedPoster }

func (unvoteablePoster) Voteable(uint64) bool { return false }

func oweVoter(posters Posters, timeouts Timeouts) Voter {
	return Voter{Posters: posters, Timeouts: timeouts, Queue: engine.NewVoteQueue(time.Now)}
}

func oweOnce(voter Voter, wake context.Context, params user.InferenceParams) *atomic.Int64 {
	doneCalls := &atomic.Int64{}
	voter.Owe(wake, "escrow-1", "model-a", params, 7, false, func() { doneCalls.Add(1) })
	return doneCalls
}

// Test flow:
//  1. In a time bubble, owe a vote whose deadline is 30ms away and let every goroutine block.
//  2. Assert no round ran and `done` has not been called, so the vote is held with nothing running for it.
//  3. Advance the clock to the deadline and assert one round posted, the last event is a completed vote and `done` ran once.
func TestOweHoldsTheVoteUntilItsDeadlineAndVotesOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		poster := newScriptedPoster(time.Now().Add(oweWait), engine.TimeoutVote{Kind: engine.TimeoutKindRefused})
		timeouts := &oweTimeouts{}
		voter := oweVoter(func(string, any) (engine.TimeoutPoster, bool) { return poster, true }, timeouts)

		doneCalls := oweOnce(voter, t.Context(), user.InferenceParams{})
		synctest.Wait()

		if poster.calls.Load() != 0 || doneCalls.Load() != 0 {
			t.Fatalf("rounds = %d, done = %d before the deadline, want 0 and 0", poster.calls.Load(), doneCalls.Load())
		}
		time.Sleep(oweWait)
		synctest.Wait()

		if poster.calls.Load() != 1 || doneCalls.Load() != 1 || timeouts.last().Action != engine.TimeoutActionCompleted {
			t.Errorf("rounds = %d, done = %d, last event = %+v, want 1, 1 and a completed vote", poster.calls.Load(), doneCalls.Load(), timeouts.last())
		}
	})
}

// Test flow:
//  1. In a time bubble, owe a vote whose first round comes back deferred for an execution round and whose second round posts.
//  2. Advance the clock past the second deadline.
//  3. Assert exactly two rounds ran, started then completed were recorded, `done` ran once, and the poster was resolved again with no prompt once the vote waited for execution.
func TestOweReschedulesADeferredVoteDropsItsPromptAndVotesOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		poster := newScriptedPoster(time.Now(), engine.TimeoutVote{Deferred: true, Kind: engine.TimeoutKindExecution}, engine.TimeoutVote{Kind: engine.TimeoutKindExecution})
		timeouts := &oweTimeouts{}
		var prompts [][]byte
		voter := oweVoter(func(_ string, params any) (engine.TimeoutPoster, bool) {
			prompts = append(prompts, params.(user.InferenceParams).Prompt)
			return poster, true
		}, timeouts)

		doneCalls := oweOnce(voter, t.Context(), user.InferenceParams{Prompt: []byte("prompt")})
		synctest.Wait()
		time.Sleep(oweWait)
		synctest.Wait()

		if len(prompts) != 2 || string(prompts[0]) != "prompt" || prompts[1] != nil {
			t.Errorf("poster resolved with prompts %q, want the prompt first and none after the deferral to execution", prompts)
		}
		if poster.calls.Load() != 2 || doneCalls.Load() != 1 || len(timeouts.events) != 2 || timeouts.events[0].Action != engine.TimeoutActionStarted || timeouts.last().Action != engine.TimeoutActionCompleted {
			t.Errorf("rounds = %d, done = %d, events = %+v, want 2, 1 and started then completed", poster.calls.Load(), doneCalls.Load(), timeouts.events)
		}
	})
}

// Test flow:
//  1. In a time bubble, owe a vote whose deadline is an hour away and cancel the wake context.
//  2. Assert no round was posted and `done` ran once.
//  3. Settle the same vote through the cancelled context and assert it ends with the same action and reason the owed vote recorded.
func TestOweEndsAtShutdownWithoutPostingAndAsSettleDoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		poster := newScriptedPoster(time.Now().Add(time.Hour), engine.TimeoutVote{Deferred: true})
		timeouts := &oweTimeouts{}
		voter := oweVoter(func(string, any) (engine.TimeoutPoster, bool) { return poster, true }, timeouts)
		wake, cancel := context.WithCancel(t.Context())

		doneCalls := oweOnce(voter, wake, user.InferenceParams{})
		cancel()
		synctest.Wait()

		if poster.calls.Load() != 0 || doneCalls.Load() != 1 {
			t.Errorf("rounds = %d, done = %d, want 0 and 1", poster.calls.Load(), doneCalls.Load())
		}
		oweEnd := timeouts.last()
		settled := newScriptedPoster(time.Now().Add(time.Hour), engine.TimeoutVote{Deferred: true})
		settling := oweVoter(func(string, any) (engine.TimeoutPoster, bool) { return settled, true }, &oweTimeouts{})
		posted, voted := settling.Settle(wake, "escrow-1", "model-a", user.InferenceParams{}, 7, false)
		if !voted || posted.Action != oweEnd.Action || posted.Reason != oweEnd.Reason {
			t.Errorf("Settle ended with %+v (voted %v), Owe with %+v, want the same action and reason", posted, voted, oweEnd)
		}
	})
}

// Test flow:
//  1. Owe a vote with no poster to resolve and another whose nonce no round can pass.
//  2. Assert `done` ran once for each before Owe returned, no round ran, and each recorded a skipped outcome.
func TestOweCallsDoneForAVoteItSkips(t *testing.T) {
	for name, poster := range map[string]engine.TimeoutPoster{"no poster": nil, "unvoteable": unvoteablePoster{newScriptedPoster(time.Now())}} {
		t.Run(name, func(t *testing.T) {
			timeouts := &oweTimeouts{}
			voter := oweVoter(func(string, any) (engine.TimeoutPoster, bool) { return poster, poster != nil }, timeouts)

			doneCalls := oweOnce(voter, t.Context(), user.InferenceParams{})

			if doneCalls.Load() != 1 || timeouts.last().Action != engine.TimeoutActionSkipped {
				t.Errorf("done = %d, last event = %+v, want 1 and a skip", doneCalls.Load(), timeouts.last())
			}
		})
	}
}
