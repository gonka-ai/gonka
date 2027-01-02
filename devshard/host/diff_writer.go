package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"devshard/observability"
	"devshard/storage"
	"devshard/types"
)

// See docs/host-diff-writer.md, "One writer per host".
type diffWriter struct {
	mu      sync.Mutex
	queue   []*diffWaiter
	running bool
	claims  []*nonceClaim
}

const applyChunkNonces = 200

var testAfterApplyChunk func()

var testBeforeClaimWait func()

var testBeforeClaimDecode func()

var testBeforeClaimSig func()

var testBeforeStackedWait func()

var testBeforeTakeQueue func()

var testStackedWaitLimit func(remaining time.Duration) time.Duration

type diffWaiter struct {
	ctx   context.Context
	diffs []types.Diff
	taken bool
	done  chan struct{}
	newly []types.Diff
	err   error
}

func (h *Host) applyDiffsLocked(ctx context.Context, diffs []types.Diff) ([]types.Diff, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	latest := h.sm.LatestNonce()
	var pending []types.Diff
	for _, diff := range diffs {
		if err := h.checkDiffNonceLimitLocked(diff); err != nil {
			return nil, err
		}
		if diff.Nonce > latest {
			pending = append(pending, diff)
		}
	}
	if len(pending) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	beforeLive := h.sm.LiveInferenceIDs()

	h.mu.Unlock()
	var sigErr error
	for i, diff := range pending {
		if err := h.sm.VerifyDiffUserSig(diff); err != nil {
			pending, sigErr = pending[:i], fmt.Errorf("validate diff nonce %d: %w", diff.Nonce, err)
			break
		}
	}
	if len(pending) == 0 {
		h.mu.Lock()
		return nil, sigErr
	}
	h.mu.Lock()

	newly, err := h.enqueueDiffsLocked(ctx, pending, nil)
	if err != nil {
		return newly, err
	}
	h.forgetAnswersLeftLive(beforeLive)
	return newly, sigErr
}

func (h *Host) enqueueDiffsLocked(ctx context.Context, pending []types.Diff, queued chan struct{}) ([]types.Diff, error) {
	w := &diffWaiter{ctx: ctx, diffs: pending, done: make(chan struct{})}
	h.writer.mu.Lock()
	h.writer.queue = append(h.writer.queue, w)
	start := !h.writer.running
	h.writer.running = true
	h.writer.mu.Unlock()
	if queued != nil {
		close(queued)
	}

	h.mu.Unlock()
	if start {
		go h.runDiffWriter()
	}
	select {
	case <-w.done:
	case <-ctx.Done():
		h.writer.mu.Lock()
		if !w.taken {
			h.writer.queue = slices.DeleteFunc(h.writer.queue, func(q *diffWaiter) bool { return q == w })
			h.writer.mu.Unlock()
			h.mu.Lock()
			return nil, ctx.Err()
		}
		h.writer.mu.Unlock()
		<-w.done
	}
	h.mu.Lock()
	return w.newly, w.err
}

func (h *Host) runDiffWriter() {
	for {
		if testBeforeTakeQueue != nil {
			testBeforeTakeQueue()
		}
		h.writer.mu.Lock()
		queued := h.writer.queue
		h.writer.queue = nil
		if len(queued) == 0 {
			h.writer.running = false
			h.writer.mu.Unlock()
			return
		}
		batch := queued[:0]
		for _, w := range queued {
			if err := w.ctx.Err(); err != nil {
				w.err = err
				close(w.done)
				continue
			}
			w.taken = true
			batch = append(batch, w)
		}
		h.writer.mu.Unlock()

		if len(batch) > 0 {
			h.writeDiffBatch(batch)
			for _, w := range batch {
				close(w.done)
			}
		}
	}
}

func (h *Host) writeDiffBatch(ws []*diffWaiter) {
	ctx, cancel := batchContext(ws)
	defer cancel()

	h.mu.Lock()
	defer h.mu.Unlock()

	latest := h.sm.LatestNonce()
	byNonce := make(map[uint64]types.Diff)
	for _, w := range ws {
		for _, diff := range w.diffs {
			if diff.Nonce <= latest {
				continue
			}
			if have, ok := byNonce[diff.Nonce]; ok {
				if !sameDiff(have, diff) {
					w.err = fmt.Errorf("%w: escrow %s nonce %d: conflicting diffs in one batch", storage.ErrDiffFork, h.escrowID, diff.Nonce)
					break
				}
				continue
			}
			byNonce[diff.Nonce] = diff
		}
	}
	nonces := make([]uint64, 0, len(byNonce))
	for n := range byNonce {
		nonces = append(nonces, n)
	}
	slices.Sort(nonces)

	applied := make(map[uint64]bool, len(nonces))
	var batchErr error
	for i := 0; i < len(nonces); {
		j := i
		for j+1 < len(nonces) && nonces[j+1] == nonces[j]+1 {
			j++
		}
		run := make([]types.Diff, 0, j-i+1)
		for _, n := range nonces[i : j+1] {
			run = append(run, byNonce[n])
		}
		if err := h.applyRunLocked(ctx, run, applied); err != nil {
			batchErr = err
			break
		}
		i = j + 1
	}

	final := h.sm.LatestNonce()
	for _, w := range ws {
		if w.err == nil && w.diffs[len(w.diffs)-1].Nonce > final {
			w.err = batchErr
			if w.err == nil {
				w.err = fmt.Errorf("%w: escrow %s at %d, request needs %d", ErrReconcileGap, h.escrowID, final, w.diffs[len(w.diffs)-1].Nonce)
			}
		}
		if w.err != nil {
			continue
		}
		for _, diff := range w.diffs {
			if applied[diff.Nonce] {
				w.newly = append(w.newly, diff)
				delete(applied, diff.Nonce)
			}
		}
	}
}

