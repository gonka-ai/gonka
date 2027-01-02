package heightsync

import (
	"sync"
	"time"
)

type peerTip struct {
	height uint64
	at     time.Time
}

type PeerSeen struct {
	mu        sync.Mutex
	slotsNum  uint32
	freshness time.Duration
	tips      map[uint32]peerTip
}

func NewPeerSeen(slotsNum uint32, freshness time.Duration) *PeerSeen {
	if slotsNum == 0 {
		slotsNum = 1
	}
	if freshness <= 0 {
		freshness = DefaultOriginatorFreshness
	}
	return &PeerSeen{
		slotsNum:  slotsNum,
		freshness: freshness,
		tips:      make(map[uint32]peerTip),
	}
}

// See devshard/docs/height-sync-implementation.md#peer-seen-bitmap.
func (p *PeerSeen) MarkFresh(slot uint32, h uint64, at time.Time) {
	if p == nil || slot >= p.slotsNum {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tips[slot] = peerTip{height: h, at: at}
}

func (p *PeerSeen) Has(slot uint32, now time.Time) bool {
	if p == nil {
		return false
	}
	b := p.BytesAt(now)
	i := int(slot / 8)
	if i >= len(b) {
		return false
	}
	return b[i]&(1<<(slot%8)) != 0
}

func (p *PeerSeen) Height(slot uint32) uint64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tips[slot].height
}

func (p *PeerSeen) Bytes() []byte {
	return p.BytesAt(time.Now())
}

func (p *PeerSeen) BytesAt(now time.Time) []byte {
	if p == nil {
		return nil
	}
	nbytes := (int(p.slotsNum) + 7) / 8
	out := make([]byte, nbytes)
	p.mu.Lock()
	pop := 0
	for slot, tip := range p.tips {
		if now.Sub(tip.at) > p.freshness {
			delete(p.tips, slot)
			continue
		}
		out[slot/8] |= 1 << (slot % 8)
		pop++
	}
	p.mu.Unlock()
	SetPeerSeenSlots(pop)
	return out
}
