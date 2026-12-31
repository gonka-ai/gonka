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
	// doorReopenInterval matches the host's unknown-escrow cache (defaultUnknownEscrowLookupTTL in cmd/devshardd/session), so an earlier retry gets the same answer.
	doorReopenInterval = time.Minute
	// doorReopenIntervalMax caps the doubling: the host's miss budget is per address, and every connection from it shares that.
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

// isSettledDoorError picks the dead-door answer that is final: not_found may only mean the host's chain node lags.
func isSettledDoorError(err error) bool {
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeFailedPrecondition {
		return false
	}
	return ce.Meta().Get(HeaderDevshardError) == DevshardErrorEscrowSettled ||
		strings.Contains(strings.ToLower(ce.Message()), "escrow settled")
}

// isOneDoorError is a refusal about one escrow, not the host or the peer. An exhausted lookup budget is one too: a door the host already loaded needs no lookup.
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

// isHostShuttingDown is a child on its way out, which says nothing about one escrow.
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

// preferDoor aims the next !liveSession Attach at id (WaitReady's escrow).
// A killed door is not resurrected here (see reviveDoor).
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

// killDoor retires a door the host refused; reopenRefusedDoor never reopens a settled one, though reviveDoor can.
func (p *PeerConn) killDoor(id string, settled bool) {
	if p == nil || !validAttachDoorID(id) {
		return
	}
	p.doorMu.Lock()
	p.refusals[id]++
	wasSettled, dead := p.deadDoors[id]
	p.deadDoors[id] = wasSettled || settled
	// Only the reopening candidate's refusal restarts the wait, so another door cannot postpone it.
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

// reopenRefusedDoor revives the newest held door the host did not find, so a connection with no usable door is not locked out. It waits reopenInterval after that door's last refusal or the last reopening, and each reopening doubles that up to doorReopenIntervalMax.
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

// reopenTargetLocked is the newest held door refused but not settled, or "".
func (p *PeerConn) reopenTargetLocked() string {
	newest := ""
	for id, settled := range p.deadDoors {
		if !settled && p.doors[id] > 0 && newerDoor(id, newest) {
			newest = id
		}
	}
	return newest
}

// resetDoorReopenInterval returns the reopening to its shortest wait, after a successful Attach.
func (p *PeerConn) resetDoorReopenInterval() {
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	p.reopenInterval = doorReopenInterval
}

// doorKilled reports that the host itself closed door id at Attach.
func (p *PeerConn) doorKilled(id string) bool {
	if p == nil || !validAttachDoorID(id) {
		return false
	}
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	_, dead := p.deadDoors[id]
	return dead
}

// doorRefusals counts the host's dead-door answers for id, revived or not.
func (p *PeerConn) doorRefusals(id string) uint64 {
	if p == nil || !validAttachDoorID(id) {
		return 0
	}
	p.doorMu.Lock()
	defer p.doorMu.Unlock()
	return p.refusals[id]
}

// reviveDoor lets the next Attach try a killed door id again.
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

// pickDoorLocked prefers the door a caller asked for, then the newest escrow:
// older doors are likelier to be gone, and each refusal of a gone one spends the
// host's small per-IP miss budget.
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

// newerDoor orders escrow ids, canonical decimals of the chain's counter: the
// longer, else the lexically greater, is newer.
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
