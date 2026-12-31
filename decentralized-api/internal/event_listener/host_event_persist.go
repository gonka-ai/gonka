package event_listener

import (
	"context"
	"errors"

	"common/logging"
	"decentralized-api/apiconfig"

	"github.com/productscience/inference/x/inference/types"
)

func bootHostEventFeed(ctx context.Context, f *HostEventFeed) {
	if f == nil || f.store == nil {
		return
	}
	f.writer = f.store.Writer()
	if !f.completeBoot(ctx) {
		f.bootPending.Store(true)
		f.stalled.Store(true)
		return
	}
	f.bootPending.Store(false)
}

// completeBoot compares the store with the head marker and restores the ring,
// or starts a new generation when they disagree. A Head failure or a marker
// I/O error returns false without resetting. A missing or corrupt marker over
// a non-empty store restores from the store and rewrites the marker; a
// confirmed mismatch starts a new generation. The caller keeps bootPending set
// and runs this again on the next walk, before any append.
func (f *HostEventFeed) completeBoot(ctx context.Context) bool {
	head, err := f.store.Head(ctx)
	if err != nil {
		if errors.Is(err, ErrStoreCorrupt) {
			f.recreateCorruptStore(ctx)
			return false
		}
		if errors.Is(err, ErrWriterLocked) {
			logging.Warn("host_event_feed: writer lock held; feed stalled", types.EventProcessing, "writer", f.writer)
		} else if bootCanceled(err) {
			logging.Warn("host_event_feed: boot canceled", types.EventProcessing, "error", err)
		} else {
			logging.Warn("host_event_feed: unreadable store", types.EventProcessing, "error", err)
		}
		return false
	}
	marker, hasMarker, mErr := readHeadMarker(f.markerPath)
	if mErr != nil && !errors.Is(mErr, errCorruptHeadMarker) {
		logging.Warn("host_event_feed: unreadable head marker", types.EventProcessing, "error", mErr)
		return false
	}
	// A corrupt marker is a missing one: the store, not the file, carries the cursor.
	if errors.Is(mErr, errCorruptHeadMarker) {
		logging.Warn("host_event_feed: corrupt head marker; treating it as missing", types.EventProcessing, "error", mErr)
		hasMarker = false
	}
	if hasMarker {
		f.markerHeight = marker.Height
	}
	if !hasMarker && head.Empty {
		if f.ring.Head() != 0 || f.emitted.Load() != 0 {
			// The store is empty but the ring still holds restored rows: a
			// recreate after a failed restore would serve non-durable rows.
			gen := nextGeneration(f.ring.Generation())
			if err := f.store.Reset(ctx, gen); err != nil {
				logging.Warn("host_event_feed: reset store", types.EventProcessing, "error", err)
				return false
			}
			return f.finishGeneration(ctx, gen)
		}
		// A reset already committed this generation and only its marker write
		// is pending: retry the write for the same generation.
		if head.Generation != 0 && head.Generation == f.ring.Generation() {
			return f.finishGeneration(ctx, head.Generation)
		}
		bindGeneration(f.store, f.ring.Generation())
		f.stalled.Store(false)
		return true
	}
	if !hasMarker && !head.Empty {
		snap, err := f.restoreFromStore(ctx)
		if err != nil {
			return false
		}
		if !snapshotConsistent(snap) {
			logging.Warn("host_event_feed: store cursor runs ahead of stored rows; new generation", types.EventProcessing, "writer", f.writer)
			return f.resetGeneration(ctx, head.Generation)
		}
		if snap.Generation != 0 {
			return f.finishRestore(snap)
		}
		// Orphan store: no feed row to restore from, so the reset below starts fresh.
	}
	if !hasMarker || marker.Writer != f.writer || marker.Generation != head.Generation || head.Seq < marker.Seq {
		// A committed reset whose marker write failed retries that write for
		// the same generation instead of starting another one on every walk.
		if marker.Writer == f.writer && head.Empty && head.Generation != 0 && head.Generation == f.ring.Generation() {
			return f.finishGeneration(ctx, head.Generation)
		}
		return f.resetGeneration(ctx, head.Generation)
	}
	snap, err := f.restoreFromStore(ctx)
	if err != nil {
		return false
	}
	if !snapshotConsistent(snap) {
		logging.Warn("host_event_feed: store cursor runs ahead of stored rows; new generation", types.EventProcessing, "writer", f.writer)
		return f.resetGeneration(ctx, head.Generation)
	}
	if snap.Generation == 0 {
		snap.Generation = f.ring.Generation()
	}
	f.ring.Restore(snap.Generation, snap.NextSeq, snap.Tail)
	f.emitted.Store(snap.EmittedHeight)
	bindGeneration(f.store, snap.Generation)
	f.stalled.Store(false)
	return true
}

