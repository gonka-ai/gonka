package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"common/chain"
	devshardpkg "devshard"
	"devshard/host"
	"devshard/storage"
	"devshard/types"
)

// sessionManager abstracts *HostManager for testing.
type sessionManager interface {
	ActiveEscrowIDs() []string
	hostSnapshot(escrowID string) (hostSnap, bool)
}

// staleLeaseStore abstracts storage.LeaseStore for testing.
type staleLeaseStore interface {
	AcquireOneStale(ctx context.Context, escrowId string, owner storage.LeaseOwner, ttl time.Duration) (uint64, uint64, error)
	AcquireOneStaleAmong(ctx context.Context, escrowId string, epochID uint64, inferenceIDs []uint64, owner storage.LeaseOwner, ttl time.Duration) (uint64, uint64, error)
	SetResult(ctx context.Context, escrowId string, inferenceId, epochId uint64, status storage.LeaseStatus, owner storage.LeaseOwner) error
	OwnsPendingLease(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) (bool, error)
	Release(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) error
}

// hostSnap abstracts *host.Host state reads for testing.
type hostSnap interface {
	SnapshotState() types.EscrowState
	Group() []types.SlotAssignment
}

const (
	DefaultValidationRetryInterval = 5 * time.Minute
	DefaultValidationLeaseTTL      = 32 * time.Minute
)

// ValidationRetryLoop scans for stale validation leases and re-runs validation for each
// active in-memory session. A lease is stale when status is pending/submitted and
// claimed_at < now() - leaseTTL (default 32m). FOR UPDATE SKIP LOCKED in the
// underlying query ensures concurrent instances each pick a different row.
type ValidationRetryLoop struct {
	leases   staleLeaseStore
	inner    devshardpkg.ValidationEngine // no lease wrapping: lease already held
	manager  sessionManager
	phase    *chain.Phase
	owner    storage.LeaseOwner
	leaseTTL time.Duration
	interval time.Duration
}

// NewValidationRetryLoop recovers stale Postgres validation leases for loaded
// sessions. inner must be a Validator without lease wrapping: this loop already
// holds the lease via AcquireOneStale.
func NewValidationRetryLoop(
	leases storage.LeaseStore,
	inner devshardpkg.ValidationEngine,
	manager *HostManager,
	phase *chain.Phase,
	owner storage.LeaseOwner,
) *ValidationRetryLoop {
	return &ValidationRetryLoop{
		leases:   leases,
		inner:    inner,
		manager:  manager,
		phase:    phase,
		owner:    owner,
		leaseTTL: DefaultValidationLeaseTTL,
		interval: DefaultValidationRetryInterval,
	}
}

// WithInterval overrides the default retry interval. Used in tests and config-driven tuning.
func (r *ValidationRetryLoop) WithInterval(d time.Duration) *ValidationRetryLoop {
	r.interval = d
	return r
}

// WithLeaseTTL overrides the default lease TTL. Used in tests and config-driven tuning.
func (r *ValidationRetryLoop) WithLeaseTTL(d time.Duration) *ValidationRetryLoop {
	r.leaseTTL = d
	return r
}

// retryWorkers is one more than the video checks a process runs at once: a check holds its worker for minutes, and the other one still recovers the text leases.
const retryWorkers = 2

// Run starts the retry workers. Blocks until ctx is cancelled and every worker has ended.
func (r *ValidationRetryLoop) Run(ctx context.Context) {
	var workers sync.WaitGroup
	for range retryWorkers {
		workers.Go(func() { r.retryEveryInterval(ctx) })
	}
	workers.Wait()
}

func (r *ValidationRetryLoop) retryEveryInterval(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.retryStaleValidationsOnce(ctx)
		}
	}
}

func (r *ValidationRetryLoop) retryStaleValidationsOnce(ctx context.Context) {
	for _, escrowID := range r.manager.ActiveEscrowIDs() {
		r.retryStaleValidationsForEscrow(ctx, escrowID)
	}
}

