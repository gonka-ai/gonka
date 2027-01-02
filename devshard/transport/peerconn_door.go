package transport

import (
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"

	"devshard/logging"
	"devshard/transport/rpcpb/rpcpbconnect"
)

const (
	doorReopenInterval    = time.Minute
	doorReopenIntervalMax = 16 * time.Minute
)

func validAttachDoorID(id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && id != HostRPCEscrowID
}

func isDeadDoorError(err error) bool {
	if isSettledDoorError(err) {
		return true
	}
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeFailedPrecondition {
		return false
	}
	return ce.Meta().Get(HeaderDevshardError) == DevshardErrorEscrowNotFound ||
		strings.Contains(strings.ToLower(ce.Message()), "escrow is not open")
}

func isSettledDoorError(err error) bool {
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeFailedPrecondition {
		return false
	}
	return ce.Meta().Get(HeaderDevshardError) == DevshardErrorEscrowSettled ||
		strings.Contains(strings.ToLower(ce.Message()), "escrow settled")
}

func isOneDoorError(err error) bool {
	if isUnavailableWithCode(err, DevshardErrorChainUnavailable) || isEscrowLookupLimitedError(err) {
		return true
	}
	switch connect.CodeOf(err) {
	case connect.CodeFailedPrecondition:
		return !isHostShuttingDown(err)
	case connect.CodePermissionDenied, connect.CodeNotFound:
		return true
	}
	return false
}

func isHostShuttingDown(err error) bool {
	return connect.CodeOf(err) == connect.CodeFailedPrecondition && strings.Contains(err.Error(), "host shutting down")
}

func (p *PeerConn) addDoor(id string) {
	if p == nil || !validAttachDoorID(id) {
		return
	}
	p.doorMu.Lock()
	if _, dead := p.deadDoors[id]; !dead && p.doors[id] == 0 {
		p.reopenInterval = doorReopenInterval
	}
	p.doors[id]++
	p.hadDoor = true
	wake := p.pickDoorLocked(nil) != ""
	p.doorMu.Unlock()
	if wake {
		p.wakeDoors()
	}
}

// See devshard/docs/peer-connections.md, "Starting and doors".
// See devshard/docs/peer-connections.md, "Calls before a token exists".
func (p *PeerConn) preferDoor(id string) {
	if p == nil || !validAttachDoorID(id) {
		return
	}
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	if _, dead := p.deadDoors[id]; dead {
		return
	}
	p.attachDoor = id
}

func (p *PeerConn) dropDoor(id string) {
	if p == nil || !validAttachDoorID(id) {
		return
	}
	p.doorMu.Lock()
	n := p.doors[id] - 1
	if n <= 0 {
		delete(p.doors, id)
		p.forgetAuthClientLocked(id)
	} else {
		p.doors[id] = n
	}
	gone := p.pickDoorLocked(nil) == ""
	p.doorMu.Unlock()
	if gone {
		p.wakeWaiters()
	}
}

func (p *PeerConn) killDoor(id string, settled bool) {
	if p == nil || !validAttachDoorID(id) {
		return
	}
	p.doorMu.Lock()
	p.refusals[id]++
	wasSettled, dead := p.deadDoors[id]
	p.deadDoors[id] = wasSettled || settled
	if id == p.reopenTargetLocked() {
		p.reopenFrom = p.cfg.now()
	}
	if dead {
		p.doorMu.Unlock()
		return
	}
	p.forgetAuthClientLocked(id)
	gone := p.pickDoorLocked(nil) == ""
	p.doorMu.Unlock()
	logging.Warn("peer rpc attach door is gone; trying another escrow",
		"subsystem", "transport",
		"host", p.cfg.HostAddress,
		"door", id,
	)
	if gone {
		p.wakeWaiters()
	}
}

func (p *PeerConn) reopenRefusedDoor() bool {
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	now := p.cfg.now()
	if now.Before(p.reopenFrom.Add(p.reopenInterval)) {
		return false
	}
	newest := p.reopenTargetLocked()
	if newest == "" {
		return false
	}
	delete(p.deadDoors, newest)
	p.reopenFrom = now
	p.reopenInterval = min(2*p.reopenInterval, doorReopenIntervalMax)
	return true
}