// resetGeneration starts a new generation above both the ring and the store
// head, resets the store, and finishes the generation. A failed reset or
// marker write stalls the feed.
func (f *HostEventFeed) resetGeneration(ctx context.Context, headGeneration uint64) bool {
	gen := nextGeneration(f.ring.Generation())
	if headGeneration >= gen {
		gen = nextGeneration(headGeneration)
	}
	if err := ctx.Err(); err != nil {
		logging.Warn("host_event_feed: boot canceled", types.EventProcessing, "error", err)
		return false
	}
	if err := f.store.Reset(ctx, gen); err != nil {
		if bootCanceled(err) {
			logging.Warn("host_event_feed: boot canceled", types.EventProcessing, "error", err)
		} else {
			logging.Warn("host_event_feed: reset store", types.EventProcessing, "error", err)
		}
		return false
	}
	ok := f.finishGeneration(ctx, gen)
	logging.Info("host_event_feed: store does not match head marker; new generation", types.EventProcessing, "generation", gen)
	return ok
}

// snapshotConsistent reports whether a loaded snapshot's cursor agrees with its
// stored tail: the sequences in the tail are contiguous, the stored BLOCK
// heights advance without a gap, and the last stored block is the emitted
// height. AppendHeight writes next_seq as the last seq plus one in the same
// transaction and stores one BLOCK per height, so any disagreement means rows
// were lost while the feed metadata survived.
func snapshotConsistent(snap HostEventSnapshot) bool {
	if len(snap.Tail) == 0 {
		return snap.NextSeq <= 1 && snap.EmittedHeight == 0
	}
	if snap.Tail[len(snap.Tail)-1].Seq != snap.NextSeq-1 || snap.EmittedHeight <= 0 {
		return false
	}
	lastBlockHeight := int64(0)
	for i, ev := range snap.Tail {
		if i > 0 && ev.Seq != snap.Tail[i-1].Seq+1 {
			return false
		}
		if ev.Kind != apiconfig.HostEventKindBlock || ev.Block == nil {
			continue
		}
		if ev.Block.Height <= 0 || (lastBlockHeight != 0 && (ev.Block.Height < lastBlockHeight || ev.Block.Height > lastBlockHeight+1)) {
			return false
		}
		lastBlockHeight = ev.Block.Height
	}
	return lastBlockHeight != 0 && lastBlockHeight == snap.EmittedHeight
}

// restoreFromStore loads the store's cursor and hot tail for a boot. A Load
// error is returned, so the boot stalls instead of reaching a reset; a corrupt
// store is recreated, and the next walk reads it again.
func (f *HostEventFeed) restoreFromStore(ctx context.Context) (HostEventSnapshot, error) {
	snap, err := f.store.Load(ctx)
	if err != nil {
		if errors.Is(err, ErrStoreCorrupt) {
			f.recreateCorruptStore(ctx)
			return HostEventSnapshot{}, err
		}
		if bootCanceled(err) {
			logging.Warn("host_event_feed: boot canceled", types.EventProcessing, "error", err)
		} else {
			logging.Warn("host_event_feed: load", types.EventProcessing, "error", err)
		}
		return HostEventSnapshot{}, err
	}
	return snap, nil
}

