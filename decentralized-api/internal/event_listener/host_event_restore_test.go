package event_listener

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Commit heights 1 and 2 with a marker at the tip, then corrupt the marker file.
// 2. Boot restores the ring from the store under the same generation and rewrites the marker.
// 3. No row is reset and a client on the old generation keeps reading.
func TestHostEventFeed_CorruptMarkerRestores(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-corrupt-marker")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	bo.updateStatus(2, true)
	f.walk(t.Context())
	gen := ring.Generation()
	require.NoError(t, os.WriteFile(markerPath(dir), []byte("{not json"), 0o644))

	f2, _, ring2 := newTestFeed(t, rpc, defaultEpochs(), nil)
	f2.store = s
	f2.markerPath = markerPath(dir)
	f2.writeHead = func(m headMarker) error { return writeHeadMarkerFile(f2.markerPath, m) }
	bootHostEventFeed(t.Context(), f2)
	require.Equal(t, gen, ring2.Generation())
	require.Equal(t, []int64{1, 2}, heightsOf(ringEvents(t, ring2)))
	require.Equal(t, int64(2), f2.emitted.Load())
	seq2, found, _, err := s.ResolveBlock(t.Context(), 2)
	require.NoError(t, err)
	require.True(t, found)
	rewritten, ok, err := readHeadMarker(markerPath(dir))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, headMarker{Writer: s.Writer(), Generation: gen, Seq: seq2, Height: 2}, rewritten)
}

// Test flow:
// 1. Commit heights 1 and 2, then remove the marker.
// 2. Make Load fail and boot: the boot stalls instead of falling through to the reset.
// 3. No row is reset and no marker is written while the error stands.
func TestHostEventFeed_LoadErrorOverMissingMarkerStalls(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, _ := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-load-stall")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	bo.updateStatus(2, true)
	f.walk(t.Context())
	require.NoError(t, os.Remove(markerPath(dir)))

	f2, _, _ := newTestFeed(t, rpc, defaultEpochs(), nil)
	f2.store = s
	f2.markerPath = markerPath(dir)
	f2.writeHead = func(m headMarker) error { return writeHeadMarkerFile(f2.markerPath, m) }
	s.loadErr = errors.New("injected load failure")
	bootHostEventFeed(t.Context(), f2)
	require.True(t, f2.bootPending.Load())
	require.True(t, f2.stalled.Load())
	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, found)
	_, found, _, err = s.ResolveBlock(t.Context(), 2)
	require.NoError(t, err)
	require.True(t, found)
	_, ok, err := readHeadMarker(markerPath(dir))
	require.NoError(t, err)
	require.False(t, ok)
}

// Test flow:
// 1. Commit height 1 with a marker, then remove the marker.
// 2. Make the restored branch's marker write fail and boot: the boot stalls and keeps the rows.
func TestHostEventFeed_RestoreMarkerWriteFailureStalls(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-marker-fail")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	gen := ring.Generation()
	require.NoError(t, os.Remove(markerPath(dir)))

	f2, _, _ := newTestFeed(t, rpc, defaultEpochs(), nil)
	f2.store = s
	f2.markerPath = markerPath(dir)
	f2.writeHead = func(headMarker) error { return errors.New("injected marker write failure") }
	bootHostEventFeed(t.Context(), f2)
	require.True(t, f2.bootPending.Load())
	require.True(t, f2.stalled.Load())
	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, found)
	_, ok, err := readHeadMarker(markerPath(dir))
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, gen, ring.Generation())
}

// Test flow:
// 1. Commit height 1 with a marker at the tip, then overwrite the marker with a wrong generation.
// 2. Boot a fresh feed whose marker write fails: the mismatch resets the store to a new generation, but the failed marker write keeps bootPending and stalled set.
// 3. The store reports the new generation and no rows.
func TestHostEventFeed_ResetMarkerFailureKeepsBootPending(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-reset-marker")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	gen := ring.Generation()

	require.NoError(t, writeHeadMarkerFile(markerPath(dir), headMarker{Writer: s.Writer(), Generation: gen + 1, Seq: 0, Height: 0}))

	f2, _, _ := newTestFeed(t, rpc, defaultEpochs(), nil)
	f2.store = s
	f2.markerPath = markerPath(dir)
	f2.writeHead = func(headMarker) error { return errors.New("injected marker write failure") }
	bootHostEventFeed(t.Context(), f2)

	require.True(t, f2.bootPending.Load())
	require.True(t, f2.stalled.Load())
	head, err := s.Head(t.Context())
	require.NoError(t, err)
	require.Equal(t, gen+1, head.Generation)
	require.True(t, head.Empty)
}

