package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"devshard/logging"
	"devshard/observability"
	"devshard/storage"
	"devshard/types"
)

var errStopAfterDiffPage = errors.New("stop after diff page")

var ErrReconcileGap = errors.New("cannot reconcile nonce gap from store")

func (h *Host) applyAndPersistReconciling(ctx context.Context, diff types.Diff) error {
	_, err := h.applyDiffsLocked(ctx, []types.Diff{diff})
	return err
}

func (h *Host) CatchUpFromStore(ctx context.Context) error {
	if h == nil || h.store == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	meta, err := h.store.GetSessionMeta(h.escrowID)
	if err != nil {
		return err
	}
	defer h.reloadOwnFinishes()
	h.mu.Lock()
	defer h.mu.Unlock()
	current := h.sm.LatestNonce()
	if meta.LatestNonce <= current {
		return nil
	}
	return h.applyDurablePagesLocked(ctx, current+1, meta.LatestNonce, "catch-up", "reconcile_catch_up", 0)
}

// See docs/host-diff-writer.md, "Gaps and stale replicas".
func (h *Host) applyDurablePagesLocked(ctx context.Context, from, to uint64, errLabel, logEvent string, incoming uint64) error {
	if from > to {
		return nil
	}
	if h.store == nil {
		return fmt.Errorf("%w: %s escrow %s need %d..%d (no store)",
			ErrReconcileGap, errLabel, h.escrowID, from, to)
	}
	store := h.store
	escrowID := h.escrowID
	logged := false
	for from <= to {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := h.sm.LatestNonce()
		if current >= to {
			return nil
		}
		if current+1 > from {
			from = current + 1
		}
		if from > to {
			return nil
		}

		h.mu.Unlock()
		page, err := loadOneDiffPage(store, escrowID, from, to)
		h.mu.Lock()
		if err != nil {
			var gap *storage.DiffGapError
			if errors.As(err, &gap) {
				return fmt.Errorf("%w: %s escrow %s need %d..%d: %s",
					ErrReconcileGap, errLabel, h.escrowID, from, to, gap.Error())
			}
			return fmt.Errorf("%s get diffs %d..%d: %w", errLabel, from, to, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(page) == 0 {
			return fmt.Errorf("%w: %s escrow %s need %d..%d have 0 record(s)",
				ErrReconcileGap, errLabel, h.escrowID, from, to)
		}

		for _, rec := range page {
			if rec.Nonce <= h.sm.LatestNonce() {
				continue
			}
			if !logged {
				logged = true
				h.ownFinishReloadDue.Store(true)
				args := []any{
					"subsystem", "host",
					"escrow_id", h.escrowID,
					"from", from,
					"to", to,
				}
				if incoming > 0 {
					args = append(args, "incoming", incoming)
				}
				logging.Info(logEvent, args...)
				observability.IncReconcileFastForward()
			}
			if err := h.applyDurableRecordLocked(rec); err != nil {
				return err
			}
		}
		from = h.sm.LatestNonce() + 1
	}
	return nil
}

func loadOneDiffPage(store storage.DiffReader, escrowID string, from, to uint64) ([]types.DiffRecord, error) {
	var page []types.DiffRecord
	err := storage.ReadDiffPages(store, escrowID, from, to, func(p []types.DiffRecord) error {
		page = append([]types.DiffRecord(nil), p...)
		return errStopAfterDiffPage
	})
	if errors.Is(err, errStopAfterDiffPage) {
		return page, nil
	}
	return nil, err
}

func (h *Host) applyDurableRecordLocked(rec types.DiffRecord) error {
	currentNonce := h.sm.LatestNonce()
	if rec.Nonce <= currentNonce {
		return nil
	}
	if rec.Nonce != currentNonce+1 {
		return fmt.Errorf("%w: durable apply expected nonce %d, got %d",
			types.ErrInvalidNonce, currentNonce+1, rec.Nonce)
	}
	if err := h.checkDiffNonceLimitLocked(rec.Diff); err != nil {
		return err
	}

	phaseBefore := h.sm.Phase()
	h.sm.InjectWarmKeys(rec.WarmKeyDelta)
	root, err := h.sm.ApplyDiff(rec.Diff)
	if err != nil {
		return fmt.Errorf("reconcile apply durable nonce %d: %w", rec.Nonce, err)
	}
	if len(rec.StateHash) > 0 && len(root) > 0 && !bytes.Equal(root, rec.StateHash) {
		return fmt.Errorf("reconcile state hash mismatch at nonce %d", rec.Nonce)
	}

	h.mempool.RemoveIncluded(rec.Txs)
	h.recordValidationObsFromAppliedDiff(rec.Txs)
	phaseAfter := h.sm.Phase()
	settledNow := phaseBefore != types.PhaseSettlement && phaseAfter == types.PhaseSettlement
	shouldSnapshot := settledNow || rec.Nonce%SnapshotInterval == 0
	h.maybeSaveSnapshotLocked(rec.Nonce, shouldSnapshot, settledNow)
	return nil
}

func durableRangeComplete(records []types.DiffRecord, from, to uint64) bool {
	if from > to {
		return true
	}
	want := int(to - from + 1)
	if len(records) != want {
		return false
	}
	for i, rec := range records {
		if rec.Nonce != from+uint64(i) {
			return false
		}
	}
	return true
}
