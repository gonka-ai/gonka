package user

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"devshard/logging"
	"devshard/state"
	"devshard/types"
)

const (
	noGroupAdmission int64  = 0
	noUsageDiff      uint64 = 0
	noReturnOrder    uint64 = 0
)

type usageChallengeVerifier interface {
	VerifyUsageChallenge(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error)
}

type usageChallengePoll struct {
	reason             types.UsageChallengeReason
	votes              map[string]*types.UsageChallengeVote
	failures           map[string]*types.UsageChallengeRPCFailure
	cancel             context.CancelFunc
	history            *types.DevshardTx
	posting            bool
	committedViolation *types.UsageChallengeVote
	cpuClosed          bool
}

var (
	usagePollReady       = UsageChallengePollResult{Outcome: UsageChallengePollReady}
	usagePollCanceled    = UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: UsageChallengeDetailRPCCanceled}
	usagePollBusy        = UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: UsageChallengeDetailSessionBusy}
	usagePollSealed      = UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailInferenceSealed}
	usagePollClosed      = UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailChallengeClosed}
	usagePollNonceCapped = UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailNonceCapReached}
	usagePollUnfunded    = UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailInsufficientFee}
)

// UsageChallengePollStep returns the next step when the outcome is ready.
func (s *Session) UsageChallengePollStep(id uint64) (state.UsageChallengeStep, UsageChallengePollResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usageChallengePollStepLocked(id)
}

func (s *Session) usageChallengePollStepLocked(id uint64) (state.UsageChallengeStep, UsageChallengePollResult) {
	poll := s.usageChallengePolls[id]
	if poll != nil && poll.history != nil {
		return state.UsageChallengeStep{}, UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: UsageChallengeDetailMLHistoryPending}
	}
	if result := s.usageChallengeFundsLocked(); result.Outcome != UsageChallengePollReady {
		return state.UsageChallengeStep{}, result
	}
	if !s.ChainMaxKnown() {
		return state.UsageChallengeStep{}, usagePollBusy
	}
	record, live := s.sm.Inference(id)
	if !live {
		return state.UsageChallengeStep{}, usagePollSealed
	}
	var failures []*types.UsageChallengeRPCFailure
	if poll != nil {
		failures = s.usageSink().UsageFailures(record, poll.failures, noUsageVerifier, true)
	}
	step, err := s.sm.NextUsageChallengeStep(id, failures)
	switch {
	case err == nil:
		return step, usagePollReady
	case state.IsUsageChallengeFloorUnavailable(err):
		return step, UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: UsageChallengeDetailFloorUnknown}
	default:
		return step, usagePollClosed
	}
}

func (s *Session) usageChallengeSessionLocked() UsageChallengePollResult {
	switch {
	case !types.SupportsUsageChallenge(s.sm.ProtocolVersion()):
		return UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailVersionUnsupported}
	case s.sm.Phase() != types.PhaseActive:
		return UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailSessionNotActive}
	default:
		return usagePollReady
	}
}

func (s *Session) usageChallengeFundsLocked() UsageChallengePollResult {
	if result := s.usageChallengeSessionLocked(); result.Outcome != UsageChallengePollReady {
		return result
	}
	switch {
	case s.pastActiveCapLocked(s.nonce + 1):
		return usagePollNonceCapped
	case s.sm.Balance() < s.sm.Config().FeePerNonce:
		return usagePollUnfunded
	default:
		return usagePollReady
	}
}

func (s *Session) beginUsageChallengePoll(ctx context.Context, id uint64, isGroup bool) (context.Context, *usageChallengePoll, state.UsageChallengeStep, UsageChallengePollResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	poll := s.usageChallengePolls[id]
	if ctx.Err() != nil {
		return nil, nil, state.UsageChallengeStep{}, usagePollCanceled
	}
	step, result := s.usageChallengePollStepLocked(id)
	if result.Outcome != UsageChallengePollReady {
		return nil, nil, step, result
	}
	if poll == nil {
		return nil, nil, step, usagePollClosed
	}
	if poll.cancel != nil {
		return nil, nil, step, usagePollBusy
	}
	if step.Group != isGroup || !step.Due() {
		return nil, nil, step, UsageChallengePollResult{Outcome: UsageChallengePollNext, NextMarkMs: step.MarkMs}
	}
	runCtx, cancel := context.WithCancel(ctx)
	poll.cancel = cancel
	s.usageChallengeRuns.Add(1)
	return runCtx, poll, step, result
}

