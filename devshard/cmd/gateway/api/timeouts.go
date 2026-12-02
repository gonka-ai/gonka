package api

import (
	"context"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/timeouts"
	"devshard/gatewayprotocol/timeoutclaim"
	"devshard/host"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

// Poster resolves the vote poster for one escrow. A retired escrow still resolves: its nonces have no other path.
func (s Sessions) Poster(escrowID string, params any) (engine.TimeoutPoster, bool) {
	dispatched, isInference := params.(user.InferenceParams)
	if !isInference {
		return nil, false
	}
	session, held := s.escrows.SettlementSession(escrowID)
	if !held {
		return nil, false
	}
	votes := escrowVotes{session: session, prompt: dispatched.Prompt, startedAt: dispatched.StartedAt, escrowID: escrowID}
	if concrete, ok := s.escrows.(*registry.Registry); ok {
		votes.schedule = concrete.Schedule()
		votes.registry = concrete
	}
	return votes, true
}

type escrowVotes struct {
	session   registry.EscrowSession
	prompt    []byte
	startedAt int64
	schedule  *timeouts.Schedule
	escrowID  string
	registry  *registry.Registry
}

var _ engine.TimeoutPoster = escrowVotes{}

func (v escrowVotes) SettleTimeout(ctx context.Context, step engine.TimeoutStep) (engine.TimeoutVote, error) {
	return engine.NewSessionTimeouts(v.session.UserSession(), v.payload(step.Nonce)).SettleTimeout(ctx, step)
}

func (v escrowVotes) payload(nonce uint64) *host.InferencePayload {
	return timeoutclaim.Payload(v.session.Inference, nonce, v.prompt, v.startedAt)
}

// VoteDeadline reads the escrow's own deadline for this nonce, which is what the settle queue holds it by.
func (v escrowVotes) VoteDeadline(nonce uint64, startedAt time.Time) time.Time {
	return engine.NewSessionTimeouts(v.session.UserSession(), nil).VoteDeadline(nonce, startedAt)
}

// Voteable reads the escrow's own group, so a nonce is judged by the slots of the escrow it was spent on.
func (v escrowVotes) Voteable(nonce uint64) bool {
	return engine.NewSessionTimeouts(v.session.UserSession(), nil).Voteable(nonce)
}

// VoteKind classifies a posted vote by the record's status. A receipt does not
// make a Pending nonce an execution: that refusal is in the owed-vote book.
func (v escrowVotes) VoteKind(step engine.TimeoutStep) engine.ScheduledVote {
	if v.schedule == nil || v.registry == nil || !step.Post || step.Kind != engine.SettleByVote {
		return engine.ScheduleMiss
	}
	live := v.session.UserSession()
	if live == nil {
		return engine.ScheduleMiss
	}
	record, ok := live.StateMachine().GetInference(step.Nonce)
	if !ok {
		return engine.ScheduleMiss
	}
	switch record.Status {
	case types.StatusStarted:
		return engine.ScheduleExecution
	case types.StatusPending:
		return engine.ScheduleRefusal
	default:
		return engine.ScheduleMiss
	}
}

// ScheduleVote registers the step the record's status selects. An execution
// replaces the session's action and releases the race at its first try. A
// refusal keeps the prompt, holds across retries, and pays the book when it
// is posted or given up.
func (v escrowVotes) ScheduleVote(step engine.TimeoutStep, escrowMissing bool, tried, release, pay func()) bool {
	if v.session.UserSession() != nil && !v.Voteable(step.Nonce) {
		return false
	}
	switch v.VoteKind(step) {
	case engine.ScheduleExecution:
		return v.registerExecution(step, func() {
			call(tried)
			call(release)
		})
	case engine.ScheduleRefusal:
		return v.registerRefusal(step, escrowMissing, tried, release, pay)
	default:
		return false
	}
}

func (v escrowVotes) registerExecution(step engine.TimeoutStep, onTry func()) bool {
	live := v.session.UserSession()
	record, ok := live.StateMachine().GetInference(step.Nonce)
	if !ok {
		return false
	}
	mark, err := state.TimeoutMarkMs(&record, live.StateMachine().Config(), types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	if err != nil {
		return false
	}
	return v.schedule.Register(timeouts.Action{
		EscrowID: v.escrowOf(step),
		Nonce:    step.Nonce,
		Kind:     types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		MarkMs:   mark,
		Run:      v.registry.ExecutionRun(v.escrowOf(step), step.Nonce, nil),
		Tried:    onTry,
	})
}

func (v escrowVotes) registerRefusal(step engine.TimeoutStep, escrowMissing bool, tried, release, pay func()) bool {
	live := v.session.UserSession()
	record, ok := live.StateMachine().GetInference(step.Nonce)
	if !ok {
		return false
	}
	mark, err := state.TimeoutMarkMs(&record, live.StateMachine().Config(), types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	if err != nil {
		return false
	}
	escrowID := v.escrowOf(step)
	run := v.registry.RefusalRun(escrowID, step.Nonce, v.prompt, escrowMissing)
	return v.schedule.Register(timeouts.Action{
		EscrowID:    escrowID,
		Nonce:       step.Nonce,
		Kind:        types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		MarkMs:      mark,
		HoldRetries: true,
		Run: func(ctx context.Context) timeouts.Result {
			result := run(ctx)
			if result.Outcome == timeouts.Done && ctx.Err() == nil {
				call(pay)
			}
			return result
		},
		Tried:   tried,
		Settled: release,
	})
}

func (v escrowVotes) escrowOf(step engine.TimeoutStep) string {
	if step.Event.EscrowID != "" {
		return step.Event.EscrowID
	}
	return v.escrowID
}

func call(fn func()) {
	if fn != nil {
		fn()
	}
}
