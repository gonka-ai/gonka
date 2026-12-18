package session

import (
	"errors"
	"time"

	devshardpkg "devshard"
	"devshard/bridge"
	devshardbridge "devshard/cmd/devshardd/bridge"
	"devshard/storage"
	"devshard/transport/rpcserver"
)

const (
	maxSettledEscrowMarks   = 4 * maxEscrowLookupCache
	maxConcurrentOwnerReads = 16
)

type creatorHint struct {
	addr  string
	epoch uint64
}

type ownerFacts struct {
	known      bool
	creator    string
	epoch      uint64
	servedHere bool
	settled    bool
}

func (m *HostManager) chatOwnerVerdict(escrowID, peer string) rpcserver.ChatOwnerVerdict {
	if devshardpkg.ValidateEscrowID(escrowID) != nil {
		return rpcserver.ChatOwnerNo
	}
	now := time.Now()
	failure := m.cachedResolutionFailure(escrowID, now)
	facts := m.ownerFacts(escrowID, now)
	if !facts.known && !facts.settled {
		facts = m.storedOwnerFacts(escrowID, now)
	}
	if errors.Is(failure, bridge.ErrEscrowSettled) {
		facts.settled = true
	}
	return decideOwner(facts, peer, m.retentionFloor(), isPermanentResolutionFailure(failure))
}

func decideOwner(f ownerFacts, peer string, floor uint64, bindFails bool) rpcserver.ChatOwnerVerdict {
	switch {
	case f.settled, !f.known, f.creator == "":
		return rpcserver.ChatOwnerStranger
	case f.creator != peer:
		return rpcserver.ChatOwnerNo
	case !f.servedHere, f.epoch < floor, bindFails:
		return rpcserver.ChatOwnerStranger
	default:
		return rpcserver.ChatOwnerYes
	}
}

func (m *HostManager) ownerFacts(escrowID string, now time.Time) ownerFacts {
	if srv, ok := m.existingServer(escrowID); ok {
		return ownerFacts{known: true, creator: srv.OwnerAddress(), epoch: srv.Host().EpochID(), servedHere: true}
	}
	m.escrowLookupMu.Lock()
	_, settled := m.settledEscrows[escrowID]
	hint, hasHint := m.escrowCreators[escrowID]
	var roster *bridge.EscrowInfo
	if entry := m.rosterEscrows[escrowID]; entry != nil && entry.info != nil {
		roster = cloneEscrowInfo(entry.info)
	}
	m.escrowLookupMu.Unlock()
	switch {
	case settled, roster != nil && roster.Settled:
		return ownerFacts{settled: true}
	case hasHint:
		return ownerFacts{known: true, creator: hint.addr, epoch: hint.epoch, servedHere: true}
	case roster != nil:
		return factsFromInfo(roster, m.hostInSlots(roster.Slots))
	}
	if info, err, ok := m.cachedEscrowLookup(escrowID, now); ok && err == nil && info != nil {
		return factsFromInfo(info, m.hostInSlots(info.Slots))
	}
	return ownerFacts{}
}

func (m *HostManager) storedOwnerFacts(escrowID string, now time.Time) ownerFacts {
	if m.store == nil {
		return ownerFacts{}
	}
	if m.ownerReads.Add(1) > maxConcurrentOwnerReads {
		m.ownerReads.Add(-1)
		return ownerFacts{}
	}
	cached, err := m.store.GetEscrowCache(escrowID)
	m.ownerReads.Add(-1)
	if err != nil || !storage.EscrowCacheFresh(cached, now) {
		return ownerFacts{}
	}
	info := devshardbridge.EscrowInfoFromCache(cached)
	m.NoteEscrowCreator(info)
	return factsFromInfo(info, m.hostInSlots(info.Slots))
}

func factsFromInfo(info *bridge.EscrowInfo, servedHere bool) ownerFacts {
	if info.Settled {
		return ownerFacts{settled: true}
	}
	return ownerFacts{known: true, creator: info.CreatorAddress, epoch: info.EpochID, servedHere: servedHere}
}

func (m *HostManager) retentionFloor() uint64 {
	pruned := m.pruneCutoff()
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	return max(pruned, m.creatorCutoff)
}

func (m *HostManager) hostInSlots(slots []string) bool {
	host := m.hostRPCAddress()
	if host == "" {
		return false
	}
	for _, s := range slots {
		if s == host {
			return true
		}
	}
	return false
}

func (m *HostManager) dropCreatorsBeforeLocked(cutoff uint64) {
	if cutoff > m.creatorCutoff {
		m.creatorCutoff = cutoff
	}
	for id, hint := range m.escrowCreators {
		if hint.epoch < m.creatorCutoff {
			delete(m.escrowCreators, id)
		}
	}
}

func (m *HostManager) NoteEscrowCreator(info *bridge.EscrowInfo) {
	if m == nil || info == nil || info.Settled || info.EscrowID == "" || info.CreatorAddress == "" || !m.hostInSlots(info.Slots) {
		return
	}
	pruned := m.pruneCutoff()
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	if _, settled := m.settledEscrows[info.EscrowID]; settled || info.EpochID < max(pruned, m.creatorCutoff) {
		return
	}
	if m.escrowCreators == nil {
		m.escrowCreators = make(map[string]creatorHint)
	}
	if _, exists := m.escrowCreators[info.EscrowID]; !exists && len(m.escrowCreators) >= maxEscrowLookupCache {
		for id := range m.escrowCreators {
			delete(m.escrowCreators, id)
			break
		}
	}
	m.escrowCreators[info.EscrowID] = creatorHint{addr: info.CreatorAddress, epoch: info.EpochID}
}

func (m *HostManager) markEscrowSettled(escrowID string) {
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	delete(m.escrowCreators, escrowID)
	if entry := m.rosterEscrows[escrowID]; entry != nil && entry.info != nil {
		info := cloneEscrowInfo(entry.info)
		info.Settled = true
		entry.info = info
	}
	if e, ok := m.escrowLookups[escrowID]; ok && e.info != nil {
		info := cloneEscrowInfo(e.info)
		info.Settled = true
		e.info = info
		m.escrowLookups[escrowID] = e
	}
	if m.settledEscrows == nil {
		m.settledEscrows = make(map[string]struct{})
	}
	if _, exists := m.settledEscrows[escrowID]; exists {
		return
	}
	for len(m.settledOrder) >= maxSettledEscrowMarks {
		delete(m.settledEscrows, m.settledOrder[0])
		m.settledOrder = m.settledOrder[1:]
	}
	m.settledEscrows[escrowID] = struct{}{}
	m.settledOrder = append(m.settledOrder, escrowID)
}