func (s *Session) endUsageChallengePoll(id uint64, poll *usageChallengePoll, result UsageChallengePollResult) {
	defer s.usageChallengeRuns.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usageChallengePolls[id] == poll && poll.history == nil && result.Outcome == UsageChallengePollDone {
		s.dropUsageChallengePollLocked(id, poll, result.Detail, !result.Applied)
	} else {
		poll.cancel()
	}
	poll.cancel = nil
}

type usageChallengeRPCResult struct {
	address  string
	vote     *types.UsageChallengeVote
	failure  *types.UsageChallengeRPCFailure
	returned uint64
	outcome  UsageChallengePollOutcome
}

func (s *Session) queryUsageChallenge(ctx context.Context, id uint64, poll *usageChallengePoll, hostIndex int, address string, groupReturns *atomic.Uint64) usageChallengeRPCResult {
	reply := usageChallengeRPCResult{address: address}
	isGroup := groupReturns != nil
	verifier, ok := s.clients[hostIndex].(usageChallengeVerifier)
	if !ok {
		return reply
	}
	waitCtx, cancel := context.WithTimeout(ctx, VerifierQueueWaitTimeout)
	err := s.verifierQueue.acquire(waitCtx, address)
	waitEnded := waitCtx.Err() != nil
	cancel()
	if err != nil {
		return reply
	}
	defer s.verifierQueue.release(address)
	if waitEnded {
		return reply
	}

	s.mu.Lock()
	target := s.nonce
	step, result := s.usageChallengePollStepLocked(id)
	record, live := s.sm.Inference(id)
	var failures []*types.UsageChallengeRPCFailure
	if live {
		failures = s.usageSink().UsageFailures(record, poll.failures, address, isGroup)
	}
	allowed := result.Outcome == UsageChallengePollReady && step.Group == isGroup && step.Due() &&
		(isGroup || step.Address == address) && s.sm.CanVerifyUsageChallenge(id, address, failures) == nil
	s.mu.Unlock()
	if !allowed || ctx.Err() != nil {
		reply.outcome = result.Outcome
		return reply
	}

	diffs, err := s.catchUpForSend(ctx, hostIndex, target)
	if err != nil || ctx.Err() != nil {
		return reply
	}
	for len(diffs) > 0 && diffs[len(diffs)-1].Nonce > target {
		diffs = diffs[:len(diffs)-1]
	}

	timeout := state.UsageChallengeWindow
	if !isGroup {
		timeout = state.UsageChallengeWindowRemaining(step.EndMs, step.FloorMs)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	inflight := inflightVerify{Escrow: s.escrowID, Nonce: id, Reason: string(verificationUsageChallenge), SentAt: time.Now()}
	inflight.RequestID, _ = logging.RequestID(ctx)
	s.verifierQueue.beginInflight(address, inflight)
	defer s.verifierQueue.endInflight(address, inflight)
	vote, rpcErr := verifier.VerifyUsageChallenge(callCtx, id, diffs, failures)
	if isGroup {
		reply.returned = groupReturns.Add(1)
	}
	if rpcErr != nil {
		logging.Debug("usage challenge check error",
			"subsystem", "session", "inference_id", id, "verifier", address, "error", rpcErr)
		s.forgetHostState(hostIndex, rpcErr)
	}
	switch {
	case rpcErr == nil:
		if signer, err := s.sm.VerifyUsageChallengeVote(id, vote); err == nil && signer == address {
			reply.vote = vote
		} else {
			logging.Warn("rejected unverified usage challenge vote",
				"subsystem", "session", "inference_id", id, "verifier", address, "signer", signer, "error", err)
		}
	case connect.CodeOf(rpcErr) == connect.CodeUnimplemented:
		reply.failure = s.sm.UsageChallengeFailure(address, types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED)
	case connect.CodeOf(rpcErr) == connect.CodeInvalidArgument:
		reply.failure = s.sm.UsageChallengeFailure(address, types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_INVALID_ARGUMENT)
	}
	return reply
}

// PollUsageChallengeAssigned asks one verifier in its remaining protocol window.
func (s *Session) PollUsageChallengeAssigned(ctx context.Context, id uint64) (result UsageChallengePollResult) {
	runCtx, poll, step, stop := s.beginUsageChallengePoll(ctx, id, false)
	if stop.Outcome != UsageChallengePollReady {
		return stop
	}
	defer func() { s.endUsageChallengePoll(id, poll, result) }()

	reply := usageChallengeRPCResult{address: step.Address}
	s.mu.Lock()
	reply.vote = poll.votes[step.Address]
	s.mu.Unlock()
	if reply.vote == nil {
		for i, slot := range s.group {
			if slot.ValidatorAddress == step.Address {
				attempt, cancel := context.WithTimeout(runCtx, state.UsageChallengeWindowRemaining(step.EndMs, step.FloorMs))
				defer cancel()
				reply = s.queryUsageChallenge(attempt, id, poll, i, step.Address, nil)
				break
			}
		}
	}

	diff, hostIndex, stop := s.submitAssignedUsageChallenge(runCtx, id, poll, step, reply)
	s.dispatchUsagePoll(runCtx, diff, hostIndex)
	return stop
}

func (s *Session) submitAssignedUsageChallenge(runCtx context.Context, id uint64, poll *usageChallengePoll, step state.UsageChallengeStep, reply usageChallengeRPCResult) (types.Diff, int, UsageChallengePollResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, result := s.usageChallengePollStepLocked(id)
	if result.Outcome == UsageChallengePollWait && runCtx.Err() == nil && s.usageChallengePolls[id] == poll && poll.history == nil {
		if reply.vote != nil {
			poll.votes[reply.address] = reply.vote
		}
		s.noteUsageRPCFailureLocked(id, poll, reply.failure)
	}
	if result.Outcome != UsageChallengePollReady {
		return types.Diff{}, 0, result
	}
	if runCtx.Err() != nil {
		return types.Diff{}, 0, usagePollCanceled
	}
	record, _ := s.sm.Inference(id)
	failures := s.usageSink().UsageFailures(record, poll.failures, step.Address, current.Group)
	if reply.vote == nil || s.sm.CanVerifyUsageChallenge(id, step.Address, failures) != nil {
		s.noteUsageRPCFailureLocked(id, poll, reply.failure)
		current, result = s.usageChallengePollStepLocked(id)
		if result.Outcome != UsageChallengePollReady {
			return types.Diff{}, 0, result
		}
		if current.Group || current.Address != step.Address {
			return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollNext, NextMarkMs: current.MarkMs}
		}
		if reply.outcome == UsageChallengePollWait {
			return types.Diff{}, 0, usagePollBusy
		}
		if reply.vote == nil && reply.failure == nil {
			return types.Diff{}, 0, UsageChallengePollResult{
				Outcome: UsageChallengePollRepeat, NextMarkMs: step.EndMs, AttemptFloorMs: step.FloorMs,
			}
		}
		return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollNext, NextMarkMs: step.EndMs}
	}

	poll.votes[reply.address] = reply.vote
	if current.Group {
		return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollNext, NextMarkMs: current.MarkMs}
	}
	tx := s.usageSink().UsageAnswer(id, reply.vote, failures)
	diff, hostIndex, stop := s.composeUsagePollLocked(runCtx, id, tx)
	if stop.Outcome == UsageChallengePollNext {
		current, result = s.usageChallengePollStepLocked(id)
		if result.Outcome == UsageChallengePollReady {
			stop = UsageChallengePollResult{Outcome: UsageChallengePollNext, Applied: true, NextMarkMs: current.MarkMs}
		} else {
			stop = result
			stop.Applied = true
		}
	}
	return diff, hostIndex, stop
}

