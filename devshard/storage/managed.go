package storage

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"devshard/types"
)

const DefaultEpochRetain = 3

type EpochProvider interface {
	CurrentEpochID() uint64
}

func RetentionCutoff(currentEpoch, retain uint64) uint64 {
	if retain == 0 {
		retain = 1
	}
	if currentEpoch+1 <= retain {
		return 0
	}
	return currentEpoch + 1 - retain
}

type rangePruner interface {
	pruneBefore(cutoff uint64) error
}

// See docs/storage.md, "Retention".
type ManagedStorage struct {
	inner  Storage
	retain uint64
	epochs EpochProvider

	maxObservedEpoch atomic.Uint64

	mu         sync.RWMutex
	prunedUpTo uint64
}

func NewManagedStorage(inner Storage, retain uint64, epochs EpochProvider) *ManagedStorage {
	if retain == 0 {
		retain = 1
	}
	m := &ManagedStorage{
		inner:  inner,
		retain: retain,
		epochs: epochs,
	}
	_, hasRangePrune := inner.(rangePruner)
	slog.Info("devshard managed storage initialized", "range_prune", hasRangePrune, "retain", retain)
	return m
}

func (m *ManagedStorage) observe(epochID uint64) {
	for {
		cur := m.maxObservedEpoch.Load()
		if epochID <= cur {
			return
		}
		if m.maxObservedEpoch.CompareAndSwap(cur, epochID) {
			return
		}
	}
}

func (m *ManagedStorage) ObserveEpoch(epochID uint64) {
	m.observe(epochID)
}

func (m *ManagedStorage) CurrentEpochID() uint64 {
	if m.epochs != nil {
		m.observe(m.epochs.CurrentEpochID())
	}
	return m.maxObservedEpoch.Load()
}

func (m *ManagedStorage) PruneCutoff() uint64 {
	if m.epochs != nil {
		m.observe(m.epochs.CurrentEpochID())
	}
	return RetentionCutoff(m.maxObservedEpoch.Load(), m.retain)
}

func (m *ManagedStorage) Start() {
	m.PruneOnce(context.Background())
}

func (m *ManagedStorage) PruneOnceAsync(ctx context.Context) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("devshard epoch prune panicked", "panic", r)
			}
		}()
		m.PruneOnce(ctx)
	}()
}

func (m *ManagedStorage) PruneOnce(_ context.Context) {
	cutoff := m.PruneCutoff()
	if cutoff == 0 {
		return
	}
	maxE := m.maxObservedEpoch.Load()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.prunedUpTo >= cutoff {
		return
	}

	if rp, ok := m.inner.(rangePruner); ok {
		if err := rp.pruneBefore(cutoff); err != nil {
			slog.Warn("devshard range prune failed", "cutoff", cutoff, "error", err)
			return
		}
		m.prunedUpTo = cutoff
		slog.Info("devshard pruned epochs", "before", cutoff, "max_observed", maxE, "retain", m.retain)
		return
	}

	for e := m.prunedUpTo; e < cutoff; e++ {
		if err := m.inner.PruneEpoch(e); err != nil {
			slog.Warn("devshard prune failed", "epoch", e, "error", err)
			return
		}
		m.prunedUpTo = e + 1
		slog.Info("devshard pruned epoch", "epoch", e, "max_observed", maxE, "retain", m.retain)
	}
}

func (m *ManagedStorage) Close() error {
	return m.inner.Close()
}

func (m *ManagedStorage) Ready() bool {
	if r, ok := m.inner.(interface{ Ready() bool }); ok {
		return r.Ready()
	}
	return true
}

func (m *ManagedStorage) FatalErrors() <-chan error {
	if reporter, ok := m.inner.(interface{ FatalErrors() <-chan error }); ok {
		return reporter.FatalErrors()
	}
	return nil
}

func (m *ManagedStorage) CreateSession(params CreateSessionParams) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if params.EpochID < m.prunedUpTo {
		return fmt.Errorf("%w: epoch %d below prune cursor %d", ErrEpochPruned, params.EpochID, m.prunedUpTo)
	}
	if err := m.inner.CreateSession(params); err != nil {
		return err
	}
	m.observe(params.EpochID)
	return nil
}

func (m *ManagedStorage) MarkSettled(escrowID string) error {
	return m.inner.MarkSettled(escrowID)
}

func (m *ManagedStorage) ListActiveSessions() ([]ActiveSession, error) {
	return m.inner.ListActiveSessions()
}