// finishRestore binds a restored snapshot to the ring and rewrites the head
// marker. A failed marker write stalls the feed like any failed marker write.
func (f *HostEventFeed) finishRestore(snap HostEventSnapshot) bool {
	f.ring.Restore(snap.Generation, snap.NextSeq, snap.Tail)
	f.emitted.Store(snap.EmittedHeight)
	bindGeneration(f.store, snap.Generation)
	if err := f.writeMarker(snap.Generation, snap.NextSeq-1, snap.EmittedHeight); err != nil {
		f.stalled.Store(true)
		logging.Warn("host_event_feed: head marker", types.EventProcessing, "error", err)
		return false
	}
	f.stalled.Store(false)
	return true
}

// finishGeneration resets the ring and store to a new generation and writes
// its head marker. It reports whether the marker write succeeded.
func (f *HostEventFeed) finishGeneration(ctx context.Context, generation uint64) bool {
	f.ring.ResetGeneration(generation)
	f.emitted.Store(0)
	bindGeneration(f.store, generation)
	if err := f.writeMarker(generation, 0, 0); err != nil {
		f.stalled.Store(true)
		logging.Warn("host_event_feed: head marker", types.EventProcessing, "error", err)
		return false
	}
	f.stalled.Store(false)
	return true
}

// recreateCorruptStore moves a store image SQLite classifies as corrupt aside
// and reopens it. The store stays live either way, so the next walk retries:
// on success it reads an empty store, on failure the same error again.
func (f *HostEventFeed) recreateCorruptStore(ctx context.Context) {
	logging.Warn("host_event_feed: corrupt store; recreating", types.EventProcessing, "writer", f.writer)
	if err := f.store.Recreate(ctx); err != nil {
		logging.Warn("host_event_feed: recreate corrupt store", types.EventProcessing, "error", err)
	}
}

func (f *HostEventFeed) startNewGeneration(ctx context.Context) bool {
	next := nextGeneration(f.ring.Generation())
	if f.store != nil {
		storeCtx, cancel := storeCallCtx(ctx, hostEventStoreDeadline)
		defer cancel()
		head, err := f.store.Head(storeCtx)
		if err != nil {
			f.stalled.Store(true)
			logging.Warn("host_event_feed: head before new generation", types.EventProcessing, "error", err)
			return false
		}
		if !(head.Generation == next && head.Empty) {
			if head.Generation >= next {
				next = nextGeneration(head.Generation)
			}
			if err := f.store.Reset(storeCtx, next); err != nil {
				f.stalled.Store(true)
				logging.Warn("host_event_feed: reset store", types.EventProcessing, "error", err)
				return false
			}
		}
		bindGeneration(f.store, next)
		if err := f.writeMarker(next, 0, 0); err != nil {
			f.stalled.Store(true)
			logging.Warn("host_event_feed: head marker", types.EventProcessing, "error", err)
			return false
		}
	}
	f.ring.ResetGeneration(next)
	f.hdrs = nil
	f.stalled.Store(false)
	return true
}