func (s *Session) usageChallengeTargets(record *types.InferenceRecord, poll *usageChallengePoll) []state.UsageChallengeTarget {
	rpcYielded := make(map[string]bool)
	for _, yield := range record.UsageChallengeYields {
		if yield.RPCCode != types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNSPECIFIED {
			rpcYielded[yield.Address] = true
		}
	}
	return slices.DeleteFunc(s.sm.UsageChallengeTargets(record.ExecutorSlot), func(target state.UsageChallengeTarget) bool {
		return rpcYielded[target.Address] || poll.votes[target.Address] != nil || poll.failures[target.Address] != nil
	})
}

// PollUsageChallengeGroup asks unanswered addresses and allows a partial signed batch on the final round.
func (s *Session) PollUsageChallengeGroup(ctx context.Context, id uint64, shouldFinish bool) (result UsageChallengePollResult) {
	runCtx, poll, _, stop := s.beginUsageChallengePoll(ctx, id, true)
	if stop.Outcome != UsageChallengePollReady {
		return stop
	}
	defer func() { s.endUsageChallengePoll(id, poll, result) }()

	if !s.restoreUsageChallengeViolation(runCtx, id, poll) {
		return usagePollBusy
	}
	s.mu.Lock()
	record, live := s.sm.Inference(id)
	if !live {
		s.mu.Unlock()
		return usagePollSealed
	}
	targets := s.usageChallengeTargets(record, poll)
	s.mu.Unlock()

	shouldWait := s.collectUsageChallengeGroup(runCtx, id, poll, targets)
	// This operation alone writes the collected votes, so recheck them outside the session lock because a warm key check can consult the chain.
	var invalid []string
	for address, vote := range poll.votes {
		if runCtx.Err() != nil {
			break
		}
		if signer, err := s.sm.VerifyUsageChallengeVote(id, vote); err != nil || signer != address {
			invalid = append(invalid, address)
		}
	}
	diff, hostIndex, stop := s.submitGroupUsageChallenge(runCtx, id, poll, invalid, shouldFinish, shouldWait)
	s.dispatchUsagePoll(runCtx, diff, hostIndex)
	return stop
}

