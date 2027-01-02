package transport

import (
	"sync"
)

const (
	PeerRPCPathJSON = "json"
	PeerRPCPathH2   = "h2"
)

type PeerRPCAdoptionSink interface {
	IncEscrowSession(path string)
	SetHostRPC(peer, mode string, on bool)
	DeleteHostRPC(peer, mode string)
}

type PeerRPCAdoption struct {
	mu    sync.Mutex
	ready map[string]map[string]struct{}
	bound map[string]map[string]struct{}
	hosts map[string]int
	sink  PeerRPCAdoptionSink
}

func NewPeerRPCAdoption(sink PeerRPCAdoptionSink) *PeerRPCAdoption {
	return &PeerRPCAdoption{
		ready: make(map[string]map[string]struct{}),
		bound: make(map[string]map[string]struct{}),
		hosts: make(map[string]int),
		sink:  sink,
	}
}

func (a *PeerRPCAdoption) peerReadyLocked(peer string) bool {
	return len(a.ready[peer]) > 0
}

func (a *PeerRPCAdoption) SetPeerConnReady(peer string, ready bool) {
	a.setConnReady(peer, peer, ready)
}

func (a *PeerRPCAdoption) setConnReady(peer, connID string, ready bool) {
	if a == nil || peer == "" {
		return
	}
	if connID == "" {
		connID = peer
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := a.ready[peer]
	if ready {
		if ids == nil {
			ids = make(map[string]struct{})
			a.ready[peer] = ids
		}
		ids[connID] = struct{}{}
		if a.sink == nil {
			return
		}
		a.sink.SetHostRPC(peer, PeerRPCPathH2, true)
		a.sink.SetHostRPC(peer, PeerRPCPathJSON, false)
		return
	}
	if ids != nil {
		delete(ids, connID)
		if len(ids) == 0 {
			delete(a.ready, peer)
		}
	}
	if a.peerReadyLocked(peer) {
		return
	}
	if a.hosts[peer] > 0 {
		if a.sink != nil {
			a.sink.SetHostRPC(peer, PeerRPCPathH2, false)
			a.sink.SetHostRPC(peer, PeerRPCPathJSON, true)
		}
		return
	}
	a.deleteIdleHostLocked(peer)
}

func (a *PeerRPCAdoption) BindEscrow(escrowID, peer string) {
	if a == nil || escrowID == "" || peer == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	peers := a.bound[escrowID]
	if _, ok := peers[peer]; ok {
		return
	}
	if peers == nil {
		peers = make(map[string]struct{})
		a.bound[escrowID] = peers
	}
	peers[peer] = struct{}{}
	a.hosts[peer]++
	path := PeerRPCPathJSON
	if a.peerReadyLocked(peer) {
		path = PeerRPCPathH2
	}
	if a.sink != nil {
		a.sink.IncEscrowSession(path)
		if !a.peerReadyLocked(peer) {
			a.sink.SetHostRPC(peer, PeerRPCPathJSON, true)
		}
	}
}

func (a *PeerRPCAdoption) BindEscrowHosts(escrowID string, peers []string) {
	seen := make(map[string]struct{}, len(peers))
	for _, peer := range peers {
		if peer == "" {
			continue
		}
		if _, ok := seen[peer]; ok {
			continue
		}
		seen[peer] = struct{}{}
		a.BindEscrow(escrowID, peer)
	}
}

func (a *PeerRPCAdoption) ReleaseEscrow(escrowID string) {
	if a == nil || escrowID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	peers := a.bound[escrowID]
	if len(peers) == 0 {
		delete(a.bound, escrowID)
		return
	}
	delete(a.bound, escrowID)
	for peer := range peers {
		a.hosts[peer]--
		if a.hosts[peer] > 0 {
			continue
		}
		delete(a.hosts, peer)
		if a.peerReadyLocked(peer) {
			if a.sink != nil {
				a.sink.DeleteHostRPC(peer, PeerRPCPathJSON)
			}
			continue
		}
		a.deleteIdleHostLocked(peer)
	}
}

func (a *PeerRPCAdoption) deleteIdleHostLocked(peer string) {
	delete(a.ready, peer)
	if a.sink == nil {
		return
	}
	a.sink.DeleteHostRPC(peer, PeerRPCPathH2)
	a.sink.DeleteHostRPC(peer, PeerRPCPathJSON)
}
