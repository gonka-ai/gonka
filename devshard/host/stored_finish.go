package host

import (
	"context"
	"errors"
	"maps"
	"time"

	"devshard"
	"devshard/logging"
	"devshard/observability"
)

const (
	maxStoredFinishRebuilds = 4
	storedFinishBudget      = time.Minute
	storedFinishCooldown    = 30 * time.Second
	storedFinishTries       = 3
	storedFinishRetryPause  = time.Second
)

// storedFinishRebuilds bounds the storage reads that challenges can cause. Host.mu guards the maps.
type storedFinishRebuilds struct {
	running   map[uint64]chan struct{}
	notBefore map[uint64]time.Time
	places    chan struct{}
}

func newStoredFinishRebuilds() storedFinishRebuilds {
	return storedFinishRebuilds{
		running:   make(map[uint64]chan struct{}),
		notBefore: make(map[uint64]time.Time),
		places:    make(chan struct{}, maxStoredFinishRebuilds),
	}
}

// awaitStoredFinish queues the finish that a restart lost, rebuilt from payload storage. It returns when the rebuild ends or ctx does; callers for one inference share one rebuild.
func (h *Host) awaitStoredFinish(ctx context.Context, inferenceID uint64) {
	done := h.startStoredFinish(ctx, inferenceID)
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// startStoredFinish returns the channel that closes when the rebuild ends, or nil when this host owes no finish it could rebuild. The rebuild does not take the h.executing claim: a request with the prompt must still start its run when nothing is stored.
func (h *Host) startStoredFinish(ctx context.Context, inferenceID uint64) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if done, ok := h.rebuilds.running[inferenceID]; ok {
		return done
	}
	rec, ok := h.sm.GetInference(inferenceID)
	if !ok || !h.slotIDs[rec.ExecutorSlot] {
		return nil
	}
	// A pending record counts: its confirm may have been sequenced on another host's nonce.
	if !takesFinish(rec.Status) {
		return nil
	}
	if _, executing := h.executing[inferenceID]; executing || h.mempool.HasOwnFinish(inferenceID) {
		return nil
	}
	now := time.Now()
	maps.DeleteFunc(h.rebuilds.notBefore, func(_ uint64, until time.Time) bool { return !now.Before(until) })
	if _, cooling := h.rebuilds.notBefore[inferenceID]; cooling {
		return nil
	}

	job := h.newExecuteRequest(inferenceID, rec, &InferencePayload{})
	job.Recovery = devshard.RecoveryStoredOnly
	done := make(chan struct{})
	h.rebuilds.running[inferenceID] = done
	rebuildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storedFinishBudget)
	go func() {
		defer cancel()
		defer close(done)
		h.rebuildStoredFinish(rebuildCtx, job)
	}()
	return done
}

// rebuildStoredFinish holds one of the host's rebuild places while it reads storage. Only a failed read makes the inference wait: a rebuild that got no place read nothing.
func (h *Host) rebuildStoredFinish(ctx context.Context, job *devshard.ExecuteRequest) {
	defer func() {
		h.mu.Lock()
		delete(h.rebuilds.running, job.InferenceID)
		h.mu.Unlock()
	}()
	select {
	case h.rebuilds.places <- struct{}{}:
		defer func() { <-h.rebuilds.places }()
	case <-ctx.Done():
		h.warnNotRebuilt(job.InferenceID, ctx.Err())
		return
	}
	finish, err := h.storedFinish(ctx, job)
	if err != nil && !errors.Is(err, devshard.ErrNoStoredResponse) {
		h.warnNotRebuilt(job.InferenceID, err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		h.rebuilds.notBefore[job.InferenceID] = time.Now().Add(storedFinishCooldown)
		return
	}
	h.queueFinishLocked(finish)
}

func (h *Host) warnNotRebuilt(inferenceID uint64, err error) {
	logging.Warn("stored finish not rebuilt", "subsystem", "host",
		"escrow_id", h.escrowID, "inference_id", inferenceID, "error", err)
}

// storedFinish signs the finish that the stored response proves. A failed read is repeated: one short storage error must not turn finished work into a miss.
func (h *Host) storedFinish(ctx context.Context, job *devshard.ExecuteRequest) (MempoolEntry, error) {
	proposedAt := h.LatestNonce()
	result, err := h.engine.Execute(ctx, *job)
	for try := 1; try < storedFinishTries && err != nil && !errors.Is(err, devshard.ErrNoStoredResponse); try++ {
		select {
		case <-ctx.Done():
			return MempoolEntry{}, err
		case <-time.After(storedFinishRetryPause):
		}
		result, err = h.engine.Execute(ctx, *job)
	}
	if err != nil {
		return MempoolEntry{}, err
	}
	return h.signFinish(ctx, job, result, proposedAt)
}

// queueFinishLocked adds a signed finish unless this host already queued one or the record can no longer take it: nothing would ever clear that entry. Caller holds h.mu.
func (h *Host) queueFinishLocked(finish MempoolEntry) {
	inferenceID, settled := h.settledRecoveryTxLocked(finish.Tx)
	if settled || h.mempool.HasOwnFinish(inferenceID) {
		logging.Debug("dropped a finish that is not owed", "subsystem", "host",
			"escrow_id", h.escrowID, "inference_id", inferenceID)
		return
	}
	h.mempool.Add(finish)
	observability.SetMempoolSize(h.escrowID, h.mempool.Len())
}
