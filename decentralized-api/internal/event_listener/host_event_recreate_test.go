package event_listener

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"decentralized-api/apiconfig"
	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Commit height 1 with a marker at the tip, then make Head report a corrupt store.
// 2. bootHostEventFeed recreates: the corrupt file and its WAL sidecars move aside, the path holds a fresh empty store, bootPending stays set.
// 3. The next walk sees the empty store with the stale marker, resets to a new generation, and clears the stall.
func TestHostEventFeed_RecreateCorruptStore(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-recreate")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	gen := ring.Generation()
	dbPath := filepath.Join(dir, hostEventDBFile)

	s.headErr = ErrStoreCorrupt
	bootHostEventFeed(t.Context(), f)
	require.True(t, f.bootPending.Load())
	require.True(t, f.stalled.Load())
	aside, err := filepath.Glob(dbPath + ".bad.*")
	require.NoError(t, err)
	require.Len(t, aside, 3)

	s.headErr = nil
	head, err := s.Head(t.Context())
	require.NoError(t, err)
	require.True(t, head.Empty)
	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, found)

	bo.updateStatus(1, true)
	f.walk(t.Context())
	require.False(t, f.bootPending.Load())
	require.False(t, f.stalled.Load())
	require.NotEqual(t, gen, ring.Generation())
}

// Test flow:
// 1. Commit height 1 with a marker at the tip, then make Load report a corrupt store while Head stays healthy.
// 2. bootHostEventFeed reaches Load through restoreFromStore, recreates the store (the corrupt file and its WAL sidecars move aside), and stalls with bootPending set.
// 3. With Load healthy again the fresh empty store answers Head and ResolveBlock finds nothing.
// 4. The next walk sees the empty store with the stale marker, resets to a new generation, and clears the stall.
func TestHostEventFeed_RecreateCorruptStoreOnLoadPath(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-load-recreate")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	gen := ring.Generation()
	dbPath := filepath.Join(dir, hostEventDBFile)

	s.loadErr = ErrStoreCorrupt
	bootHostEventFeed(t.Context(), f)
	require.True(t, f.bootPending.Load())
	require.True(t, f.stalled.Load())
	aside, err := filepath.Glob(dbPath + ".bad.*")
	require.NoError(t, err)
	require.Len(t, aside, 3)

	s.loadErr = nil
	head, err := s.Head(t.Context())
	require.NoError(t, err)
	require.True(t, head.Empty)
	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, found)

	bo.updateStatus(1, true)
	f.walk(t.Context())
	require.False(t, f.bootPending.Load())
	require.False(t, f.stalled.Load())
	require.NotEqual(t, gen, ring.Generation())
}

// Test flow:
// 1. Commit height 1, then make Head report a corrupt store and the reopen fail.
// 2. bootHostEventFeed stalls: the corrupt file is moved aside and restored, so the old pool still answers and the writer flock is still held.
// 3. A second boot attempt retries Head and Recreate and stalls again without closing the store.
func TestHostEventFeed_RecreateFailureKeepsStoreLive(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, _ := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-retry")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	dbPath := filepath.Join(dir, hostEventDBFile)

	s.headErr = ErrStoreCorrupt
	s.recreateReopen = func(context.Context, string, string) (*dbStore, error) {
		return nil, errors.New("injected reopen failure")
	}
	bootHostEventFeed(t.Context(), f)
	require.True(t, f.bootPending.Load())
	require.True(t, f.stalled.Load())
	aside, err := filepath.Glob(dbPath + ".bad.*")
	require.NoError(t, err)
	require.Empty(t, aside)
	_, err = os.Stat(dbPath)
	require.NoError(t, err)

	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, found)
	_, err = openSQLiteStore(dbPath, "writer-retry")
	require.ErrorIs(t, err, ErrWriterLocked)

	bootHostEventFeed(t.Context(), f)
	require.True(t, f.bootPending.Load())
	require.True(t, f.stalled.Load())
	_, found, _, err = s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, found)
}

