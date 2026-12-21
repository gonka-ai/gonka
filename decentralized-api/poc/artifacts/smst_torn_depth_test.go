package artifacts

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSMSTTornDepthTypeErrorRepairsFromReplay appends a last journal line whose
// depth field is a JSON type error after a three-artifact flush. OpenSMST must
// open and recover depth 24 from artifact replay (D5 o1).
//
// The review's proving payload `"depth":2x4` is invalid JSON syntax, not an
// UnmarshalTypeError; recoverFlushedRoots already warn+skips that line. This
// test uses `"depth":"24"`, which E11 confirmed is Field=="depth".
func TestSMSTTornDepthTypeErrorRepairsFromReplay(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSMST(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int32{1, 2, 3} {
		if err := s.AddWithNode(n, []byte("vector"), "node"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	count, root, depth, err := s.GetFlushedSnapshot()
	if err != nil || count != 3 || depth != smstDefaultDepth {
		t.Fatalf("pre-close tuple count=%d depth=%d: %v", count, depth, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "flushed_roots.jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("{\"count\":3,\"root\":\"%s\",\"depth\":\"24\"}\n", hex.EncodeToString(root))
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenSMST(dir)
	if err != nil {
		t.Fatalf("OpenSMST: %v", err)
	}
	defer reopened.Close()

	gotCount, gotRoot, gotDepth, err := reopened.GetFlushedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if gotCount != 3 || gotDepth != smstDefaultDepth {
		t.Fatalf("recovered tuple count=%d depth=%d, want 3/%d", gotCount, gotDepth, smstDefaultDepth)
	}
	if !bytes.Equal(gotRoot, root) {
		t.Fatal("recovered root mismatch")
	}
}

// TestSMSTTornDepthTypeErrorBackfillRepair replaces the last journal line with
// a depth type error so recover must skip it and backfill the replayed depth.
func TestSMSTTornDepthTypeErrorBackfillRepair(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSMST(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int32{1, 2, 3} {
		if err := s.AddWithNode(n, []byte("vector"), "node"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	_, root, _, err := s.GetFlushedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "flushed_roots.jsonl")
	line := fmt.Sprintf("{\"count\":3,\"root\":\"%s\",\"depth\":\"24\"}\n", hex.EncodeToString(root))
	if err := os.WriteFile(path, []byte(line), 0644); err != nil {
		t.Fatal(err)
	}

	before := flushedRootTornDepthRepairs.Load()
	reopened, err := OpenSMST(dir)
	if err != nil {
		t.Fatalf("OpenSMST: %v", err)
	}
	defer reopened.Close()

	gotCount, gotRoot, gotDepth, err := reopened.GetFlushedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if gotCount != 3 || gotDepth != smstDefaultDepth || !bytes.Equal(gotRoot, root) {
		t.Fatalf("recovered tuple count=%d depth=%d", gotCount, gotDepth)
	}
	if flushedRootTornDepthRepairs.Load() != before+1 {
		t.Fatalf("repair counter %d, want %d", flushedRootTornDepthRepairs.Load(), before+1)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"depth":24`)) {
		t.Fatalf("backfill did not re-append replayed depth: %s", data)
	}
}

// TestSMSTTornDepthRepairCounterIgnoresUnrelatedBackfill opens a store whose
// journal has one torn depth line whose count is not in the replay, plus one
// legacy line that backfill re-appends. The repair counter must stay put:
// the torn count was never replayed (L19).
func TestSMSTTornDepthRepairCounterIgnoresUnrelatedBackfill(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSMST(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int32{1, 2, 3} {
		if err := s.AddWithNode(n, []byte("vector"), "node"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	_, root, _, err := s.GetFlushedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "flushed_roots.jsonl")
	rootHex := hex.EncodeToString(root)
	journal := fmt.Sprintf("{\"count\":99,\"root\":\"%s\",\"depth\":\"24\"}\n{\"count\":3,\"root\":\"%s\"}\n", rootHex, rootHex)
	if err := os.WriteFile(path, []byte(journal), 0644); err != nil {
		t.Fatal(err)
	}

	before := flushedRootTornDepthRepairs.Load()
	reopened, err := OpenSMST(dir)
	if err != nil {
		t.Fatalf("OpenSMST: %v", err)
	}
	defer reopened.Close()

	gotCount, gotRoot, gotDepth, err := reopened.GetFlushedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if gotCount != 3 || gotDepth != smstDefaultDepth || !bytes.Equal(gotRoot, root) {
		t.Fatalf("recovered tuple count=%d depth=%d", gotCount, gotDepth)
	}
	if flushedRootTornDepthRepairs.Load() != before {
		t.Fatalf("repair counter %d, want %d (torn count 99 was not replayed)", flushedRootTornDepthRepairs.Load(), before)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"depth":24`)) {
		t.Fatalf("legacy backfill did not re-append replayed depth: %s", data)
	}
}

func TestSMSTPersistedDepthOutOfRangeStillFatal(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSMST(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddWithNode(1, []byte("vector"), "node"); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "flushed_roots.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte(`"depth":24`), []byte(`"depth":0`))
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	if reopened, err := OpenSMST(dir); err == nil {
		reopened.Close()
		t.Fatal("accepted depth 0")
	}
}

// TestSMSTEmptyDataTornDepthJournalRefusesOpen writes a journal whose only
// line is a depth type error onto a store with empty artifacts.data. OpenSMST
// must refuse with flushed snapshots exist without artifact data (D9 o2).
// Empty data and an empty journal still opens.
func TestSMSTEmptyDataTornDepthJournalRefusesOpen(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSMST(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	dataPath := filepath.Join(dir, "artifacts.data")
	info, err := os.Stat(dataPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("artifacts.data size %d, want 0", info.Size())
	}

	reopened, err := OpenSMST(dir)
	if err != nil {
		t.Fatalf("empty data and empty journal: OpenSMST: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "flushed_roots.jsonl")
	line := "{\"count\":1,\"root\":\"" + strings.Repeat("00", 32) + "\",\"depth\":\"24\"}\n"
	if err := os.WriteFile(path, []byte(line), 0644); err != nil {
		t.Fatal(err)
	}

	reopened, err = OpenSMST(dir)
	if err == nil {
		reopened.Close()
		t.Fatal("OpenSMST opened empty data with a torn depth journal line")
	}
	if !strings.Contains(err.Error(), "flushed snapshots exist without artifact data") {
		t.Fatalf("OpenSMST: %v", err)
	}
}