// retryStaleValidationsForEscrow claims stale validation leases for this escrow
// until AcquireOneStale returns none. A failed catch-up reclaims only leases
// for inferences the in-memory snapshot already shows as owed.
func (r *ValidationRetryLoop) retryStaleValidationsForEscrow(ctx context.Context, escrowID string) {
	caughtUp := false
	var models map[string]struct{}
	for {
		// Don't claim work this process cannot do. The snapshot can still
		// unload between this check and AcquireOneStale; retryStaleValidation
		// releases if that happens.
		snap, ok := r.manager.hostSnapshot(escrowID)
		if !ok {
			return
		}

		if !caughtUp {
			if live, ok := snap.(*host.Host); ok {
				if err := live.CatchUpFromStore(ctx); err != nil {
					// The snapshot may be behind the store. An inference we
					// cannot see would be marked skipped, and skipped is
					// terminal. Reclaim only rows the snapshot already shows
					// as owed; leave the rest pending.
					slog.Warn("devshardd: validation retry: catch-up from store failed, reclaiming owed leases only",
						"escrow", escrowID, "error", err)
					r.retryOwedStaleValidations(ctx, escrowID, live, &models)
					return
				}
			}
			caughtUp = true
		}

		if !r.validationModelsAvailable(snap, &models) {
			return
		}
		inferenceID, leaseEpochID, err := r.leases.AcquireOneStale(ctx, escrowID, r.owner, r.leaseTTL)
		if err != nil {
			slog.Warn("devshardd: validation retry: acquire stale validation failed",
				"escrow", escrowID, "error", err)
			return
		}
		if inferenceID == 0 {
			return // no more stale leases for this escrow
		}
		r.handleStaleClaim(ctx, escrowID, inferenceID, leaseEpochID)
	}
}

// retryOwedStaleValidations reclaims stale leases for inferences this host
// owes a validation for in memory: finished and sampled, or challenged. The set
// is read once per tick. A claimed row is no longer stale, so it is not picked
// again; inferences that become owed later wait for the next tick.
func (r *ValidationRetryLoop) retryOwedStaleValidations(ctx context.Context, escrowID string, live *host.Host, models *map[string]struct{}) {
	ids := live.OwedValidationIDs()
	if len(ids) == 0 {
		return
	}
	epochID := live.EpochID()
	for {
		snap, ok := r.manager.hostSnapshot(escrowID)
		if !ok {
			return
		}
		if !r.validationModelsAvailable(snap, models) {
			return
		}
		inferenceID, leaseEpochID, err := r.leases.AcquireOneStaleAmong(ctx, escrowID, epochID, ids, r.owner, r.leaseTTL)
		if err != nil {
			slog.Warn("devshardd: validation retry: acquire owed stale validation failed",
				"escrow", escrowID, "error", err)
			return
		}
		if inferenceID == 0 {
			return
		}
		r.handleStaleClaim(ctx, escrowID, inferenceID, leaseEpochID)
	}
}

func (r *ValidationRetryLoop) handleStaleClaim(ctx context.Context, escrowID string, inferenceID, leaseEpochID uint64) {
	// Sessions are epoch-bounded: validation is no longer useful once the
	// chain advances beyond the inference epoch. Rows may be retained longer
	// for history and cleanup, but retry should stop after epoch+1: the
	// phase reaches epoch+1 at poc_start, while escrows of the lease epoch
	// still serve until set_new_validators.
	if r.phase != nil && r.phase.EpochID() > leaseEpochID+1 {
		slog.Info("devshardd: validation retry: epoch stale, skipping validation",
			"escrow", escrowID, "inference", inferenceID,
			"lease_epoch", leaseEpochID, "current_epoch", r.phase.EpochID())
		r.markLeaseResult(ctx, escrowID, inferenceID, leaseEpochID, storage.LeaseStatusSkipped)
		return
	}

	if err := r.retryStaleValidation(ctx, escrowID, inferenceID, leaseEpochID); err != nil {
		if errors.Is(err, devshardpkg.ErrValidationDeferred) {
			// The claim is no longer stale, even if release failed. Keep looking
			// for other models; the availability check stops us once all are empty.
			return
		}
		slog.Warn("devshardd: validation retry: validation failed",
			"escrow", escrowID, "inference", inferenceID, "error", err)
	}
}

