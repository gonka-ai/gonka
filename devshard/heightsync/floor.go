package heightsync

import (
	"bytes"
	"fmt"
	"math"
	"sort"
)

// See devshard/docs/height-sync-implementation.md#a-pruned-floor-is-unknown-not-higher.
const DefaultFloorWindow = 4096

// See devshard/docs/height-sync-implementation.md#seal-and-drain-read-a-floor-that-has-settled.
const SealDrainFloorLagBlocks uint64 = 4

const SequencerSigner = ^uint32(0)

type FloorClaim struct {
	Signer uint32
	Height uint64
	Hash   []byte
	TimeMs int64
}

type FloorConfig struct {
	Window int
}

func (c FloorConfig) withDefaults() FloorConfig {
	if c.Window == 0 {
		c.Window = DefaultFloorWindow
	}
	return c
}

type floorEntry struct {
	nonce  uint64
	height uint64
	hash   []byte
	author uint32
	timeMs int64
}

type FloorPoint struct {
	Height uint64
	Hash   []byte
	Author uint32
	Nonce  uint64
	TimeMs int64
}

type FloorTimeMismatch struct {
	Height uint64
	Hash   []byte
	Kept   int64
	Got    int64
}

// See devshard/docs/height-sync-implementation.md#where-a-raise-is-judged.
type FloorIndex struct {
	entries    []floorEntry
	cfg        FloorConfig
	truncated  bool
	mismatches []FloorTimeMismatch
}

func NewFloorIndex() *FloorIndex {
	return NewFloorIndexWith(FloorConfig{})
}

func NewFloorIndexWith(cfg FloorConfig) *FloorIndex {
	return &FloorIndex{cfg: cfg.withDefaults()}
}

// See devshard/docs/height-sync-implementation.md#folding-one-diff-into-the-floor.
func (f *FloorIndex) Observe(diffNonce uint64, claims []FloorClaim) {
	if f == nil || len(claims) == 0 {
		return
	}
	f.cfg = f.cfg.withDefaults()
	f.mismatches = f.mismatches[:0]

	present := make([]FloorClaim, 0, len(claims))
	for _, c := range claims {
		if c.Height == 0 || !StampPresent(c.Hash) {
			continue
		}
		if c.Signer == SequencerSigner {
			continue
		}
		present = append(present, c)
	}
	if len(present) == 0 {
		return
	}
	sort.Slice(present, func(i, j int) bool {
		if present[i].Signer != present[j].Signer {
			return present[i].Signer < present[j].Signer
		}
		return present[i].Height < present[j].Height
	})

	cur, _, _ := f.tip()
	best := floorEntry{nonce: diffNonce, height: cur}
	for _, c := range present {
		if c.Height > best.height {
			best = floorEntry{
				nonce:  diffNonce,
				height: c.Height,
				hash:   c.Hash,
				author: c.Signer,
				timeMs: c.TimeMs,
			}
		}
	}
	if best.height > cur {
		f.appendEntry(best)
	}
	for _, c := range present {
		f.noteFloorTime(c)
	}
}

// See devshard/docs/height-sync-implementation.md#floor-time-is-first-non-zero-wins.
func (f *FloorIndex) noteFloorTime(c FloorClaim) {
	if f == nil || c.TimeMs <= 0 {
		return
	}
	for i := range f.entries {
		e := &f.entries[i]
		if e.height != c.Height || !bytes.Equal(e.hash, c.Hash) {
			continue
		}
		if e.timeMs == 0 {
			e.timeMs = c.TimeMs
			return
		}
		if e.timeMs != c.TimeMs {
			f.mismatches = append(f.mismatches, FloorTimeMismatch{
				Height: c.Height,
				Hash:   append([]byte(nil), c.Hash...),
				Kept:   e.timeMs,
				Got:    c.TimeMs,
			})
		}
		return
	}
}

func (f *FloorIndex) DrainTimeMismatches() []FloorTimeMismatch {
	if f == nil || len(f.mismatches) == 0 {
		return nil
	}
	out := append([]FloorTimeMismatch(nil), f.mismatches...)
	f.mismatches = nil
	return out
}

func (f *FloorIndex) tip() (uint64, []byte, uint32) {
	if len(f.entries) == 0 {
		return 0, nil, 0
	}
	e := f.entries[len(f.entries)-1]
	return e.height, e.hash, e.author
}