// Test flow:
// 1. Commit height 1 so host_event_feed has a row, checkpoint the WAL into the main file.
// 2. Overwrite the feed table's root page past its 8-byte B-tree header with 0xFF.
// 3. A restarted store opens again (the schema page is intact) but Head reports the corruption as ErrStoreCorrupt.
// 4. bootHostEventFeed recreates: the corrupt file and its WAL sidecars move aside, bootPending stays set.
// 5. The next walk resets to a new generation at the tip and clears the stall.
func TestHostEventFeed_RecreateCorruptStoreOnRealPageCorruption(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-corrupt")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	gen := ring.Generation()
	dbPath := filepath.Join(dir, hostEventDBFile)

	_, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	var rootpage int64
	require.NoError(t, s.db.QueryRow(`SELECT rootpage FROM sqlite_schema WHERE name = 'host_event_feed'`).Scan(&rootpage))
	corruptSQLitePage(t, dbPath, rootpage)
	// A pool connection has the old page cached, so the live store is closed:
	// the restart reads the file again, which is how production meets the corruption.
	require.NoError(t, s.Close())

	reopened, err := openSQLiteStore(dbPath, "writer-corrupt")
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	_, err = reopened.Head(t.Context())
	require.ErrorIs(t, err, ErrStoreCorrupt)

	f2, bo2, ring2 := newTestFeed(t, rpc, defaultEpochs(), nil)
	f2.store = reopened
	f2.writer = reopened.Writer()
	f2.markerPath = markerPath(dir)
	f2.writeHead = func(m headMarker) error { return writeHeadMarkerFile(f2.markerPath, m) }
	bootHostEventFeed(t.Context(), f2)
	require.True(t, f2.bootPending.Load())
	aside, err := filepath.Glob(dbPath + ".bad.*")
	require.NoError(t, err)
	require.Len(t, aside, 3)
	_, found, _, err := reopened.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, found)

	bo2.updateStatus(1, true)
	f2.walk(t.Context())
	require.False(t, f2.bootPending.Load())
	require.False(t, f2.stalled.Load())
	require.NotEqual(t, gen, ring2.Generation())
}

// Test flow:
// 1. Commit height 1, checkpoint the WAL into the main file, then overwrite the feed table's root page with 0xFF and close the store.
// 2. Reopen the store so its recreateReopen stays nil, then drive the full boot into the corrupt store.
// 3. The boot recreates through the real openSQLiteFile: the corrupt file and its WAL sidecars move aside, the reopened store answers empty, and bootPending stays set.
// 4. The next walk reads the empty store against the stale marker, resets to a new generation, and clears the stall.
func TestHostEventFeed_RealRecreateThroughBootContext(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-real-recreate")
	bo.updateStatus(1, true)
	f.walk(t.Context())
	gen := ring.Generation()
	dbPath := filepath.Join(dir, hostEventDBFile)

	_, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	var rootpage int64
	require.NoError(t, s.db.QueryRow(`SELECT rootpage FROM sqlite_schema WHERE name = 'host_event_feed'`).Scan(&rootpage))
	corruptSQLitePage(t, dbPath, rootpage)
	require.NoError(t, s.Close())

	reopened, err := openSQLiteStore(dbPath, "writer-real-recreate")
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.Nil(t, reopened.recreateReopen, "the recreate reopen hook must stay at its production default")
	_, err = reopened.Head(t.Context())
	require.ErrorIs(t, err, ErrStoreCorrupt)

	f.store = reopened
	f.writer = reopened.Writer()
	bootHostEventFeed(t.Context(), f)
	require.True(t, f.bootPending.Load())
	require.True(t, f.stalled.Load())
	aside, err := filepath.Glob(dbPath + ".bad.*")
	require.NoError(t, err)
	require.Len(t, aside, 3)

	head, err := reopened.Head(t.Context())
	require.NoError(t, err)
	require.True(t, head.Empty)
	_, found, _, err := reopened.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, found)

	bo.updateStatus(1, true)
	f.walk(t.Context())
	require.False(t, f.bootPending.Load())
	require.False(t, f.stalled.Load())
	require.NotEqual(t, gen, ring.Generation())
}