func (m *ManagedStorage) AppendDiff(escrowID string, rec types.DiffRecord) error {
	return m.inner.AppendDiff(escrowID, rec)
}

func (m *ManagedStorage) AppendDiffBatch(ctx context.Context, escrowID string, recs []types.DiffRecord) error {
	return appendDiffBatchVia(ctx, m.inner, escrowID, recs)
}

func (m *ManagedStorage) GetDiffs(escrowID string, fromNonce, toNonce uint64) ([]types.DiffRecord, error) {
	return m.inner.GetDiffs(escrowID, fromNonce, toNonce)
}

func (m *ManagedStorage) GetDiffWires(escrowID string, fromNonce, toNonce uint64) ([]types.DiffWire, error) {
	return m.inner.GetDiffWires(escrowID, fromNonce, toNonce)
}

func (m *ManagedStorage) DiffSizes(escrowID string, fromNonce, toNonce uint64, limit int) ([]DiffSize, error) {
	return m.inner.DiffSizes(escrowID, fromNonce, toNonce, limit)
}

func (m *ManagedStorage) DiffStateHash(escrowID string, nonce uint64) ([]byte, bool, error) {
	return m.inner.DiffStateHash(escrowID, nonce)
}

func (m *ManagedStorage) AddSignature(escrowID string, nonce uint64, slotID uint32, sig []byte) error {
	return m.inner.AddSignature(escrowID, nonce, slotID, sig)
}

func (m *ManagedStorage) GetSignatures(escrowID string, nonce uint64) (map[uint32][]byte, error) {
	return m.inner.GetSignatures(escrowID, nonce)
}

func (m *ManagedStorage) GetSessionMeta(escrowID string) (*SessionMeta, error) {
	return m.inner.GetSessionMeta(escrowID)
}

func (m *ManagedStorage) MarkFinalized(escrowID string, nonce uint64) error {
	return m.inner.MarkFinalized(escrowID, nonce)
}

func (m *ManagedStorage) LastFinalized(escrowID string) (uint64, error) {
	return m.inner.LastFinalized(escrowID)
}

func (m *ManagedStorage) SaveSnapshot(escrowID string, nonce uint64, data []byte) error {
	return m.inner.SaveSnapshot(escrowID, nonce, data)
}

func (m *ManagedStorage) LoadSnapshot(escrowID string) (uint64, []byte, error) {
	return m.inner.LoadSnapshot(escrowID)
}

func (m *ManagedStorage) InsertSealedInference(escrowID string, row InferenceRow) error {
	return m.inner.InsertSealedInference(escrowID, row)
}

func (m *ManagedStorage) InsertSealedInferences(escrowID string, rows []InferenceRow) error {
	return m.inner.InsertSealedInferences(escrowID, rows)
}

func (m *ManagedStorage) BulkInsertSealedInferences(escrowID string, rows []InferenceRow) error {
	return m.inner.BulkInsertSealedInferences(escrowID, rows)
}

func (m *ManagedStorage) GetSealedInference(escrowID string, inferenceID uint64) (InferenceRow, bool, error) {
	return m.inner.GetSealedInference(escrowID, inferenceID)
}

func (m *ManagedStorage) DeleteSealedInferences(escrowID string) error {
	return m.inner.DeleteSealedInferences(escrowID)
}

func (m *ManagedStorage) SealedInferenceIDs(escrowID string) (map[uint64]uint64, error) {
	return m.inner.SealedInferenceIDs(escrowID)
}

func (m *ManagedStorage) ClearValidationObs(escrowID string) error {
	return m.inner.ClearValidationObs(escrowID)
}

func (m *ManagedStorage) SetValidationObsRebuildPending(escrowID string, pending bool) error {
	return m.inner.SetValidationObsRebuildPending(escrowID, pending)
}

func (m *ManagedStorage) ValidationObsRebuildPending(escrowID string) (bool, error) {
	return m.inner.ValidationObsRebuildPending(escrowID)
}

func (m *ManagedStorage) LockValidationObsRebuild(escrowID string) (func(), bool, error) {
	return m.inner.LockValidationObsRebuild(escrowID)
}

func (m *ManagedStorage) RecordValidationsAppliedOnce(escrowID string, entries []ValidationObsEntry) error {
	return m.inner.RecordValidationsAppliedOnce(escrowID, entries)
}