func (h *Host) applyRunLocked(ctx context.Context, run []types.Diff, applied map[uint64]bool) error {
	for len(run) > 0 {
		latest := h.sm.LatestNonce()
		for len(run) > 0 && run[0].Nonce <= latest {
			run = run[1:]
		}
		if len(run) == 0 {
			return nil
		}
		if run[0].Nonce != latest+1 {
			if h.store == nil {
				return fmt.Errorf("%w: escrow %s mem=%d incoming=%d (no store)",
					ErrReconcileGap, h.escrowID, latest, run[0].Nonce)
			}
			if err := h.applyDurablePagesLocked(ctx, latest+1, run[0].Nonce-1, "reconcile", "reconcile_fast_forward", run[0].Nonce); err != nil {
				return err
			}
			continue
		}
		n := len(run)
		if n > applyChunkNonces {
			n = applyChunkNonces
		}
		if err := h.applyChunkLocked(ctx, run[:n], applied); err != nil {
			return err
		}
		run = run[n:]
		if len(run) == 0 {
			return nil
		}
		h.mu.Unlock()
		if testAfterApplyChunk != nil {
			testAfterApplyChunk()
		}
		h.mu.Lock()
	}
	return nil
}

func (h *Host) applyChunkLocked(ctx context.Context, run []types.Diff, applied map[uint64]bool) error {
	if h.store == nil {
		for _, diff := range run {
			phaseBefore := h.sm.Phase()
			if _, err := h.sm.ApplyDiff(diff); err != nil {
				return fmt.Errorf("apply diff nonce %d: %w", diff.Nonce, err)
			}
			h.afterCommitLocked(diff, phaseBefore)
			applied[diff.Nonce] = true
		}
		return nil
	}

	warm := h.sm.WarmKeys()
	vds, validateErr := h.sm.ValidateDiffs(run)
	if len(vds) > 0 {
		recs := make([]types.DiffRecord, len(vds))
		for k, vd := range vds {
			recs[k] = types.DiffRecord{
				Diff:         run[k],
				StateHash:    vd.Root,
				WarmKeyDelta: types.ComputeWarmKeyDelta(warm, vd.WarmAfter),
			}
			warm = vd.WarmAfter
		}
		h.mu.Unlock()
		persistErr := storage.PersistDiffBatch(ctx, h.store, h.escrowID, recs)
		h.mu.Lock()
		if persistErr != nil {
			return observability.Classify(observability.ReasonPersistDiffErr, observability.WhereHostApplyDiff,
				fmt.Errorf("persist diff nonce %d..%d: %w", recs[0].Nonce, recs[len(recs)-1].Nonce, persistErr))
		}
		for k, vd := range vds {
			phaseBefore := h.sm.Phase()
			if !h.sm.CommitValidated(vd) {
				continue
			}
			h.afterCommitLocked(run[k], phaseBefore)
			applied[run[k].Nonce] = true
		}
	}
	if validateErr != nil {
		return fmt.Errorf("validate diff nonce %d: %w", run[len(vds)].Nonce, validateErr)
	}
	return nil
}

// See docs/host.md, "Validation observability".
func (h *Host) afterCommitLocked(diff types.Diff, phaseBefore types.SessionPhase) {
	h.mempool.RemoveIncluded(diff.Txs)
	for _, tx := range diff.Txs {
		if fi := tx.GetFinishInference(); fi != nil {
			h.recordFinishObsLocked(fi.InferenceId, diff.Nonce, time.Now())
		}
	}
	if h.store == nil {
		return
	}
	h.recordValidationObsFromAppliedDiff(diff.Txs)
	phaseAfter := h.sm.Phase()
	settledNow := phaseBefore != types.PhaseSettlement && phaseAfter == types.PhaseSettlement
	shouldSnapshot := settledNow || diff.Nonce%SnapshotInterval == 0
	h.maybeSaveSnapshotLocked(diff.Nonce, shouldSnapshot, settledNow)
}

// See docs/host-diff-writer.md, "Cancellation and deadlines".
func batchContext(ws []*diffWaiter) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	var latest time.Time
	bounded := true
	for _, w := range ws {
		d, ok := w.ctx.Deadline()
		if !ok {
			bounded = false
			break
		}
		if d.After(latest) {
			latest = d
		}
	}
	cancelDeadline := context.CancelFunc(func() {})
	if bounded {
		ctx, cancelDeadline = context.WithDeadline(ctx, latest)
	}
	var remaining atomic.Int32
	remaining.Store(int32(len(ws)))
	stops := make([]func() bool, 0, len(ws))
	for _, w := range ws {
		wctx := w.ctx
		stops = append(stops, context.AfterFunc(wctx, func() {
			if errors.Is(wctx.Err(), context.Canceled) && remaining.Add(-1) == 0 {
				cancel()
			}
		}))
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancelDeadline()
		cancel()
	}
}

func sameDiff(a, b types.Diff) bool {
	if a.Nonce != b.Nonce || len(a.Txs) != len(b.Txs) ||
		string(a.PostStateRoot) != string(b.PostStateRoot) {
		return false
	}
	for i := range a.Txs {
		if !proto.Equal(a.Txs[i], b.Txs[i]) {
			return false
		}
	}
	return true
}