// validationModelsAvailable reports whether this process can validate at least
// one model present in the snapshot. Engines without a credit gate are always
// available. models caches the snapshot's model set for the rest of the tick.
func (r *ValidationRetryLoop) validationModelsAvailable(snap hostSnap, models *map[string]struct{}) bool {
	gate, gated := r.inner.(devshardpkg.ValidationAvailability)
	if !gated {
		return true
	}
	if *models == nil {
		built := make(map[string]struct{})
		for _, rec := range snap.SnapshotState().Inferences {
			if rec == nil {
				continue
			}
			built[rec.Model] = struct{}{}
		}
		*models = built
	}
	for model := range *models {
		if gate.CanValidate(model) {
			return true
		}
	}
	return false
}

func (r *ValidationRetryLoop) markLeaseResult(ctx context.Context, escrowID string, inferenceID, epochID uint64, status storage.LeaseStatus) {
	if err := r.leases.SetResult(ctx, escrowID, inferenceID, epochID, status, r.owner); err != nil {
		if errors.Is(err, storage.ErrLeaseNotOwned) {
			slog.Info("devshardd: validation retry: mark result skipped; lease not owned",
				"escrow", escrowID, "inference", inferenceID, "status", status)
			return
		}
		slog.Warn("devshardd: validation retry: mark result failed",
			"escrow", escrowID, "inference", inferenceID, "status", status, "error", err)
	}
}

func (r *ValidationRetryLoop) releaseOwnedLease(ctx context.Context, escrowID string, inferenceID, epochID uint64) {
	if err := r.leases.Release(ctx, escrowID, inferenceID, epochID, r.owner); err != nil {
		slog.Warn("devshardd: validation retry: release lease failed",
			"escrow", escrowID, "inference", inferenceID, "error", err)
	}
}

// retryStaleValidation reconstructs a ValidateRequest from in-memory session state, runs
// validation via the inner engine, submits the result to the host's mempool,
// and marks the lease submitted. Stale submitted leases remain retryable because
// the mempool tx is not durable until it is applied as a diff. Challenged
// inferences are released so the hot path can publish MsgValidationVote.
func (r *ValidationRetryLoop) retryStaleValidation(ctx context.Context, escrowID string, inferenceID, epochID uint64) error {
	acquiredAt := time.Now()
	h, ok := r.manager.hostSnapshot(escrowID)
	if !ok {
		r.releaseOwnedLease(ctx, escrowID, inferenceID, epochID)
		if ctx.Err() != nil {
			return fmt.Errorf("session %s not loaded: %w", escrowID, ctx.Err())
		}
		return fmt.Errorf("session %s not loaded", escrowID)
	}

	req, status, found := lookupValidateTarget(h, escrowID, inferenceID, epochID)
	if !found || (status != types.StatusFinished && status != types.StatusChallenged) {
		slog.Warn("devshardd: validation retry: inference not in finished or challenged state, skipping",
			"escrow", escrowID, "inference", inferenceID, "found", found, "status", status)
		r.markLeaseResult(ctx, escrowID, inferenceID, epochID, storage.LeaseStatusSkipped)
		return nil
	}
	if status == types.StatusChallenged {
		slog.Info("devshardd: validation retry: challenged inference, releasing lease for hot path",
			"escrow", escrowID, "inference", inferenceID)
		r.releaseOwnedLease(ctx, escrowID, inferenceID, epochID)
		return nil
	}

	liveHost, isLiveHost := h.(*host.Host)
	if isLiveHost {
		if validationAlreadyAppliedByHost(liveHost, inferenceID) {
			slog.Info("devshardd: validation retry: validation already applied, skipping",
				"escrow", escrowID, "inference", inferenceID)
			r.markLeaseResult(ctx, escrowID, inferenceID, epochID, storage.LeaseStatusSkipped)
			return nil
		}
		if validationAlreadyInMempool(liveHost, inferenceID) {
			slog.Info("devshardd: validation retry: validation already in mempool",
				"escrow", escrowID, "inference", inferenceID)
			r.markLeaseResult(ctx, escrowID, inferenceID, epochID, storage.LeaseStatusSubmitted)
			return nil
		}
	}

	result, err := r.inner.Validate(ctx, req)
	if err != nil {
		r.releaseOwnedLease(ctx, escrowID, inferenceID, epochID)
		return fmt.Errorf("validate: %w", err)
	}

	if time.Since(acquiredAt) > r.leaseTTL {
		slog.Info("devshardd: validation retry: lease TTL exceeded after validate; releasing",
			"escrow", escrowID, "inference", inferenceID, "lease_ttl", r.leaseTTL)
		r.releaseOwnedLease(ctx, escrowID, inferenceID, epochID)
		return nil
	}
	owned, err := r.leases.OwnsPendingLease(ctx, escrowID, inferenceID, epochID, r.owner)
	if err != nil {
		r.releaseOwnedLease(ctx, escrowID, inferenceID, epochID)
		return fmt.Errorf("owns pending lease: %w", err)
	}
	if !owned {
		slog.Info("devshardd: validation retry: lease no longer owned after validate; abandon submit",
			"escrow", escrowID, "inference", inferenceID)
		return nil
	}

	if !isLiveHost {
		r.releaseOwnedLease(ctx, escrowID, inferenceID, epochID)
		return fmt.Errorf("submit to mempool: host snapshot is not *host.Host")
	}
	if err := submitValidationToMempool(liveHost, req.InferenceID, result.Valid); err != nil {
		r.releaseOwnedLease(ctx, escrowID, inferenceID, epochID)
		return fmt.Errorf("submit to mempool: %w", err)
	}

	r.markLeaseResult(ctx, escrowID, inferenceID, epochID, storage.LeaseStatusSubmitted)
	slog.Info("devshardd: validation retry: validation submitted",
		"escrow", escrowID, "inference", inferenceID, "valid", result.Valid)
	return nil
}

