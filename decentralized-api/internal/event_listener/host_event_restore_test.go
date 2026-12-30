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
