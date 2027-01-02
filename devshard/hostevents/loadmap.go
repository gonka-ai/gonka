package hostevents

import (
	"sync"
	"time"

	"common/nodemanager/gen"
)

type LoadMap struct {
	mu          sync.RWMutex
	byEscrow    map[uint64]float64
	deliveredAt time.Time
}

func NewLoadMap() *LoadMap {
	return &LoadMap{byEscrow: make(map[uint64]float64)}
}

func (l *LoadMap) Replace(loads []*gen.EscrowLoad, at time.Time) {
	if l == nil {
		return
	}
	next := make(map[uint64]float64, len(loads))
	for _, e := range loads {
		if e == nil {
			continue
		}
		next[e.GetEscrowId()] = e.GetRequestsPerMin()
	}
	l.mu.Lock()
	l.byEscrow = next
	l.deliveredAt = at
	l.mu.Unlock()
}

func (l *LoadMap) Snapshot() (byEscrow map[uint64]float64, deliveredAt time.Time) {
	if l == nil {
		return nil, time.Time{}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if len(l.byEscrow) == 0 {
		return map[uint64]float64{}, l.deliveredAt
	}
	out := make(map[uint64]float64, len(l.byEscrow))
	for id, rate := range l.byEscrow {
		out[id] = rate
	}
	return out, l.deliveredAt
}