// Test flow:
// 1. Commit height 1 with a marker, then make the marker write fail and remove the marker: a boot restores the ring and stalls.
// 2. Make Head report a corrupt store and boot: the store is recreated empty while the ring still holds the restored rows.
// 3. With Head healthy and the marker writer restored, boot again: the stale ring does not outlive the recreated store — a new generation starts, the ring is empty, and the store's feed row reports that generation.
func TestHostEventFeed_StaleRingDoesNotOutliveRecreatedStore(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-stale-ring")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	preGen := ring.Generation()

	f.writeHead = func(headMarker) error { return errors.New("marker down") }
	require.NoError(t, os.Remove(markerPath(dir)))
	bootHostEventFeed(t.Context(), f)
	require.True(t, f.bootPending.Load())

	s.headErr = ErrStoreCorrupt
	bootHostEventFeed(t.Context(), f)

	s.headErr = nil
	f.writeHead = func(m headMarker) error { return writeHeadMarkerFile(f.markerPath, m) }
	bootHostEventFeed(t.Context(), f)

	require.False(t, f.bootPending.Load())
	require.Equal(t, uint64(0), ring.Head())
	require.NotEqual(t, preGen, ring.Generation())
	require.Equal(t, int64(0), f.emitted.Load())
	head, err := s.Head(t.Context())
	require.NoError(t, err)
	require.Equal(t, ring.Generation(), head.Generation)
}

// Test flow:
// 1. Commit heights 1 and 2, then delete height 2's rows while the feed metadata survives.
// 2. Remove the marker and boot: the store cursor (next_seq) now runs past the last stored row, so the boot refuses the restore and starts a new generation.
// 3. The ring is empty, the store is reset, and the marker records the new generation at the zero cursor rather than the lost height-2 sequence.
func TestHostEventFeed_RestoreRefusesCursorAheadOfRows(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-cursor-ahead")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	bo.updateStatus(2, true)
	f.walk(t.Context())
	committedGen := ring.Generation()

	_, err := s.db.Exec("DELETE FROM host_events WHERE writer = ? AND height = 2", s.Writer())
	require.NoError(t, err)
	require.NoError(t, os.Remove(markerPath(dir)))

	bootHostEventFeed(t.Context(), f)

	require.False(t, f.bootPending.Load())
	require.NotEqual(t, committedGen, ring.Generation())
	require.Equal(t, uint64(0), ring.Head())
	require.Equal(t, int64(0), f.emitted.Load())

	marker, ok, err := readHeadMarker(markerPath(dir))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, ring.Generation(), marker.Generation)
	require.Equal(t, uint64(0), marker.Seq)
}

// Test flow:
// 1. Commit heights 1 and 2, then remove the marker and delete the feed row while the event rows survive.
// 2. Boot a fresh feed on that orphan store: with no feed row the store cannot restore, so a new generation starts, the ring is empty, and the old rows are gone.
func TestHostEventFeed_OrphanStoreStartsANewGeneration(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-orphan-store")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	bo.updateStatus(2, true)
	f.walk(t.Context())
	committedGen := ring.Generation()

	require.NoError(t, os.Remove(markerPath(dir)))
	_, err := s.db.Exec("DELETE FROM host_event_feed WHERE writer = ?", s.Writer())
	require.NoError(t, err)

	f2, _, ring2 := newTestFeed(t, rpc, defaultEpochs(), nil)
	f2.store = s
	f2.markerPath = markerPath(dir)
	f2.writeHead = func(m headMarker) error { return writeHeadMarkerFile(f2.markerPath, m) }
	bootHostEventFeed(t.Context(), f2)

	require.NotEqual(t, committedGen, ring2.Generation())
	require.Equal(t, uint64(0), ring2.Head())
	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, found)
}

// Test flow:
// 1. Write a marker with a directory fsync that returns EINVAL: the write succeeds.
// 2. Write one whose directory fsync returns EIO: the write fails, which stalls the feed.
// 3. Write one without the hook: the real directory fsync runs.
func TestWriteHeadMarkerFile_DirectoryFsyncErrnoSplit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host_events.head")
	m := headMarker{Writer: "writer-fsync", Generation: 3, Seq: 4, Height: 2}

	dirSyncHook = func(string) error { return syscall.EINVAL }
	t.Cleanup(func() { dirSyncHook = nil })
	require.NoError(t, writeHeadMarkerFile(path, m))

	dirSyncHook = func(string) error { return syscall.EIO }
	require.Error(t, writeHeadMarkerFile(path, m))

	dirSyncHook = nil
	require.NoError(t, writeHeadMarkerFile(path, m))
}
