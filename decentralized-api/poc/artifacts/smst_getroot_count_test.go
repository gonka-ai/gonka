package artifacts

import "testing"

// pinRootCountDisagree forces the live tree's hashed count away from leafCount.
// Tests in this package can mutate the unexported node so GetRoot returns a
// count that recover already refuses.
func pinRootCountDisagree(t *testing.T, store *SMSTArtifactStore) {
	t.Helper()
	if store.smst == nil || store.smst.root == nil {
		t.Fatal("live tree has no root to pin")
	}
	store.smst.root.count = store.smst.leafCount + 1
}

func TestSMSTGetRootCountMismatchRefusesPublish(t *testing.T) {
	store, err := OpenSMST(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, n := range []int32{1, 2, 3} {
		if err := store.AddWithNode(n, []byte("vector"), "node"); err != nil {
			t.Fatal(err)
		}
	}
	pinRootCountDisagree(t, store)

	if err := store.Flush(); err == nil {
		t.Fatal("Flush published a root whose hashed count disagrees with leafCount")
	}
	count, _, _, snapErr := store.GetFlushedSnapshot()
	if snapErr == nil && count != 0 {
		t.Fatalf("mismatched root was published at count %d", count)
	}
}

func TestSMSTGetRootCountMismatchRefusesGetRootAt(t *testing.T) {
	store, err := OpenSMST(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, n := range []int32{1, 2, 3} {
		if err := store.AddWithNode(n, []byte("vector"), "node"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}

	count := store.Count()
	pinRootCountDisagree(t, store)

	if _, err := store.GetRootAt(count); err == nil {
		t.Fatal("GetRootAt served a live root whose hashed count disagrees with leafCount")
	}
}

func TestSMSTGetRootCountMismatchRefusesUnhashedGetRootAt(t *testing.T) {
	store, err := OpenSMST(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, n := range []int32{1, 2, 3} {
		if err := store.AddWithNode(n, []byte("vector"), "node"); err != nil {
			t.Fatal(err)
		}
	}
	pinRootCountDisagree(t, store)

	if _, err := store.GetRootAt(store.Count()); err == nil {
		t.Fatal("GetRootAt served an unhashed live root whose hashed count disagrees with leafCount")
	}
}
