package heightsync

import "sync"

const (
	AnchorKindCadence   = "cadence"
	AnchorKindHeartbeat = "heartbeat"
	AnchorKindForced    = "forced"
	AnchorKindResponse  = "response"

	defaultSealedRetain  = 32
	openBucketsPerRetain = 4
	minOpenBuckets       = 64
)

var anchorHistogramBounds = []float64{0, 1, 2, 3, 4, 6, 8, 12, 16}

// See devshard/docs/height-sync-implementation.md#anchor-tally.
type AnchorTally struct {
	mu     sync.Mutex
	dAck   uint64
	tip    uint64
	retain int

	open   map[uint64]*anchorBucket
	sealed []SealedHeightDetail
	next   uint64

	without uint64
	late    uint64
	future  uint64
	anchors histAcc
	turns   histAcc
}

type anchorBucket struct {
	kinds     map[string]int
	turnovers int
}

type histAcc struct {
	count   uint64
	sum     float64
	buckets []uint64
}

func NewAnchorTally(dAck uint64, retain int) *AnchorTally {
	if retain <= 0 {
		retain = defaultSealedRetain
	}
	return &AnchorTally{
		dAck:    dAck,
		retain:  retain,
		open:    make(map[uint64]*anchorBucket),
		sealed:  make([]SealedHeightDetail, 0, retain+1),
		anchors: histAcc{buckets: make([]uint64, len(anchorHistogramBounds))},
		turns:   histAcc{buckets: make([]uint64, len(anchorHistogramBounds))},
	}
}

func (t *AnchorTally) maxOpenLocked() int {
	n := t.retain * openBucketsPerRetain
	if n < minOpenBuckets {
		n = minOpenBuckets
	}
	return n
}

func (t *AnchorTally) dAckLocked() uint64 {
	if t.dAck == 0 {
		return 1
	}
	return t.dAck
}

func (t *AnchorTally) startLocked(tip uint64) {
	if t.next != 0 || tip == 0 {
		return
	}
	dAck := t.dAckLocked()
	start := uint64(1)
	if tip > dAck {
		start = tip - dAck
	}
	if len(t.open) > 0 {
		first := true
		var minOpen uint64
		for h := range t.open {
			if first || h < minOpen {
				minOpen = h
				first = false
			}
		}
		if minOpen > 0 {
			start = minOpen
		}
	}
	t.next = start
}

func (t *AnchorTally) refuseLateLocked(h uint64) bool {
	if t.next > 0 && h < t.next {
		t.late++
		return true
	}
	return false
}

func (t *AnchorTally) refuseFutureLocked(h uint64) bool {
	if t.tip == 0 {
		if _, open := t.open[h]; !open && len(t.open) >= t.maxOpenLocked() {
			t.future++
			return true
		}
		return false
	}
	maxH := t.tip + t.dAckLocked()
	if h > maxH {
		t.future++
		return true
	}
	return false
}

func (t *AnchorTally) pruneFutureOpenLocked() {
	if t.tip == 0 || len(t.open) == 0 {
		return
	}
	maxH := t.tip + t.dAckLocked()
	for h := range t.open {
		if h > maxH {
			delete(t.open, h)
			t.future++
		}
	}
}

func (t *AnchorTally) bucketLocked(h uint64) *anchorBucket {
	if t.open == nil {
		t.open = make(map[uint64]*anchorBucket)
	}
	b := t.open[h]
	if b == nil {
		b = &anchorBucket{kinds: make(map[string]int)}
		t.open[h] = b
	}
	return b
}

