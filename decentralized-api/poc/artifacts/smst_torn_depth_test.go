package artifacts

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	tornDepthRAMLimit   = 1_000_000
	tornDepthPagedLimit = 50
)

// tornDepthStore writes flushes at counts 100, 200 and 300, closes the store,
// and turns the depth of the selected journal lines into a JSON string. It
// returns the directory and the root of each flush.
func tornDepthStore(t *testing.T, limit uint32, lines ...int) (string, [][]byte) {
	t.Helper()
	dir := t.TempDir()
	s := openSMSTWithRAMLimit(t, dir, limit)
	roots := fillStore(t, s, 300, 100)
	if s.spilled != (limit == tornDepthPagedLimit) {
		t.Fatalf("spilled=%v with leaf limit %d", s.spilled, limit)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "flushed_roots.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	journal := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(journal) != 3 {
		t.Fatalf("journal has %d lines, want 3", len(journal))
	}
	for _, i := range lines {
		torn := strings.Replace(journal[i], `"depth":24`, `"depth":"24"`, 1)
		if torn == journal[i] {
			t.Fatalf("journal line %d has no depth 24: %s", i, journal[i])
		}
		journal[i] = torn
	}
	if err := os.WriteFile(path, []byte(strings.Join(journal, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return dir, roots
}

func forEachTornDepthStore(t *testing.T, run func(t *testing.T, limit uint32)) {
	t.Helper()
	t.Run("ram", func(t *testing.T) { run(t, tornDepthRAMLimit) })
	t.Run("paged", func(t *testing.T) { run(t, tornDepthPagedLimit) })
}

func requireOpenRefused(t *testing.T, dir, want string) {
	t.Helper()
	s, err := OpenSMST(dir)
	if err == nil {
		count := s.Count()
		s.Close()
		t.Fatalf("OpenSMST opened at count %d, want refusal", count)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("OpenSMST: %v, want %q", err, want)
	}
}

// Every line is torn and the distribution history is gone, so the torn lines
// are the only record of the committed counts. All of them must stay provable,
// and the journal must be repaired once.
func TestSMSTTornDepthKeepsCommittedCounts(t *testing.T) {
	forEachTornDepthStore(t, func(t *testing.T, limit uint32) {
		dir, roots := tornDepthStore(t, limit, 0, 1, 2)
		if err := os.Truncate(filepath.Join(dir, "distributions.jsonl"), 0); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "flushed_roots.jsonl")

		var repaired []byte
		for open := 1; open <= 2; open++ {
			s, err := OpenSMST(dir)
			if err != nil {
				t.Fatalf("open %d: %v", open, err)
			}
			for i, count := range []uint32{100, 200, 300} {
				root, err := s.GetRootAt(count)
				if err != nil || !bytes.Equal(root, roots[i]) {
					t.Fatalf("open %d: GetRootAt(%d) = %x, %v; want %x", open, count, root, err, roots[i])
				}
				if _, err := s.GetArtifactsAndProofs([]uint32{0}, count); err != nil {
					t.Fatalf("open %d: proof at %d: %v", open, count, err)
				}
				if depth := s.flushedRoots[count].depth; depth != smstDefaultDepth {
					t.Fatalf("open %d: depth at %d = %d, want %d", open, count, depth, smstDefaultDepth)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := bytes.Count(data, []byte(`"depth":24`)); got != 3 {
				t.Fatalf("open %d: %d repaired lines, want 3:\n%s", open, got, data)
			}
			if open == 1 {
				repaired = data
			} else if !bytes.Equal(repaired, data) {
				t.Fatalf("second open changed the journal:\n%s", data)
			}
		}
	})
}

func TestSMSTTornDepthRefusesMissingData(t *testing.T) {
	t.Run("ram", func(t *testing.T) {
		dir, _ := tornDepthStore(t, tornDepthRAMLimit, 0, 1, 2)
		if err := os.Truncate(filepath.Join(dir, "artifacts.data"), 0); err != nil {
			t.Fatal(err)
		}
		requireOpenRefused(t, dir, "flushed snapshots exist without artifact data")
	})
	t.Run("paged", func(t *testing.T) {
		dir, _ := tornDepthStore(t, tornDepthPagedLimit, 0, 1, 2)
		if err := os.Truncate(filepath.Join(dir, "artifacts.data"), 0); err != nil {
			t.Fatal(err)
		}
		requireOpenRefused(t, dir, "paged historical count 0 != requested 100")
	})
}

// The torn line is the newest commitment and the data stops before it.
func TestSMSTTornDepthRefusesShortData(t *testing.T) {
	dir, _ := tornDepthStore(t, tornDepthRAMLimit, 2)
	path := filepath.Join(dir, "artifacts.data")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()/3*2); err != nil {
		t.Fatal(err)
	}
	requireOpenRefused(t, dir, "committed count 300 exceeds recovered count 200")
}

// A torn line's root is still checked against the replayed artifacts, and a
// line whose count or root is also unusable cannot be repaired.
func TestSMSTTornDepthRefusesUnusableCountOrRoot(t *testing.T) {
	root := strings.Repeat("00", 32)
	for name, tc := range map[string]struct{ line, want string }{
		"wrong root":    {`{"count":300,"root":"` + root + `","depth":"24"}`, "flushed snapshot mismatch at count 300"},
		"missing count": {`{"root":"` + root + `","depth":"24"}`, "invalid persisted depth at root record 1"},
		"short root":    {`{"count":300,"root":"00","depth":"24"}`, "invalid persisted depth at root record 1"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := tornDepthStore(t, tornDepthRAMLimit)
			path := filepath.Join(dir, "flushed_roots.jsonl")
			if err := os.WriteFile(path, []byte(tc.line+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
			requireOpenRefused(t, dir, tc.want)
		})
	}
}
