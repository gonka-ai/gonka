package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

const usageChallengeReplyReserve = 10 * time.Second // Signing, persistence, and delivery.

type usageChallengeJob struct {
	done chan struct{}
	data []byte
	err  error
}

type usageChallengeChecks struct {
	mu      sync.Mutex
	jobs    map[uint64]*usageChallengeJob
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
	workers sync.WaitGroup
}

func (c *usageChallengeChecks) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.cancel != nil {
		c.cancel()
	}
}

func (c *usageChallengeChecks) jobFor(id uint64, deadline time.Time, holds *answerHolds, run func(context.Context) ([]byte, error)) (*usageChallengeJob, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, false, context.Canceled
	}
	if job := c.jobs[id]; job != nil {
		return job, true, nil
	}
	release, err := holds.tryHoldUsageChallenge()
	if err != nil {
		return nil, false, err
	}
	if c.ctx == nil {
		c.ctx, c.cancel = context.WithCancel(context.Background())
		c.jobs = make(map[uint64]*usageChallengeJob)
	}
	job := &usageChallengeJob{done: make(chan struct{})}
	c.jobs[id] = job
	ctx, cancel := context.WithDeadline(c.ctx, deadline)
	c.workers.Add(1)
	go func() {
		defer c.workers.Done()
		defer cancel()
		job.data, job.err = run(ctx)
		c.mu.Lock()
		release()
		delete(c.jobs, id)
		close(job.done)
		c.mu.Unlock()
	}()
	return job, false, nil
}

// VerifyUsageChallenge returns this host's signed CPU vote and lets each caller stop waiting independently.
// See devshard/docs/inference-lifecycle.md.
func (h *Host) VerifyUsageChallenge(ctx context.Context, inferenceID uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	if !h.completionRequestsEnabled() {
		return nil, devshard.ErrRequestsDisabled
	}
	deadline := h.VerifierNow().Add(state.UsageChallengeWindow)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store, ok := storage.AsUsageChallengeVoteStore(h.store)
	if !ok {
		return nil, errors.New("usage challenge vote storage is unavailable")
	}
	for {
		job, joined, err := h.usageChecks.jobFor(inferenceID, deadline, &h.answerHolds, func(checkCtx context.Context) ([]byte, error) {
			return h.runUsageChallengeJob(checkCtx, store, inferenceID, diffs, failures)
		})
		if err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-job.done:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if job.err != nil {
				if joined && (errors.Is(job.err, ErrUsageChallengeCatchUp) || errors.Is(job.err, ErrUsageChallengeInvalidFailures) || errors.Is(job.err, ErrUsageChallengeNotAdmitted)) {
					continue
				}
				return nil, job.err
			}
			if len(job.data) == 0 {
				return nil, errors.New("empty stored usage challenge vote")
			}
			vote := new(types.UsageChallengeVote)
			if err := proto.Unmarshal(job.data, vote); err != nil {
				return nil, fmt.Errorf("decode stored usage challenge vote: %w", err)
			}
			address, err := h.sm.VerifyStoredUsageChallengeVote(inferenceID, vote)
			if err != nil {
				return nil, fmt.Errorf("verify stored usage challenge vote: %w", err)
			}
			if address != h.slotToAddr[h.PrimarySlot()] {
				return nil, fmt.Errorf("%w: stored usage challenge vote from %s", types.ErrInvalidVoteSig, address)
			}
			return vote, nil
		}
	}
}

func (h *Host) usageChallengeEngine() devshard.UsageChallengeEngine {
	if engine, ok := h.validator.(devshard.UsageChallengeEngine); ok {
		return engine
	}
	if provider, ok := h.validator.(devshard.UsageChallengeEngineProvider); ok {
		return provider.UsageChallengeEngine()
	}
	return nil
}

func (h *Host) usageChallengeRequest(id uint64, slot uint32, failures []*types.UsageChallengeRPCFailure) (devshard.ValidateRequest, func(*types.UsageChallengeVote) (string, error), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.sm.CanVerifyUsageChallenge(id, h.slotToAddr[slot], failures); err != nil {
		switch {
		case errors.Is(err, state.ErrUsageChallengeRPCFailure):
			return devshard.ValidateRequest{}, nil, fmt.Errorf("%w: %w", ErrUsageChallengeInvalidFailures, err)
		case state.IsUsageChallengeFloorUnavailable(err):
			return devshard.ValidateRequest{}, nil, fmt.Errorf("%w: %w", ErrUsageChallengeCatchUp, err)
		default:
			return devshard.ValidateRequest{}, nil, fmt.Errorf("%w: %w", ErrUsageChallengeNotAdmitted, err)
		}
	}
	rec, ok := h.sm.GetInference(id)
	if !ok {
		return devshard.ValidateRequest{}, nil, types.ErrInferenceNotFound
	}
	verify, err := h.sm.UsageChallengeVoteVerifier(id)
	if err != nil {
		return devshard.ValidateRequest{}, nil, err
	}
	return devshard.ValidateRequest{
		InferenceID:     id,
		Model:           rec.Model,
		PromptHash:      bytes.Clone(rec.PromptHash),
		ResponseHash:    bytes.Clone(rec.ResponseHash),
		ServedHash:      bytes.Clone(rec.ServedHash),
		InputTokens:     rec.InputTokens,
		OutputTokens:    rec.OutputTokens,
		EscrowID:        h.escrowID,
		EpochID:         h.epochID,
		ExecutorAddress: h.slotToAddr[rec.ExecutorSlot],
	}, verify, nil
}