// Test flow:
// 1. Open a SQLite store and commit height 1.
// 2. Cancel a context derived from the test, then call Recreate with it.
// 3. Recreate returns context.Canceled, moves nothing aside, and the old pool still answers for height 1.
func TestHostEventStore_RecreateHonorsContext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	s, err := openSQLiteStore(path, "writer-recreate-context")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	_, err = s.AppendHeight(t.Context(), 1, 1, []apiconfig.HostEvent{blockOnly(1, 1)}, at(s, 1, 0))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = s.Recreate(ctx)
	require.ErrorIs(t, err, context.Canceled)

	aside, err := filepath.Glob(path + ".bad.*")
	require.NoError(t, err)
	require.Empty(t, aside)

	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, found)
}

// Test flow:
// 1. Open a store and commit height 1.
// 2. Hold the recreate barrier's read side, start Recreate in a goroutine with a cancellable context, and let it reach the barrier.
// 3. Cancel the context and release the barrier: Recreate returns context.Canceled before moving the file aside.
// 4. No move-aside file exists and height 1 is still resolvable.
func TestHostEventStore_RecreateRechecksCancelAfterBarrier(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	s, err := openSQLiteStore(path, "writer-recreate-cancel-barrier")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	_, err = s.AppendHeight(t.Context(), 1, 1, []apiconfig.HostEvent{blockOnly(1, 1)}, at(s, 1, 0))
	require.NoError(t, err)

	// A successful reopen leaves the moved-aside file behind; it must not run
	// when the context is canceled while Recreate waits for the barrier.
	s.recreateReopen = func(ctx context.Context, path, writer string) (*dbStore, error) {
		return openSQLiteFile(context.Background(), path, writer)
	}

	s.recreateMu.RLock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Recreate(ctx) }()

	// Wait until Recreate has passed its entry check and is blocked on the
	// write-side barrier: a pending writer blocks a fresh read lock, so
	// TryRLock returning false means the goroutine reached the barrier.
	for s.recreateMu.TryRLock() {
		s.recreateMu.RUnlock()
		runtime.Gosched()
	}

	cancel()
	s.recreateMu.RUnlock()

	err = <-done
	require.ErrorIs(t, err, context.Canceled)

	aside, err := filepath.Glob(path + ".bad.*")
	require.NoError(t, err)
	require.Empty(t, aside)

	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, found)
}

// Test flow:
// 1. Open a store and commit height 1.
// 2. Inject a reopen failure and call Recreate: the file moves aside, then comes back to the path.
// 3. Force a fresh pool connection and resolve block 1 through the restored file.
func TestHostEventStore_FailedRecreateKeepsPathOnTheCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	s, err := openSQLiteStore(path, "writer-failed-recreate")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	_, err = s.AppendHeight(t.Context(), 1, 1, []apiconfig.HostEvent{blockOnly(1, 1)}, at(s, 1, 0))
	require.NoError(t, err)

	s.recreateReopen = func(context.Context, string, string) (*dbStore, error) {
		return nil, errors.New("injected reopen failure")
	}
	err = s.Recreate(t.Context())
	require.Error(t, err)

	s.db.SetMaxIdleConns(0)
	_, found, _, err := s.ResolveBlock(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, found)
}

