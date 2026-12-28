package artifacts

import (
	"bytes"
	"strconv"
	"testing"
)

func TestGetFlushedSnapshotDepthBound(t *testing.T) {
	for _, depth := range []uint32{0, 1, 32, 33} {
		t.Run(strconv.FormatUint(uint64(depth), 10), func(t *testing.T) {
			s := openSMSTWithRAMLimit(t, t.TempDir(), 1_000_000)
			defer s.Close()
			s.mu.Lock()
			s.publishedCount = 1
			s.flushedRoots[1] = flushedSnapshot{root: bytes.Repeat([]byte{1}, 32), depth: depth}
			s.mu.Unlock()
			_, _, got, err := s.GetFlushedSnapshot()
			if depth < 1 || depth > 32 {
				if err == nil {
					t.Fatalf("depth %d: expected error, got depth %d", depth, got)
				}
				return
			}
			if err != nil || got != depth {
				t.Fatalf("depth %d: got %d err=%v", depth, got, err)
			}
		})
	}
}