func (t *AnchorTally) Record(height uint64, kind string) {
	if t == nil || height == 0 {
		return
	}
	if kind == "" {
		kind = AnchorKindResponse
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refuseLateLocked(height) || t.refuseFutureLocked(height) {
		return
	}
	b := t.bucketLocked(height)
	b.kinds[kind]++
	t.sealLocked()
}

func (t *AnchorTally) RecordTurnover(height uint64) {
	if t == nil || height == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refuseLateLocked(height) || t.refuseFutureLocked(height) {
		return
	}
	t.bucketLocked(height).turnovers++
	t.sealLocked()
}

// See devshard/docs/height-sync-implementation.md#anchor-tally.
func (t *AnchorTally) ObserveTip(tip uint64) {
	if t == nil || tip == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if tip > t.tip {
		t.tip = tip
	}
	t.pruneFutureOpenLocked()
	t.startLocked(tip)
	t.sealLocked()
}

func (t *AnchorTally) sealLocked() {
	if t.next == 0 {
		return
	}
	dAck := t.dAckLocked()
	if t.tip <= dAck {
		return
	}
	lastSealable := t.tip - dAck
	if lastSealable < t.next {
		return
	}

	maxPerCall := uint64(t.retain)
	if maxPerCall == 0 {
		maxPerCall = defaultSealedRetain
	}
	span := lastSealable - t.next + 1
	if span > maxPerCall {
		skipEnd := lastSealable - maxPerCall + 1
		t.fastForwardLocked(skipEnd)
	}

	for h := t.next; h <= lastSealable; h++ {
		t.sealOneLocked(h)
		t.next = h + 1
	}
}

// See devshard/docs/height-sync-implementation.md#anchor-tally.
func (t *AnchorTally) fastForwardLocked(skipEnd uint64) {
	if skipEnd <= t.next {
		return
	}
	var withAnchor uint64
	for h, b := range t.open {
		if h < t.next || h >= skipEnd {
			continue
		}
		total := 0
		turnovers := 0
		if b != nil {
			turnovers = b.turnovers
			for _, n := range b.kinds {
				total += n
			}
		}
		t.anchors.observe(float64(total))
		t.turns.observe(float64(turnovers))
		delete(t.open, h)
		if total > 0 {
			withAnchor++
		}
	}
	t.without += (skipEnd - t.next) - withAnchor
	t.next = skipEnd
}

func (t *AnchorTally) sealOneLocked(h uint64) {
	b := t.open[h]
	delete(t.open, h)
	detail := SealedHeightDetail{Height: h, ByKind: map[string]int{}}
	total := 0
	if b != nil {
		detail.Turnovers = b.turnovers
		for k, n := range b.kinds {
			detail.ByKind[k] = n
			total += n
		}
	}
	if total == 0 {
		detail.Empty = true
		t.without++
	}
	t.sealed = append(t.sealed, detail)
	if len(t.sealed) > t.retain {
		n := copy(t.sealed, t.sealed[len(t.sealed)-t.retain:])
		clear(t.sealed[n:])
		t.sealed = t.sealed[:n]
	}
	t.anchors.observe(float64(total))
	t.turns.observe(float64(detail.Turnovers))
}

func (a *histAcc) observe(v float64) {
	if a.buckets == nil {
		a.buckets = make([]uint64, len(anchorHistogramBounds))
	}
	a.count++
	a.sum += v
	for i, bound := range anchorHistogramBounds {
		if v <= bound {
			a.buckets[i]++
		}
	}
}

func (a histAcc) snapshot() HistogramSnapshot {
	out := HistogramSnapshot{
		Count:   a.count,
		Sum:     a.sum,
		Buckets: make(map[float64]uint64, len(anchorHistogramBounds)),
	}
	var cum uint64
	for i, bound := range anchorHistogramBounds {
		if i < len(a.buckets) {
			cum = a.buckets[i]
		}
		out.Buckets[bound] = cum
	}
	return out
}

func (t *AnchorTally) Snapshot() (last *SealedAnchorCounts, debug []SealedHeightDetail, without, late, future uint64, anchors, turns HistogramSnapshot) {
	if t == nil {
		return nil, nil, 0, 0, 0, HistogramSnapshot{}, HistogramSnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	debug = append([]SealedHeightDetail(nil), t.sealed...)
	for i := range debug {
		if debug[i].ByKind != nil {
			cp := make(map[string]int, len(debug[i].ByKind))
			for k, v := range debug[i].ByKind {
				cp[k] = v
			}
			debug[i].ByKind = cp
		}
	}
	if n := len(t.sealed); n > 0 {
		s := t.sealed[n-1]
		last = &SealedAnchorCounts{
			Height:    s.Height,
			ByKind:    map[string]int{},
			Turnovers: s.Turnovers,
		}
		for k, v := range s.ByKind {
			last.ByKind[k] = v
		}
	}
	return last, debug, t.without, t.late, t.future, t.anchors.snapshot(), t.turns.snapshot()
}

func (t *AnchorTally) OpenLen() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.open)
}

func (t *AnchorTally) Late() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.late
}

func (t *AnchorTally) Future() uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.future
}