// Test flow:
// 1. In a temp dir, for seven iterations write a distinct marker payload at path plus its -wal and -shm sidecars, then move it aside.
// 2. After the loop the oldest move-aside group is gone and the newest five groups and the in-flight aside remain, main and sidecars alike, each main aside still carrying its own marker.
// 3. No -wal or -shm sidecar remains whose main aside was removed.
func TestMoveCorruptSQLite_KeepsTheNewestAsides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	var inFlight string
	for i := range 7 {
		require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("aside-%d", i)), 0o600))
		require.NoError(t, os.WriteFile(path+"-wal", []byte("x"), 0o600))
		require.NoError(t, os.WriteFile(path+"-shm", []byte("x"), 0o600))
		aside, err := moveCorruptSQLite(path)
		require.NoError(t, err)
		inFlight = aside
	}

	all, err := filepath.Glob(path + ".bad.*")
	require.NoError(t, err)
	mains := make(map[string]struct{})
	for _, name := range all {
		suffix := strings.TrimPrefix(name, path+".bad.")
		if !strings.HasSuffix(suffix, "-wal") && !strings.HasSuffix(suffix, "-shm") {
			mains[name] = struct{}{}
		}
	}
	require.LessOrEqual(t, len(mains), corruptAsideRetention+1)
	for _, name := range all {
		suffix := strings.TrimPrefix(name, path+".bad.")
		if strings.HasSuffix(suffix, "-wal") || strings.HasSuffix(suffix, "-shm") {
			base := strings.TrimSuffix(strings.TrimSuffix(suffix, "-wal"), "-shm")
			require.Contains(t, mains, path+".bad."+base, "sidecar without its main aside")
		}
	}

	// The oldest group (aside-0) is pruned; the newest five (aside-1..aside-5) and the in-flight aside survive.
	require.Contains(t, mains, inFlight, "the in-flight aside was pruned")
	survivors := make(map[string]bool, len(mains))
	for name := range mains {
		payload, err := os.ReadFile(name)
		require.NoError(t, err)
		survivors[string(payload)] = true
	}
	require.False(t, survivors["aside-0"], "the oldest move-aside group was not pruned")
	for i := 1; i <= corruptAsideRetention; i++ {
		require.True(t, survivors[fmt.Sprintf("aside-%d", i)], "newest move-aside group aside-%d is missing", i)
	}
}

// Test flow:
// 1. Write the main file and its -wal and -shm sidecars with mode 0o644, then move them aside.
// 2. Every aside file (main and both sidecars) is owner-only: os.Stat reports mode 0o600.
func TestMoveCorruptSQLite_AsidesAreOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	require.NoError(t, os.WriteFile(path, []byte("db"), 0o644))
	require.NoError(t, os.WriteFile(path+"-wal", []byte("wal"), 0o644))
	require.NoError(t, os.WriteFile(path+"-shm", []byte("shm"), 0o644))

	aside, err := moveCorruptSQLite(path)
	require.NoError(t, err)

	for _, name := range []string{aside, aside + "-wal", aside + "-shm"} {
		info, err := os.Stat(name)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "%s must be owner-only", name)
	}
}

// Test flow:
// 1. In a temp dir, create five main asides with suffixes far in the future, each with a -wal sidecar.
// 2. Write a small main file at path, then move it aside.
// 3. The aside the move returned still exists: the prune never removes the in-flight aside even when the future asides outrank it on the wall clock.
func TestMoveCorruptSQLite_ProtectsTheInFlightAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	for i := range 5 {
		suffix := strconv.FormatInt(math.MaxInt64-int64(i), 10)
		require.NoError(t, os.WriteFile(path+".bad."+suffix, []byte("x"), 0o600))
		require.NoError(t, os.WriteFile(path+".bad."+suffix+"-wal", []byte("x"), 0o600))
	}
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	aside, err := moveCorruptSQLite(path)
	require.NoError(t, err)
	_, err = os.Stat(aside)
	require.NoError(t, err, "the in-flight aside was pruned")
}

// Test flow:
// 1. In a temp subdirectory whose name contains an unmatched `[`, create six future-dated main asides and a small main file at the store path.
// 2. Move the store aside once; the returned aside still exists.
// 3. The prune reads the directory by name, so the unmatched `[` is inert: the oldest future aside is removed and the newest five plus the in-flight aside remain.
func TestMoveCorruptSQLite_PrunesWithMetacharacterPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir[")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, hostEventDBFile)
	for i := range 6 {
		suffix := strconv.FormatInt(math.MaxInt64-int64(i), 10)
		require.NoError(t, os.WriteFile(path+".bad."+suffix, []byte("x"), 0o600))
	}
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))

	aside, err := moveCorruptSQLite(path)
	require.NoError(t, err)
	_, err = os.Stat(aside)
	require.NoError(t, err, "the in-flight aside was pruned")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	base := filepath.Base(path)
	mains := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base+".bad.") {
			continue
		}
		if strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm") {
			continue
		}
		mains++
	}
	require.LessOrEqual(t, mains, corruptAsideRetention+1, "too many main asides remain")
}