func (h *Host) runUsageChallengeJob(ctx context.Context, store storage.UsageChallengeVoteStore, id uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := store.BindUsageChallengeParticipant(ctx, h.escrowID, h.slotToAddr[h.PrimarySlot()]); err != nil {
		return nil, fmt.Errorf("bind usage challenge participant: %w", err)
	}
	if kept, err := store.LoadUsageChallengeVote(ctx, h.escrowID, id); err != nil || kept != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, fmt.Errorf("load usage challenge vote: %w", err)
		}
		return kept, nil
	}
	if len(diffs) > 0 {
		h.mu.Lock()
		_, err := h.applyDiffsLocked(ctx, diffs)
		h.mu.Unlock()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %w", ErrUsageChallengeCatchUp, err)
		}
	}
	engine := h.usageChallengeEngine()
	if engine == nil {
		return nil, ErrUsageChallengeUnsupported
	}
	slot := h.PrimarySlot()
	req, verify, err := h.usageChallengeRequest(id, slot, failures)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	cutoff := deadline.Add(-usageChallengeReplyReserve)
	verdict, err := h.checkUsageChallenge(ctx, engine, req, cutoff)
	if err != nil {
		return nil, err
	}
	vote, err := h.signUsageChallengeVote(ctx, req, slot, verdict)
	if err != nil {
		return nil, err
	}
	if _, err := verify(vote); err != nil {
		return nil, fmt.Errorf("verify local usage challenge vote: %w", err)
	}
	data, err := proto.Marshal(vote)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stored, err := store.StoreUsageChallengeVote(ctx, h.escrowID, id, h.epochID, data)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("store usage challenge vote: %w", err)
	}
	return stored, nil
}

func (h *Host) checkUsageChallenge(ctx context.Context, engine devshard.UsageChallengeEngine, req devshard.ValidateRequest, cutoff time.Time) (devshard.UsageChallengeResult, error) {
	checkCtx, cancel := context.WithDeadline(ctx, cutoff)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return devshard.UsageChallengeResult{}, err
	}
	verifierFailure := devshard.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
		Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH,
	}
	cutoffResult := verifierFailure
	// A busy ML node must not send the verifier back to an executor that already answered.
	req.Verified = new(devshard.VerifiedPayloads)
	for checkCtx.Err() == nil && h.VerifierNow().Before(cutoff) {
		result, err := engine.CheckUsageChallenge(checkCtx, req)
		if ctx.Err() != nil {
			return devshard.UsageChallengeResult{}, ctx.Err()
		}
		// A verdict reached at the cutoff still has the reply reserve.
		if err == nil {
			return result, nil
		}
		var retryError *devshard.UsageChallengeRetryError
		switch {
		case errors.As(err, &retryError):
			if retryError.CutoffResult.Outcome != types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_UNSPECIFIED {
				cutoffResult = retryError.CutoffResult
			}
		case result.Outcome == verifierFailure.Outcome && result.Reason != types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_UNSPECIFIED:
			cutoffResult = verifierFailure
			cutoffResult.Reason = result.Reason
		case errors.Is(err, context.DeadlineExceeded) && cutoffResult.Outcome == verifierFailure.Outcome &&
			cutoffResult.Reason != types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED:
			// Preserve an established verifier reason if the next check simply reaches its deadline.
		default:
			cutoffResult = verifierFailure
		}
		remaining := cutoff.Sub(h.VerifierNow())
		if remaining <= 0 || checkCtx.Err() != nil {
			break
		}
		pause := min(validationCooldown, remaining)
		if waitAnswer(checkCtx, h, pause, nil) != errAnswerTimer || checkCtx.Err() != nil || !h.VerifierNow().Before(cutoff) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return devshard.UsageChallengeResult{}, err
	}
	return cutoffResult, nil
}

func (h *Host) signUsageChallengeVote(ctx context.Context, req devshard.ValidateRequest, slot uint32, result devshard.UsageChallengeResult) (*types.UsageChallengeVote, error) {
	vote := &types.UsageChallengeVote{
		Method:    types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU,
		Outcome:   result.Outcome,
		Fault:     result.Fault,
		Deviation: result.Deviation,
		Reason:    result.Reason,
		VoterSlot: slot,
	}
	preimage, err := types.UsageChallengeVotePreimage(req.EscrowID, req.InferenceID, req.ResponseHash, vote)
	if err != nil {
		return nil, fmt.Errorf("encode usage challenge vote: %w", err)
	}
	h.usageChecks.mu.Lock()
	defer h.usageChecks.mu.Unlock()
	if h.usageChecks.closed {
		return nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	vote.Signature, err = h.signer.Sign(preimage)
	if err != nil {
		return nil, fmt.Errorf("sign usage challenge vote: %w", err)
	}
	return vote, nil
}