func validationAlreadyAppliedByHost(h *host.Host, inferenceID uint64) bool {
	st := h.SnapshotState()
	rec, ok := st.Inferences[inferenceID]
	if !ok {
		return false
	}
	for slot := range h.SlotIDs() {
		if rec.ValidatedBy.IsSet(slot) {
			return true
		}
	}
	return false
}

func validationAlreadyInMempool(h *host.Host, inferenceID uint64) bool {
	for _, tx := range h.MempoolTxs() {
		if v := tx.GetValidation(); v != nil && v.InferenceId == inferenceID {
			if h.SlotIDs()[v.ValidatorSlot] {
				return true
			}
		}
		if v := tx.GetValidationVote(); v != nil && v.InferenceId == inferenceID {
			if h.SlotIDs()[v.VoterSlot] {
				return true
			}
		}
	}
	return false
}

// lookupValidateTarget reconstructs a ValidateRequest from the host's current
// in-memory state snapshot. found is false when the inference is absent.
func lookupValidateTarget(h hostSnap, escrowID string, inferenceID, epochID uint64) (devshardpkg.ValidateRequest, types.InferenceStatus, bool) {
	st := h.SnapshotState()
	rec, ok := st.Inferences[inferenceID]
	if !ok {
		return devshardpkg.ValidateRequest{}, 0, false
	}

	slotToAddr := make(map[uint32]string, len(h.Group()))
	for _, s := range h.Group() {
		slotToAddr[s.SlotID] = s.ValidatorAddress
	}

	return devshardpkg.ValidateRequest{
		InferenceID:     inferenceID,
		Model:           rec.Model,
		PromptHash:      rec.PromptHash,
		ResponseHash:    rec.ResponseHash,
		ServedHash:      rec.ServedHash,
		InputTokens:     rec.InputTokens,
		OutputTokens:    rec.OutputTokens,
		EscrowID:        escrowID,
		EpochID:         epochID,
		ExecutorAddress: slotToAddr[rec.ExecutorSlot],
	}, rec.Status, true
}

// submitValidationToMempool signs and inserts a MsgValidation into the host's
// in-memory mempool using exported APIs only (no modification to host.go).
// The tx is delivered to the client in the next HostResponse.Mempool.
func submitValidationToMempool(h *host.Host, inferenceID uint64, valid bool) error {
	msg := &types.MsgValidation{
		InferenceId:   inferenceID,
		ValidatorSlot: h.PrimarySlot(),
		Valid:         valid,
		EscrowId:      h.EscrowID(),
	}
	data, err := types.CanonicalSignedBytes(msg)
	if err != nil {
		return fmt.Errorf("marshal MsgValidation: %w", err)
	}
	sig, err := h.Signer().Sign(data)
	if err != nil {
		return fmt.Errorf("sign MsgValidation: %w", err)
	}
	msg.ProposerSig = sig

	h.HostMempool().Add(host.MempoolEntry{
		Tx:         &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}},
		ProposedAt: h.LatestNonce(),
	})
	return nil
}