func (p *PeerConn) reopenTargetLocked() string {
	newest := ""
	for id, settled := range p.deadDoors {
		if !settled && p.doors[id] > 0 && newerDoor(id, newest) {
			newest = id
		}
	}
	return newest
}

func (p *PeerConn) resetDoorReopenInterval() {
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	p.reopenInterval = doorReopenInterval
}

func (p *PeerConn) doorKilled(id string) bool {
	if p == nil || !validAttachDoorID(id) {
		return false
	}
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	_, dead := p.deadDoors[id]
	return dead
}

func (p *PeerConn) doorRefusals(id string) uint64 {
	if p == nil || !validAttachDoorID(id) {
		return 0
	}
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	return p.refusals[id]
}

// See devshard/docs/peer-connections.md, "Starting and doors".
func (p *PeerConn) reviveDoor(id string) {
	if p == nil || !validAttachDoorID(id) {
		return
	}
	p.doorMu.Lock()
	delete(p.deadDoors, id)
	if p.doors[id] > 0 {
		p.attachDoor = id
	}
	p.doorMu.Unlock()
	p.wakeDoors()
}

func (p *PeerConn) pickDoor() string {
	return p.pickDoorExcept(nil)
}

func (p *PeerConn) pickDoorExcept(skipped map[string]bool) string {
	if p == nil {
		return ""
	}
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	return p.pickDoorLocked(skipped)
}

func (p *PeerConn) hasAttachDoor() bool {
	return p.pickDoor() != ""
}

func (p *PeerConn) pickDoorLocked(skipped map[string]bool) string {
	if p.doorUsableLocked(p.attachDoor) && !skipped[p.attachDoor] {
		return p.attachDoor
	}
	newest := ""
	for id := range p.doors {
		if p.doorUsableLocked(id) && !skipped[id] && newerDoor(id, newest) {
			newest = id
		}
	}
	if !p.hadDoor && len(p.deadDoors) == 0 && validAttachDoorID(p.cfg.DoorEscrowID) && !skipped[p.cfg.DoorEscrowID] {
		return p.cfg.DoorEscrowID
	}
	return newest
}

func newerDoor(a, b string) bool {
	return len(a) > len(b) || len(a) == len(b) && a > b
}

func (p *PeerConn) doorUsableLocked(id string) bool {
	if !validAttachDoorID(id) {
		return false
	}
	if _, dead := p.deadDoors[id]; dead {
		return false
	}
	return p.doors[id] > 0
}

func (p *PeerConn) forgetAuthClientLocked(id string) {
	delete(p.authByDoor, id)
	delete(p.authByDoorGRPC, id)
}

func (p *PeerConn) doorAuthClient(escrowID string) rpcpbconnect.PeerAuthServiceClient {
	if p == nil {
		return nil
	}
	grpc := p.useGRPC()
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	cache := p.authByDoor
	if grpc {
		cache = p.authByDoorGRPC
	}
	if c := cache[escrowID]; c != nil {
		return c
	}
	var c rpcpbconnect.PeerAuthServiceClient
	if grpc {
		c = rpcpbconnect.NewPeerAuthServiceClient(p.httpFor(true), p.cfg.connectBase(escrowID), maybeGRPC(connectClientOptions(p.cfg.ReadMaxBytes), true)...)
		if p.authByDoorGRPC == nil {
			p.authByDoorGRPC = make(map[string]rpcpbconnect.PeerAuthServiceClient)
		}
		p.authByDoorGRPC[escrowID] = c
	} else {
		c = rpcpbconnect.NewPeerAuthServiceClient(p.http, p.cfg.connectBase(escrowID), connectClientOptions(p.cfg.ReadMaxBytes)...)
		if p.authByDoor == nil {
			p.authByDoor = make(map[string]rpcpbconnect.PeerAuthServiceClient)
		}
		p.authByDoor[escrowID] = c
	}
	p.doorClientsBuilt++
	return c
}