// Test flow:
//  1. Write the main file and its -wal sidecar, then pre-create a non-empty
//     directory at the -wal aside destination so that rename fails.
//  2. moveCorruptSQLite moves the sidecar first and fails on it, leaving the
//     main file and the -wal sidecar in place.
func TestMoveCorruptSQLite_SidecarFailureLeavesThePathIntact(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(path+"-wal", []byte("x"), 0o600))

	original := asideName
	asideName = func(string) string { return path + ".bad.collide" }
	t.Cleanup(func() { asideName = original })

	require.NoError(t, os.MkdirAll(path+".bad.collide-wal", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path+".bad.collide-wal", "occupied"), []byte("x"), 0o600))

	_, err := moveCorruptSQLite(path)
	require.Error(t, err)

	_, err = os.Stat(path)
	require.NoError(t, err, "the main file must stay at its path when the sidecar move fails")
	_, err = os.Stat(path + "-wal")
	require.NoError(t, err, "the -wal sidecar must stay at its path")
}

// Test flow:
//  1. Write the main file and both -wal and -shm sidecars, then pre-create a
//     non-empty directory at the -shm aside destination.
//  2. moveCorruptSQLite moves the -wal sidecar aside first, fails on the -shm
//     rename, and restores the already-moved -wal back to its path: the call
//     errors, the main file stays in place, the -wal sidecar returns, and no
//     move-aside file remains beside the path.
func TestMoveCorruptSQLite_RestoresAlreadyMovedSidecars(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(path+"-wal", []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(path+"-shm", []byte("x"), 0o600))

	aside := filepath.Join(dir, "aside")
	original := asideName
	asideName = func(string) string { return aside }
	t.Cleanup(func() { asideName = original })

	require.NoError(t, os.MkdirAll(aside+"-shm", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(aside+"-shm", "occupied"), []byte("x"), 0o600))

	_, err := moveCorruptSQLite(path)
	require.Error(t, err)

	_, err = os.Stat(path)
	require.NoError(t, err, "the main file must stay at its path when a sidecar move fails")
	_, err = os.Stat(path + "-wal")
	require.NoError(t, err, "the already-moved -wal sidecar must come back when a later sidecar move fails")
	_, err = os.Stat(aside + "-wal")
	require.True(t, os.IsNotExist(err), "the moved -wal aside must be renamed back, not left behind")
	asideFiles, err := filepath.Glob(path + ".bad.*")
	require.NoError(t, err)
	require.Empty(t, asideFiles, "no move-aside file may remain beside the path")
}

// Test flow:
//  1. Write a store file at path and move it aside, so the aside carries real content.
//  2. Create a directory at path so the rename back of the aside main file fails deterministically.
//  3. restoreCorruptSQLite reports the failed restore: the returned error names the path that did not come back.
func TestRestoreCorruptSQLite_ReportsAFailedRestore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hostEventDBFile)
	require.NoError(t, os.WriteFile(path, []byte("store"), 0o600))

	aside, err := moveCorruptSQLite(path)
	require.NoError(t, err)

	require.NoError(t, os.MkdirAll(path, 0o700))

	err = restoreCorruptSQLite(path, aside)
	require.Error(t, err)
	require.ErrorContains(t, err, path)
}

// corruptSQLitePage overwrites one database page past its 8-byte B-tree header,
// so every cell pointer and cell in it is destroyed. The page size comes from
// the file header (bytes 16–17, big-endian; 1 means 65536).
func corruptSQLitePage(t *testing.T, path string, rootpage int64) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	pageSize := int(binary.BigEndian.Uint16(raw[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	start := (rootpage - 1) * int64(pageSize)
	require.GreaterOrEqual(t, len(raw), int(start)+pageSize)
	page := make([]byte, pageSize)
	copy(page, raw[start:int(start)+pageSize])
	for i := 8; i < pageSize; i++ {
		page[i] = 0xFF
	}
	copy(raw[int(start):int(start)+pageSize], page)
	require.NoError(t, os.WriteFile(path, raw, 0o644))
}