func (f *HostEventFeed) commitHeight(ctx context.Context, height int64, epoch uint64, events []apiconfig.HostEvent) bool {
	if len(events) == 0 {
		return false
	}
	if f.store == nil {
		f.emitted.Store(height)
		f.ring.AppendBatch(events)
		f.stalled.Store(false)
		return true
	}
	storeCtx, cancel := storeCallCtx(ctx, hostEventStoreDeadline)
	stored, err := f.store.AppendHeight(storeCtx, height, epoch, events, AppendExpect{
		Generation: f.ring.Generation(),
		NextSeq:    f.ring.Head() + 1,
		PrevHeight: height - 1,
	})
	cancel()
	if errors.Is(err, ErrFeedDiverged) {
		logging.Warn("host_event_feed: store diverged from ring; new generation", types.EventProcessing, "height", height, "error", err)
		if !f.startNewGeneration(ctx) {
			return false
		}
		if f.bo != nil {
			if tip := f.bo.currentBlockHeight.Load(); tip > 0 {
				f.emitted.Store(tip - 1)
			}
		}
		return false
	}
	if err != nil {
		logging.Warn("host_event_feed: store append", types.EventProcessing, "height", height, "error", err)
		f.noteWriterLost(err)
		return false
	}
	var seq uint64
	if n := len(stored); n > 0 {
		seq = stored[n-1].Seq
	}
	if f.markerDue(height) {
		if err := f.writeMarker(f.ring.Generation(), seq, height); err != nil {
			logging.Warn("host_event_feed: head marker", types.EventProcessing, "height", height, "error", err)
			f.stalled.Store(true)
			return false
		}
	}
	// Ring rows at H imply emitted ≥ H when Bounds is read. Append the
	// height in one lock so head is never inside H. Clear stalled before
	// the append so a reader that sees the new head does not also see
	// Stalled() from the previous failure.
	f.emitted.Store(height)
	f.stalled.Store(false)
	f.clearStatusStall()
	f.ring.AppendBatch(stored)
	if f.epochs != nil && f.epochs.src != nil {
		if idx, _, ok := f.epochs.src.LatestEpoch(); ok && (!f.pruned || idx != f.prunedEpoch) {
			// Readers must use the store until its new retention boundary has
			// reached the ring. On failure, boot restores the durable tail before
			// the next write; do not keep serving the stale ring prefix.
			f.bootPending.Store(true)
			pruneCtx, pruneCancel := storeCallCtx(ctx, hostEventStoreDeadline)
			if err := f.store.Prune(pruneCtx, idx); err != nil {
				pruneCancel()
				logging.Warn("host_event_feed: prune", types.EventProcessing, "error", err)
				f.stalled.Store(true)
				return false
			}
			oldest, empty, gen, err := f.store.Oldest(pruneCtx)
			if err != nil {
				pruneCancel()
				logging.Warn("host_event_feed: pruned window", types.EventProcessing, "error", err)
				f.stalled.Store(true)
				return false
			}
			if empty {
				f.ring.DropBefore(gen, f.ring.Head()+1)
			} else {
				f.ring.DropBefore(gen, oldest)
			}
			f.pruned = true
			f.prunedEpoch = idx
			f.bootPending.Store(false)
			head, err := f.store.Head(pruneCtx)
			pruneCancel()
			if err == nil && head.Seq < seq {
				if err := f.writeMarker(f.ring.Generation(), head.Seq, head.Height); err != nil {
					logging.Warn("host_event_feed: head marker after prune", types.EventProcessing, "error", err)
				}
			}
		}
	}
	f.stalled.Store(false)
	return true
}

// hostEventMarkerEvery is how many committed heights may pass between head
// marker writes while the walk is still behind the tip.
const hostEventMarkerEvery int64 = 64

// markerDue reports whether this committed height must persist the head
// marker: the walk is caught up, or K heights have passed since the last write.
func (f *HostEventFeed) markerDue(height int64) bool {
	if f.bo != nil {
		if tip := f.bo.currentBlockHeight.Load(); tip > 0 && height >= tip {
			return true
		}
	}
	if f.markerHeight <= 0 {
		return height >= hostEventMarkerEvery
	}
	return height-f.markerHeight >= hostEventMarkerEvery
}

func (f *HostEventFeed) writeMarker(generation, seq uint64, height int64) error {
	if f.store == nil {
		return nil
	}
	m := headMarker{Writer: f.writer, Generation: generation, Seq: seq, Height: height}
	var err error
	if f.writeHead != nil {
		err = f.writeHead(m)
	} else {
		err = writeHeadMarkerFile(f.markerPath, m)
	}
	if err != nil {
		return err
	}
	f.markerHeight = height
	return nil
}

func bindGeneration(store HostEventStore, generation uint64) {
	s, ok := store.(*dbStore)
	if !ok || generation == 0 {
		return
	}
	s.mu.Lock()
	s.generation = generation
	s.mu.Unlock()
}

func bootCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func nextGeneration(current uint64) uint64 {
	if current == 0 || current == ^uint64(0) {
		return 1
	}
	return current + 1
}
