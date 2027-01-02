package transport

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"devshard/host"
)

// See devshard/docs/transport.md, "Serving peer requests".
const (
	peerLookupWait  = DefaultLazyWait
	peerLookupRetry = DefaultLazyRetry
)

var (
	ErrPeerURLMissing = errors.New("peer has no inference url")
	ErrPeerUnresolved = errors.New("executor peer client unresolved")

	errPeerClientsClosed = errors.New("peer clients closed")
)

type PeerResolver func(slot int) (HostPeerClient, error)

type peerRoster struct {
	mu      sync.Mutex
	slots   map[int]*Lazy[HostPeerClient]
	resolve PeerResolver
	closed  bool
}

func closePeer(pc HostPeerClient) {
	if pc != nil {
		pc.Close()
	}
}

func (r *peerRoster) setClients(peers map[int]HostPeerClient) {
	var slots map[int]*Lazy[HostPeerClient]
	if peers != nil {
		slots = make(map[int]*Lazy[HostPeerClient], len(peers))
		for slot, pc := range peers {
			if pc != nil {
				slots[slot] = ReadyLazy(pc, closePeer)
			}
		}
	}
	r.mu.Lock()
	old := r.slots
	r.slots = slots
	r.mu.Unlock()
	for _, l := range old {
		if _, held := l.Peek(); !held {
			l.Close()
		}
	}
}

func (s *Server) SetPeerResolver(resolve PeerResolver) {
	s.peers.mu.Lock()
	s.peers.resolve = resolve
	s.peers.mu.Unlock()
	if s.host != nil {
		s.host.SetRepairProbe(s.RepairProbe)
	}
}

func (s *Server) StartPeerLookups(slots ...int) {
	for _, slot := range slots {
		if l, _ := s.peerSlot(slot); l != nil {
			l.Start()
		}
	}
}

func (s *Server) peerSlot(slot int) (*Lazy[HostPeerClient], error) {
	r := &s.peers
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errPeerClientsClosed
	}
	if l := r.slots[slot]; l != nil {
		return l, nil
	}
	if r.resolve == nil {
		return nil, nil
	}
	if r.slots == nil {
		r.slots = make(map[int]*Lazy[HostPeerClient])
	}
	l := newPeerLazy(slot, r.resolve)
	r.slots[slot] = l
	return l, nil
}

func newPeerLazy(slot int, resolve PeerResolver) *Lazy[HostPeerClient] {
	build := func() (HostPeerClient, error) {
		pc, err := resolve(slot)
		if err == nil && pc == nil {
			err = ErrPeerURLMissing
		}
		if err != nil {
			return nil, err
		}
		return pc, nil
	}
	return NewLazy(build, closePeer, peerLookupWait, peerLookupRetry)
}

func (s *Server) peerClient(ctx context.Context, slot int) (HostPeerClient, error) {
	l, err := s.peerSlot(slot)
	if err != nil || l == nil {
		return nil, err
	}
	pc, err := l.Get(ctx)
	if errors.Is(err, ErrLazyClosed) {
		return nil, errPeerClientsClosed
	}
	return pc, err
}

func (s *Server) timeoutExecutor(ctx context.Context, slot int) (host.ExecutorClient, error) {
	pc, err := s.peerClient(ctx, slot)
	switch {
	case err == nil && pc != nil:
		return pc, nil
	case err == nil, errors.Is(err, ErrPeerURLMissing):
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: slot %d: %w", ErrPeerUnresolved, slot, err)
	}
}
