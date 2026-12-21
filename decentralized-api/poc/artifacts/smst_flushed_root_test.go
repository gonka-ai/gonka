package artifacts

import "testing"

// TestMissingPublishedSnapshotReturnsError pins L15: after
// flushedRoots[publishedCount] is removed, the remaining flushed-state reader
// must return an error. GetFlushedRoot used to swallow that error and report
// (0, nil); GetFlushedSnapshot is the remaining reader.
func TestMissingPublishedSnapshotReturnsError(t *testing.T) {
	store, err := OpenSMST(t.TempDir())
	if err != nil {
		t.Fatalf("OpenSMST: %v", err)
	}
	defer store.Close()

	if err := store.AddWithNode(1, []byte{1}, "node-1"); err != nil {
		t.Fatalf("AddWithNode: %v", err)
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	store.mu.Lock()
	published := store.publishedCount
	if published == 0 {
		store.mu.Unlock()
		t.Fatal("publishedCount is 0 after flush")
	}
	if _, ok := store.flushedRoots[published]; !ok {
		store.mu.Unlock()
		t.Fatalf("flushedRoots[%d] missing before delete", published)
	}
	delete(store.flushedRoots, published)
	store.mu.Unlock()

	count, root, _, err := store.GetFlushedSnapshot()
	if err == nil {
		t.Fatalf("GetFlushedSnapshot returned count=%d root=%x err=nil after removing flushedRoots[%d]; remaining reader must return an error", count, root, published)
	}
}
