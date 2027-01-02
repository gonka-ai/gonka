package heightsync

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sync"

	"devshard/signing"
)

type MarkKind string

const (
	MarkDisputeOriginator   MarkKind = "dispute_originator"
	MarkDisputeCarrier      MarkKind = "dispute_carrier"
	MarkVectorContradiction MarkKind = "vector_contradiction"
	MarkDeferredFail        MarkKind = "deferred_fail"
	MarkAdmissionDelta      MarkKind = "l5a_admission"
	MarkHeightUnbacked      MarkKind = "height_unbacked"
)

type AttributableMark struct {
	Kind        MarkKind
	Slot        uint32
	TurnStart   uint64
	Nonce       uint64
	Blob        []byte
	Sig         []byte
	EscrowID    string
	Timestamp   int64
	Detail      string
	Origin      string
	OriginNonce uint64
}

type RequestLegEvidence struct {
	Body      []byte
	Sig       []byte
	Timestamp int64
	EscrowID  string
}

func CanonicalRequestLegBytes(escrowID string, body []byte, ts int64) []byte {
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(ts))
	h := sha256.New()
	h.Write([]byte(escrowID))
	h.Write(body)
	h.Write(tsBuf[:])
	return h.Sum(nil)
}

func VerifyRequestLegOffline(verifier signing.Verifier, ev RequestLegEvidence) (string, error) {
	if verifier == nil {
		return "", fmt.Errorf("heightsync: nil verifier")
	}
	if len(ev.Sig) == 0 {
		return "", fmt.Errorf("heightsync: missing request-leg signature")
	}
	msg := CanonicalRequestLegBytes(ev.EscrowID, ev.Body, ev.Timestamp)
	addr, err := verifier.RecoverAddress(msg, ev.Sig)
	if err != nil {
		return "", fmt.Errorf("heightsync: recover request-leg address: %w", err)
	}
	return addr, nil
}

const (
	DefaultMarkLogCapacity = 1024
	MaxMarkBlobBytes       = 256
)

func VerifyRequestLegMark(verifier signing.Verifier, m AttributableMark) (string, error) {
	if verifier == nil {
		return "", fmt.Errorf("heightsync: nil verifier")
	}
	if len(m.Sig) == 0 {
		return "", fmt.Errorf("heightsync: missing request-leg signature")
	}
	if len(m.Blob) != sha256.Size {
		return "", fmt.Errorf("heightsync: request-leg mark blob must be %d-byte digest", sha256.Size)
	}
	addr, err := verifier.RecoverAddress(m.Blob, m.Sig)
	if err != nil {
		return "", fmt.Errorf("heightsync: recover request-leg address: %w", err)
	}
	return addr, nil
}

// See devshard/docs/height-sync-errors-and-disputes.md#marks-are-bounded-and-counted-once.
type MarkLog struct {
	mu    sync.Mutex
	cap   int
	start int
	size  int
	buf   []AttributableMark
}

func NewMarkLog() *MarkLog {
	return NewMarkLogCapacity(DefaultMarkLogCapacity)
}

func NewMarkLogCapacity(n int) *MarkLog {
	if n <= 0 {
		n = DefaultMarkLogCapacity
	}
	return &MarkLog{cap: n, buf: make([]AttributableMark, n)}
}

func copyMark(m AttributableMark) AttributableMark {
	m.Blob = capMarkBlob(m.Blob)
	m.Sig = append([]byte(nil), m.Sig...)
	return m
}

func capMarkBlob(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	// A longer blob is hashed, so a body chosen by the sender cannot grow the log.
	if len(b) <= MaxMarkBlobBytes {
		return append([]byte(nil), b...)
	}
	sum := sha256.Sum256(b)
	return sum[:]
}

func (l *MarkLog) Append(m AttributableMark) {
	if l == nil {
		return
	}
	m = copyMark(m)
	l.mu.Lock()
	l.appendLocked(m)
	l.mu.Unlock()
	IncMarks(string(m.Kind))
	if m.Kind == MarkAdmissionDelta {
		IncStaleStamp("l5a_admission")
	}
}

func (l *MarkLog) appendLocked(m AttributableMark) {
	if l.cap <= 0 || len(l.buf) == 0 {
		l.cap = DefaultMarkLogCapacity
		l.buf = make([]AttributableMark, l.cap)
		l.start, l.size = 0, 0
	}
	if l.size < len(l.buf) {
		idx := (l.start + l.size) % len(l.buf)
		l.buf[idx] = m
		l.size++
		return
	}
	l.buf[l.start] = m
	l.start = (l.start + 1) % len(l.buf)
}

func (l *MarkLog) AppendAll(ms []AttributableMark) {
	for _, m := range ms {
		l.Append(m)
	}
}

func (l *MarkLog) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.size
}

func (l *MarkLog) All() []AttributableMark {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.size == 0 {
		return nil
	}
	out := make([]AttributableMark, 0, l.size)
	for i := 0; i < l.size; i++ {
		idx := (l.start + i) % len(l.buf)
		out = append(out, copyMark(l.buf[idx]))
	}
	return out
}

func (l *MarkLog) HasKind(kind MarkKind) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := 0; i < l.size; i++ {
		idx := (l.start + i) % len(l.buf)
		if l.buf[idx].Kind == kind {
			return true
		}
	}
	return false
}