func (s *Session) submitGroupUsageChallenge(runCtx context.Context, id uint64, poll *usageChallengePoll, invalid []string, shouldFinish, shouldWait bool) (types.Diff, int, UsageChallengePollResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	step, result := s.usageChallengePollStepLocked(id)
	if result.Outcome != UsageChallengePollReady {
		return types.Diff{}, 0, result
	}
	if runCtx.Err() != nil {
		return types.Diff{}, 0, usagePollCanceled
	}
	if !step.Group || !step.Due() {
		return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollNext, NextMarkMs: step.MarkMs}
	}
	record, _ := s.sm.Inference(id)
	for _, address := range invalid {
		delete(poll.votes, address)
	}
	hasUnanswered := len(s.usageChallengeTargets(record, poll)) != 0
	if hasUnanswered && !s.sm.UsageChallengeViolationReached(poll.signedVotes()) && (!shouldFinish || len(poll.votes) == 0) {
		if shouldWait {
			return types.Diff{}, 0, usagePollBusy
		}
		return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollRepeat, Detail: UsageChallengeDetailNoSignedVotes}
	}
	if len(poll.votes) == 0 {
		return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailNoSignedVotes}
	}
	tx := s.usageSink().UsageBatch(id, record, poll.signedVotes(), poll.failures, false)
	return s.composeUsagePollLocked(runCtx, id, tx)
}

func (s *Session) collectUsageChallengeGroup(ctx context.Context, id uint64, poll *usageChallengePoll, targets []state.UsageChallengeTarget) bool {
	s.mu.Lock()
	votes := poll.signedVotes()
	reached := s.sm.UsageChallengeViolationReached(votes)
	s.mu.Unlock()
	if reached {
		return false
	}
	queries, cancel := context.WithCancel(ctx)
	defer cancel()
	type workerResult struct {
		reply      usageChallengeRPCResult
		panicValue any
	}
	results := make(chan workerResult, len(targets))
	var returned atomic.Uint64
	for _, target := range targets {
		go func() {
			var reply usageChallengeRPCResult
			defer func() { results <- workerResult{reply, recover()} }()
			reply = s.queryUsageChallenge(queries, id, poll, target.Index, target.Address, &returned)
		}()
	}

	allWaiting := len(targets) != 0
	var stoppedAt uint64
	var panicValue any
	for range targets {
		result := <-results
		if result.panicValue != nil {
			panicValue = result.panicValue
			cancel()
			continue
		}
		reply := result.reply
		allWaiting = allWaiting && reply.outcome == UsageChallengePollWait
		if ctx.Err() != nil || (stoppedAt != noReturnOrder && (reply.returned == noReturnOrder || reply.returned >= stoppedAt)) {
			continue
		}
		s.mu.Lock()
		step, ready := s.usageChallengePollStepLocked(id)
		canApply := ready.Outcome == UsageChallengePollReady && step.Group && step.Due()
		if (canApply || ready.Outcome == UsageChallengePollWait) && s.usageChallengePolls[id] == poll && poll.history == nil && ctx.Err() == nil {
			if reply.vote != nil && poll.votes[reply.address] == nil {
				poll.votes[reply.address] = reply.vote
				votes = append(votes, reply.vote)
				if stoppedAt == noReturnOrder {
					reached = s.sm.UsageChallengeViolationReached(votes)
				}
			}
			s.noteUsageRPCFailureLocked(id, poll, reply.failure)
		}
		s.mu.Unlock()
		if reached && stoppedAt == noReturnOrder {
			stoppedAt = returned.Add(1)
			cancel()
		}
	}
	if panicValue != nil {
		panic(panicValue)
	}
	return allWaiting
}

func (poll *usageChallengePoll) signedVotes() []*types.UsageChallengeVote {
	votes := make([]*types.UsageChallengeVote, 0, len(poll.votes))
	for _, vote := range poll.votes {
		votes = append(votes, vote)
	}
	return votes
}
