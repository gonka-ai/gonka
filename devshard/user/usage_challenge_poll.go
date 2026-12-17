package user

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"devshard/logging"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

type usageChallengeVerifier interface {
	VerifyUsageChallenge(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error)
}

// usageChallengePoll is protected by Session.mu. Only one operation may
// collect answers for a nonce, including while its previous diff is sent.
type usageChallengePoll struct {
	reason                 types.UsageChallengeReason
	votes                  map[string]*types.UsageChallengeVote
	failures               map[string]*types.UsageChallengeRPCFailure
	cancel                 context.CancelFunc
	history                *types.DevshardTx
	posting                bool
	assignedViolationKnown bool
	cpuClosed              bool
}

// Results several steps of a poll can reach. Whether the reason waits or ends the poll is decided here once.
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

// usageChallengePollStepLocked decides where an obstacle is met whether the poll waits for it or ends.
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
	rec, live := s.sm.Inference(id)
	if !live {
		return state.UsageChallengeStep{}, usagePollSealed
	}
	var failures []*types.UsageChallengeRPCFailure
	if poll != nil {
		failures = poll.rpcFailures(rec, "", true)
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

// usageChallengeSessionLocked reports whether the session admits disputes at all, whatever it can pay for now.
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

func (s *Session) beginUsageChallengePoll(ctx context.Context, id uint64, group bool) (context.Context, *usageChallengePoll, state.UsageChallengeStep, UsageChallengePollResult) {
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
	if step.Group != group || !step.Due() {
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

// queryUsageChallenge uses the same slot limit and chunked diff delivery as
// the other verifier calls. Recheck admission after catch-up, since a commit
// can advance the floor or close the dispute while the verifier is queued.
func (s *Session) queryUsageChallenge(ctx context.Context, id uint64, poll *usageChallengePoll, hostIdx int, address string, groupReturns *atomic.Uint64) usageChallengeRPCResult {
	reply := usageChallengeRPCResult{address: address}
	group := groupReturns != nil
	verifier, ok := s.clients[hostIdx].(usageChallengeVerifier)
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

	for ctx.Err() == nil {
		s.mu.Lock()
		target := s.nonce
		s.mu.Unlock()
		diffs, err := s.catchUpForSend(ctx, hostIdx, target)
		if err != nil {
			return reply
		}

		s.mu.Lock()
		if s.nonce != target {
			s.mu.Unlock()
			continue
		}
		step, result := s.usageChallengePollStepLocked(id)
		rec, live := s.sm.Inference(id)
		var failures []*types.UsageChallengeRPCFailure
		if live {
			failures = poll.rpcFailures(rec, address, group)
		}
		allowed := result.Outcome == UsageChallengePollReady && step.Group == group && step.Due() &&
			(group || step.Address == address) && s.sm.CanVerifyUsageChallenge(id, address, failures) == nil
		s.mu.Unlock()
		if !allowed || ctx.Err() != nil {
			reply.outcome = result.Outcome
			return reply
		}

		timeout := state.UsageChallengeWindow
		if !group {
			timeout = state.UsageChallengeWindowRemaining(step.EndMs, step.FloorMs)
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		inflight := inflightVerify{Escrow: s.escrowID, Nonce: id, Reason: "usage_challenge", SentAt: time.Now()}
		inflight.RequestID, _ = logging.RequestID(ctx)
		s.verifierQueue.beginInflight(address, inflight)
		defer s.verifierQueue.endInflight(address, inflight)
		vote, rpcErr := verifier.VerifyUsageChallenge(callCtx, id, diffs, failures)
		if group {
			reply.returned = groupReturns.Add(1)
		}
		if rpcErr != nil {
			logging.Debug("usage challenge check error",
				"subsystem", "session", "inference_id", id, "verifier", address, "error", rpcErr)
			s.forgetHostState(hostIdx, rpcErr)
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
	return reply
}

func (poll *usageChallengePoll) rpcFailures(rec *types.InferenceRecord, address string, group bool) []*types.UsageChallengeRPCFailure {
	failures := make([]*types.UsageChallengeRPCFailure, 0, len(poll.failures))
	// Individual requests carry only preceding failures. Keep queue order
	// even when later attempts learned a terminal failure at the same floor.
	for _, queued := range rec.UsageChallengeQueue {
		if !group && queued == address {
			break
		}
		if failure := poll.failures[queued]; failure != nil && queued != address {
			failures = append(failures, failure)
		}
	}
	if group {
		var outsideQueue []string
		for failed := range poll.failures {
			if failed != address && !slices.Contains(rec.UsageChallengeQueue, failed) {
				outsideQueue = append(outsideQueue, failed)
			}
		}
		slices.Sort(outsideQueue)
		for _, failed := range outsideQueue {
			failures = append(failures, poll.failures[failed])
		}
	}
	return failures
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

	diff, hostIdx, stop := s.submitAssignedUsageChallenge(runCtx, id, poll, step, reply)
	s.dispatchUsagePoll(runCtx, diff, hostIdx)
	return stop
}

func (s *Session) submitAssignedUsageChallenge(runCtx context.Context, id uint64, poll *usageChallengePoll, step state.UsageChallengeStep, reply usageChallengeRPCResult) (types.Diff, int, UsageChallengePollResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, result := s.usageChallengePollStepLocked(id)
	if result.Outcome != UsageChallengePollReady {
		return types.Diff{}, 0, result
	}
	if runCtx.Err() != nil {
		return types.Diff{}, 0, usagePollCanceled
	}
	rec, _ := s.sm.Inference(id)
	failures := poll.rpcFailures(rec, step.Address, current.Group)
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
	tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
		InferenceId: id, Vote: reply.vote, RpcFailures: failures,
	}}}
	diff, hostIdx, stop := s.composeUsagePollLocked(runCtx, id, tx)
	if stop.Outcome == UsageChallengePollNext {
		current, result = s.usageChallengePollStepLocked(id)
		if result.Outcome == UsageChallengePollReady {
			stop = UsageChallengePollResult{Outcome: UsageChallengePollNext, Applied: true, NextMarkMs: current.MarkMs}
		} else {
			stop = result
			stop.Applied = true
		}
	}
	return diff, hostIdx, stop
}

func (s *Session) usageChallengeTargets(rec *types.InferenceRecord, poll *usageChallengePoll) []state.UsageChallengeTarget {
	rpcYielded := make(map[string]bool)
	for _, yield := range rec.UsageChallengeYields {
		if yield.RPCCode != 0 {
			rpcYielded[yield.Address] = true
		}
	}
	return slices.DeleteFunc(s.sm.UsageChallengeTargets(rec.ExecutorSlot), func(target state.UsageChallengeTarget) bool {
		return rpcYielded[target.Address] || poll.votes[target.Address] != nil || poll.failures[target.Address] != nil
	})
}

// PollUsageChallengeGroup asks the still-unanswered addresses in one round.
// finish allows a partial signed batch to close a dispute for finalization or
// after the last round. Empty rounds never produce a transaction.
func (s *Session) PollUsageChallengeGroup(ctx context.Context, id uint64, finish bool) (result UsageChallengePollResult) {
	runCtx, poll, _, stop := s.beginUsageChallengePoll(ctx, id, true)
	if stop.Outcome != UsageChallengePollReady {
		return stop
	}
	defer func() { s.endUsageChallengePoll(id, poll, result) }()

	if !s.restoreUsageChallengeViolation(runCtx, id, poll) {
		return usagePollBusy
	}
	s.mu.Lock()
	rec, live := s.sm.Inference(id)
	if !live {
		s.mu.Unlock()
		return usagePollSealed
	}
	targets := s.usageChallengeTargets(rec, poll)
	s.mu.Unlock()

	wait := s.collectUsageChallengeGroup(runCtx, id, poll, targets)
	// Only this operation writes the collected votes. Verify again outside
	// the session lock because a warm key check can consult the chain.
	var invalid []string
	for address, vote := range poll.votes {
		if runCtx.Err() != nil {
			break
		}
		if signer, err := s.sm.VerifyUsageChallengeVote(id, vote); err != nil || signer != address {
			invalid = append(invalid, address)
		}
	}
	diff, hostIdx, stop := s.submitGroupUsageChallenge(runCtx, id, poll, invalid, finish, wait)
	s.dispatchUsagePoll(runCtx, diff, hostIdx)
	return stop
}

func (s *Session) submitGroupUsageChallenge(runCtx context.Context, id uint64, poll *usageChallengePoll, invalid []string, finish, wait bool) (types.Diff, int, UsageChallengePollResult) {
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
	rec, _ := s.sm.Inference(id)
	for _, address := range invalid {
		delete(poll.votes, address)
	}
	unanswered := len(s.usageChallengeTargets(rec, poll)) != 0
	if unanswered && !s.sm.UsageChallengeViolationReached(poll.signedVotes()) && (!finish || len(poll.votes) == 0) {
		if wait {
			return types.Diff{}, 0, usagePollBusy
		}
		return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollRepeat, Detail: UsageChallengeDetailNoSignedVotes}
	}
	if len(poll.votes) == 0 {
		return types.Diff{}, 0, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailNoSignedVotes}
	}
	tx := poll.batch(id, rec, false)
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
		if ctx.Err() != nil || (stoppedAt != 0 && (reply.returned == 0 || reply.returned >= stoppedAt)) {
			continue
		}
		s.mu.Lock()
		step, ready := s.usageChallengePollStepLocked(id)
		if ready.Outcome == UsageChallengePollReady && step.Group && step.Due() && s.usageChallengePolls[id] == poll {
			if reply.vote != nil && poll.votes[reply.address] == nil {
				poll.votes[reply.address] = reply.vote
				votes = append(votes, reply.vote)
				if stoppedAt == 0 {
					reached = s.sm.UsageChallengeViolationReached(votes)
				}
			}
			s.noteUsageRPCFailureLocked(id, poll, reply.failure)
		}
		s.mu.Unlock()
		if reached && stoppedAt == 0 {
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

func (poll *usageChallengePoll) batch(id uint64, rec *types.InferenceRecord, history bool) *types.DevshardTx {
	votes := poll.signedVotes()
	slices.SortFunc(votes, func(a, b *types.UsageChallengeVote) int {
		return int(a.VoterSlot) - int(b.VoterSlot)
	})
	return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{
		InferenceId: id, Votes: votes, RpcFailures: poll.rpcFailures(rec, "", true), ClosedByMl: history,
	}}}
}

// State records when a violation opened the group, while the applied diff
// holds its signature. Recover that response before computing group weight.
func (s *Session) restoreUsageChallengeViolation(ctx context.Context, id uint64, poll *usageChallengePoll) bool {
	s.mu.Lock()
	rec, live := s.sm.Inference(id)
	if !live || poll.assignedViolationKnown || rec.UsageChallengeGroupAdmittedAtMs == 0 {
		s.mu.Unlock()
		return live
	}
	first := s.firstRetainedNonceLocked()
	retained := s.appendRetainedLocked(nil, id+1, s.nonce)
	store := s.store
	s.mu.Unlock()

	var vote *types.UsageChallengeVote
	find := func(diff types.Diff) bool {
		for _, tx := range diff.Txs {
			msg := tx.GetUsageChallengeVote()
			if msg.GetInferenceId() == id && state.UsageChallengeAnswerOpensGroup(msg.GetVote().GetOutcome()) {
				vote = msg.Vote
				return true
			}
		}
		return false
	}
	for _, diff := range retained {
		if find(diff) {
			break
		}
	}
	if vote == nil && store != nil && id+1 < first {
		found := errors.New("assigned usage challenge violation found")
		err := storage.ReadDiffPages(store, s.escrowID, id+1, first-1, func(page []types.DiffRecord) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, row := range page {
				if find(row.Diff) {
					return found
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, found) {
			logging.Warn("could not restore assigned usage challenge vote", "escrow", s.escrowID, "nonce", id, "error", err)
			return false
		}
	}
	if vote == nil {
		return false
	}
	address, err := s.sm.VerifyUsageChallengeVote(id, vote)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, result := s.usageChallengePollStepLocked(id); result.Outcome != UsageChallengePollReady || s.usageChallengePolls[id] != poll || ctx.Err() != nil {
		return false
	}
	poll.votes[address] = vote
	poll.assignedViolationKnown = true
	return true
}