// See devshard/docs/height-sync-implementation.md#folding-one-diff-into-the-floor.
func (f *FloorIndex) appendEntry(e floorEntry) {
	e.hash = append([]byte(nil), e.hash...)
	if n := len(f.entries); n > 0 && e.nonce <= f.entries[n-1].nonce {
		e.nonce = f.entries[n-1].nonce
		f.entries[n-1] = e
		return
	}
	f.entries = append(f.entries, e)
	if len(f.entries) > f.cfg.Window {
		drop := len(f.entries) - f.cfg.Window
		f.entries = f.entries[drop:]
		f.truncated = true
	}
}

// See devshard/docs/height-sync-implementation.md#a-pruned-floor-is-unknown-not-higher.
func (f *FloorIndex) AsOf(m uint64) (height uint64, hash []byte, known bool) {
	p, known := f.PointAsOf(m)
	return p.Height, p.Hash, known
}

func (f *FloorIndex) PointBehind(m, lag uint64) (point FloorPoint, known, behind bool) {
	cur, known := f.PointAsOf(m)
	if !known {
		return FloorPoint{}, false, false
	}
	if lag == 0 {
		if cur.Height == 0 {
			return FloorPoint{}, true, false
		}
		return cur, true, true
	}
	if cur.Height <= lag || len(f.entries) == 0 {
		return FloorPoint{}, true, false
	}
	maxH := cur.Height - lag
	lo, hi := 0, len(f.entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if f.entries[mid].height <= maxH {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		if f.truncated {
			return FloorPoint{}, false, false
		}
		return FloorPoint{}, true, false
	}
	e := f.entries[lo-1]
	if e.nonce >= m || e.height > maxH {
		return FloorPoint{}, true, false
	}
	return FloorPoint{
		Height: e.height,
		Hash:   append([]byte(nil), e.hash...),
		Author: e.author,
		Nonce:  e.nonce,
		TimeMs: e.timeMs,
	}, true, true
}

func (f *FloorIndex) PointAsOf(m uint64) (FloorPoint, bool) {
	if f == nil || len(f.entries) == 0 {
		return FloorPoint{}, true
	}
	lo, hi := 0, len(f.entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if f.entries[mid].nonce < m {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		if f.truncated {
			return FloorPoint{}, false
		}
		return FloorPoint{}, true
	}
	e := f.entries[lo-1]
	return FloorPoint{Height: e.height, Hash: e.hash, Author: e.author, Nonce: e.nonce, TimeMs: e.timeMs}, true
}

func (f *FloorIndex) PointAtHeight(height uint64) (FloorPoint, bool) {
	if f == nil || height == 0 || len(f.entries) == 0 {
		return FloorPoint{}, false
	}
	lo, hi := 0, len(f.entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if f.entries[mid].height < height {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= len(f.entries) || f.entries[lo].height != height {
		return FloorPoint{}, false
	}
	e := f.entries[lo]
	return FloorPoint{Height: e.height, Hash: append([]byte(nil), e.hash...), Author: e.author, Nonce: e.nonce, TimeMs: e.timeMs}, true
}

func (f *FloorIndex) Max() (uint64, []byte) {
	if f == nil {
		return 0, nil
	}
	h, hash, _ := f.tip()
	return h, hash
}

func (f *FloorIndex) Points() []FloorPoint {
	if f == nil || len(f.entries) == 0 {
		return nil
	}
	out := make([]FloorPoint, len(f.entries))
	for i, e := range f.entries {
		out[i] = FloorPoint{
			Height: e.height,
			Hash:   append([]byte(nil), e.hash...),
			Author: e.author,
			Nonce:  e.nonce,
			TimeMs: e.timeMs,
		}
	}
	return out
}

func (f *FloorIndex) Len() int {
	if f == nil {
		return 0
	}
	return len(f.entries)
}

func (f *FloorIndex) Clone() *FloorIndex {
	if f == nil {
		return nil
	}
	return &FloorIndex{
		entries:   append([]floorEntry(nil), f.entries...),
		cfg:       f.cfg,
		truncated: f.truncated,
	}
}

func (f *FloorIndex) ApplyConfig(cfg FloorConfig) {
	if f == nil {
		return
	}
	f.cfg = cfg.withDefaults()
}

func FloorAuthorLabel(signer uint32) string {
	if signer == SequencerSigner {
		return "sequencer"
	}
	return fmt.Sprintf("slot %d", signer)
}

func addSat(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}