func (m *ManagedStorage) DrainInferenceValidationObs(escrowID string, inferenceID uint64) error {
	return m.inner.DrainInferenceValidationObs(escrowID, inferenceID)
}

func (m *ManagedStorage) DrainInferenceValidationObsBatch(escrowID string, inferenceIDs []uint64) error {
	return m.inner.DrainInferenceValidationObsBatch(escrowID, inferenceIDs)
}

func (m *ManagedStorage) GetValidationObservability(escrowID string) ([]SlotValidationObs, error) {
	return m.inner.GetValidationObservability(escrowID)
}

func (m *ManagedStorage) PutEscrowCache(info EscrowCacheInfo) error {
	m.mu.RLock()
	prunedUpTo := m.prunedUpTo
	m.mu.RUnlock()
	if info.EpochID < prunedUpTo {
		slog.Warn("devshard managed storage: escrow cache put skipped; epoch pruned",
			"escrow_id", info.EscrowID,
			"epoch_id", info.EpochID,
			"pruned_up_to", prunedUpTo)
		return nil
	}
	if err := m.inner.PutEscrowCache(info); err != nil {
		slog.Warn("devshard managed storage: escrow cache put failed",
			"escrow_id", info.EscrowID,
			"epoch_id", info.EpochID,
			"error", err)
		return nil
	}
	m.observe(info.EpochID)
	return nil
}

func (m *ManagedStorage) GetEscrowCache(escrowID string) (*EscrowCacheInfo, error) {
	return m.inner.GetEscrowCache(escrowID)
}

func (m *ManagedStorage) DeleteEscrowCache(escrowID string) error {
	if err := m.inner.DeleteEscrowCache(escrowID); err != nil {
		slog.Warn("devshard managed storage: escrow cache delete failed",
			"escrow_id", escrowID,
			"error", err)
	}
	return nil
}

func (m *ManagedStorage) PruneEpoch(epochID uint64) error {
	return m.inner.PruneEpoch(epochID)
}

func (m *ManagedStorage) Acquire(ctx context.Context, escrowID string, inferenceID, epochID uint64, owner LeaseOwner) (bool, error) {
	ls, ok := m.inner.(LeaseStore)
	if !ok {
		return false, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.Acquire(ctx, escrowID, inferenceID, epochID, owner)
}

func (m *ManagedStorage) DescribeLease(ctx context.Context, escrowID string, inferenceID, epochID uint64) (LeaseInfo, bool, error) {
	ls, ok := m.inner.(LeaseStore)
	if !ok {
		return LeaseInfo{}, false, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.DescribeLease(ctx, escrowID, inferenceID, epochID)
}

func (m *ManagedStorage) AcquireOneStale(ctx context.Context, escrowID string, owner LeaseOwner, ttl time.Duration) (uint64, uint64, error) {
	ls, ok := m.inner.(LeaseStore)
	if !ok {
		return 0, 0, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.AcquireOneStale(ctx, escrowID, owner, ttl)
}

func (m *ManagedStorage) AcquireOneStaleAmong(ctx context.Context, escrowID string, epochID uint64, inferenceIDs []uint64, owner LeaseOwner, ttl time.Duration) (uint64, uint64, error) {
	ls, ok := m.inner.(LeaseStore)
	if !ok {
		return 0, 0, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.AcquireOneStaleAmong(ctx, escrowID, epochID, inferenceIDs, owner, ttl)
}

func (m *ManagedStorage) SetResult(ctx context.Context, escrowID string, inferenceID, epochID uint64, status LeaseStatus, owner LeaseOwner) error {
	ls, ok := m.inner.(LeaseStore)
	if !ok {
		return fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.SetResult(ctx, escrowID, inferenceID, epochID, status, owner)
}

func (m *ManagedStorage) OwnsPendingLease(ctx context.Context, escrowID string, inferenceID, epochID uint64, owner LeaseOwner) (bool, error) {
	ls, ok := m.inner.(LeaseStore)
	if !ok {
		return false, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.OwnsPendingLease(ctx, escrowID, inferenceID, epochID, owner)
}

func (m *ManagedStorage) Release(ctx context.Context, escrowID string, inferenceID, epochID uint64, owner LeaseOwner) error {
	ls, ok := m.inner.(LeaseStore)
	if !ok {
		return fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.Release(ctx, escrowID, inferenceID, epochID, owner)
}

var _ Storage = (*ManagedStorage)(nil)
