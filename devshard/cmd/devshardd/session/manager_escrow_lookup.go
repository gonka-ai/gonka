package session

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"devshard/bridge"
	devshardbridge "devshard/cmd/devshardd/bridge"
	"devshard/storage"
)

const (
	defaultUnknownEscrowLookupTTL     = time.Minute
	defaultUnknownEscrowPerPeerPerMin = 2
	defaultUnknownEscrowFloorPerMin   = 300
	maxEscrowLookupCache              = 4096
	maxRosterPeerDecisions            = 256
	maxKnownCreators                  = 4096
)

var (
	unknownEscrowLookupTTL     = defaultUnknownEscrowLookupTTL
	unknownEscrowPerPeerPerMin = defaultUnknownEscrowPerPeerPerMin
	unknownEscrowFloorPerMin   = defaultUnknownEscrowFloorPerMin
)

type escrowLookupEntry struct {
	info      *bridge.EscrowInfo
	err       error
	expiresAt time.Time
}

type rosterEscrow struct {
	info  *bridge.EscrowInfo
	peers map[string]bool
}

var errPayloadPeerDenied = errors.New("peer is not a known participant")

var errPayloadEpochClosed = errors.New("escrow epoch is not open for payload")

// See devshard/docs/devshardd-sessions.md#lookups-of-unknown-escrows.
func (m *HostManager) fetchEscrowForBind(escrowID, peer string) (*bridge.EscrowInfo, error) {
	info, _, err := m.fetchEscrowTracked(escrowID, peer)
	return info, err
}

func (m *HostManager) fetchOwnerEscrow(escrowID, owner string) (*bridge.EscrowInfo, error) {
	if m.bridge == nil {
		return nil, fmt.Errorf("get escrow: bridge is nil")
	}
	now := time.Now()
	if info, err, ok := m.cachedEscrowLookup(escrowID, now); ok && info != nil {
		return info, err
	}
	info, err := m.bridge.GetEscrow(escrowID)
	m.rememberEscrowLookup(escrowID, info, err, now)
	if escrowLookupEligible(info, err, owner) && info.CreatorAddress == owner {
		m.noteKnownCreator(owner, now)
	}
	return info, err
}

func (m *HostManager) fetchEscrowTracked(escrowID, peer string) (*bridge.EscrowInfo, time.Time, error) {
	if m.bridge == nil {
		return nil, time.Time{}, fmt.Errorf("get escrow: bridge is nil")
	}
	now := time.Now()
	if info, err, ok := m.cachedEscrowLookup(escrowID, now); ok {
		return info, time.Time{}, err
	}
	chargedAt, err := m.chargeEscrowLookup(peer, now)
	if err != nil {
		return nil, time.Time{}, err
	}
	info, err := m.bridge.GetEscrow(escrowID)
	switch {
	case escrowLookupEligible(info, err, peer):
		m.refundEscrowLookup(peer, chargedAt)
		chargedAt = time.Time{}
		if info.CreatorAddress == peer {
			m.noteKnownCreator(peer, now)
		}
	case errors.Is(err, bridge.ErrChainUnavailable) && m.isKnownCreator(peer):
		m.refundEscrowLookup(peer, chargedAt)
		chargedAt = time.Time{}
	}
	m.rememberEscrowLookup(escrowID, info, err, now)
	return info, chargedAt, err
}

func (m *HostManager) loadRosterEscrow(escrowID, peer string) (*bridge.EscrowInfo, time.Time, error) {
	if info, ok := m.cachedRoster(escrowID); ok {
		return info, time.Time{}, nil
	}
	if warmed := m.warmedEscrow(escrowID); warmed != nil {
		if warmed.Settled {
			return cloneEscrowInfo(warmed), time.Time{}, nil
		}
		if !m.rosterRetained(warmed.EpochID) {
			return cloneEscrowInfo(warmed), time.Time{}, storage.ErrEpochPruned
		}
		m.rememberRoster(escrowID, warmed)
		return cloneEscrowInfo(warmed), time.Time{}, nil
	}
	info, chargedAt, err := m.fetchEscrowTracked(escrowID, peer)
	if err != nil {
		return info, chargedAt, err
	}
	if info == nil {
		return nil, chargedAt, bridge.ErrEscrowNotFound
	}
	if info.Settled {
		return cloneEscrowInfo(info), chargedAt, nil
	}
	if !m.rosterRetained(info.EpochID) {
		return cloneEscrowInfo(info), chargedAt, storage.ErrEpochPruned
	}
	m.rememberRoster(escrowID, info)
	return cloneEscrowInfo(info), chargedAt, nil
}

// See devshard/docs/devshardd-sessions.md#attach-and-payload-epochs.
func (m *HostManager) payloadRoster(escrowID, peer string) (*bridge.EscrowInfo, error) {
	info, chargedAt, err := m.loadRosterEscrow(escrowID, peer)
	if err != nil {
		return nil, err
	}
	if info != nil && info.Settled {
		return nil, fmt.Errorf("%w: escrow %s", bridge.ErrEscrowSettled, escrowID)
	}
	if !m.payloadEpochOpen(info.EpochID) {
		return nil, errPayloadEpochClosed
	}
	if !m.payloadPeerAllowed(escrowID, info, peer) {
		return nil, errPayloadPeerDenied
	}
	if !chargedAt.IsZero() && !escrowLookupEligible(info, nil, peer) {
		m.refundEscrowLookup(peer, chargedAt)
	}
	return info, nil
}

// See devshard/docs/devshardd-sessions.md#attach-and-payload-epochs.
func (m *HostManager) payloadPeerAllowed(escrowID string, info *bridge.EscrowInfo, peer string) bool {
	if info == nil || peer == "" {
		return false
	}
	for _, slot := range info.Slots {
		if slot == peer {
			return true
		}
	}
	if allowed, ok := m.cachedRosterPeer(escrowID, peer); ok {
		return allowed
	}
	if m.bridge == nil {
		return false
	}
	v, _, _ := m.rosterPeerSF.Do(escrowID+"\x00"+peer, func() (interface{}, error) {
		if allowed, ok := m.cachedRosterPeer(escrowID, peer); ok {
			return allowed, nil
		}
		allowed, definitive := m.scanRosterWarmKey(info, peer)
		if definitive {
			m.rememberRosterPeer(escrowID, peer, allowed)
		}
		return allowed, nil
	})
	allowed, _ := v.(bool)
	return allowed
}

func (m *HostManager) scanRosterWarmKey(info *bridge.EscrowInfo, peer string) (allowed, definitive bool) {
	if m == nil || m.bridge == nil || info == nil {
		return false, false
	}
	sawSlot := false
	uncertain := false
	for _, slot := range info.Slots {
		if slot == "" || slot == peer {
			continue
		}
		sawSlot = true
		ok, err := m.bridge.VerifyWarmKey(peer, slot)
		if err != nil {
			uncertain = true
			continue
		}
		if ok {
			return true, true
		}
	}
	if !sawSlot {
		return false, true
	}
	if uncertain {
		return false, false
	}
	return false, true
}

func (m *HostManager) rosterCurrentEpoch() uint64 {
	if m == nil {
		return 0
	}
	return currentEpochIDFromStore(m.store)
}

func (m *HostManager) rosterRetained(epoch uint64) bool {
	current := m.rosterCurrentEpoch()
	if current == 0 {
		return true
	}
	cutoff := m.pruneCutoff()
	if cutoff == 0 {
		cutoff = storage.RetentionCutoff(current, storage.DefaultEpochRetain)
	}
	return epoch >= cutoff
}

// See devshard/docs/devshardd-sessions.md#attach-and-payload-epochs.
func (m *HostManager) attachDoorOpen(epoch uint64) bool {
	return m.payloadEpochOpen(epoch)
}

func (m *HostManager) payloadEpochOpen(epoch uint64) bool {
	current := m.rosterCurrentEpoch()
	if current == 0 {
		return true
	}
	if epoch == current {
		return true
	}
	return epoch+1 == current
}

func (m *HostManager) cachedRoster(escrowID string) (*bridge.EscrowInfo, bool) {
	m.escrowLookupMu.Lock()
	entry := m.rosterEscrows[escrowID]
	if entry == nil || entry.info == nil {
		m.escrowLookupMu.Unlock()
		return nil, false
	}
	cloned := cloneEscrowInfo(entry.info)
	m.escrowLookupMu.Unlock()
	if m.rosterRetained(cloned.EpochID) {
		return cloned, true
	}
	m.escrowLookupMu.Lock()
	if cur := m.rosterEscrows[escrowID]; cur != nil && cur.info != nil && cur.info.EpochID == cloned.EpochID {
		delete(m.rosterEscrows, escrowID)
	}
	m.escrowLookupMu.Unlock()
	return nil, false
}

func (m *HostManager) rememberRoster(escrowID string, info *bridge.EscrowInfo) {
	if info == nil || info.Settled || !m.rosterRetained(info.EpochID) {
		return
	}
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	if m.rosterEscrows == nil {
		m.rosterEscrows = make(map[string]*rosterEscrow)
	}
	if existing := m.rosterEscrows[escrowID]; existing != nil {
		existing.info = cloneEscrowInfo(info)
		return
	}
	if len(m.rosterEscrows) >= maxEscrowLookupCache {
		m.evictOneRosterLocked(info.EpochID)
	}
	m.rosterEscrows[escrowID] = &rosterEscrow{info: cloneEscrowInfo(info)}
}

func (m *HostManager) cachedRosterPeer(escrowID, peer string) (bool, bool) {
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	entry := m.rosterEscrows[escrowID]
	if entry == nil || entry.peers == nil {
		return false, false
	}
	allowed, ok := entry.peers[peer]
	return allowed, ok
}

func (m *HostManager) rememberRosterPeer(escrowID, peer string, allowed bool) {
	if peer == "" {
		return
	}
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	entry := m.rosterEscrows[escrowID]
	if entry == nil {
		return
	}
	if entry.peers == nil {
		entry.peers = make(map[string]bool)
	}
	if _, exists := entry.peers[peer]; !exists && len(entry.peers) >= maxRosterPeerDecisions {
		for id := range entry.peers {
			delete(entry.peers, id)
			break
		}
	}
	entry.peers[peer] = allowed
}

func (m *HostManager) evictOneRosterLocked(keepEpoch uint64) {
	for id, entry := range m.rosterEscrows {
		if entry == nil || entry.info == nil || entry.info.EpochID != keepEpoch {
			delete(m.rosterEscrows, id)
			return
		}
	}
	for id := range m.rosterEscrows {
		delete(m.rosterEscrows, id)
		return
	}
}

func (m *HostManager) dropRosterBefore(cutoff uint64) {
	if cutoff == 0 {
		return
	}
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	for id, entry := range m.rosterEscrows {
		if entry == nil || entry.info == nil || entry.info.EpochID < cutoff {
			delete(m.rosterEscrows, id)
		}
	}
}

func (m *HostManager) warmedEscrow(escrowID string) *bridge.EscrowInfo {
	if m.store == nil {
		return nil
	}
	cached, err := m.store.GetEscrowCache(escrowID)
	if err != nil || !storage.EscrowCacheFresh(cached, time.Now()) {
		return nil
	}
	return devshardbridge.EscrowInfoFromCache(cached)
}

func (m *HostManager) cachedSlotURL(escrowID, addr string) string {
	if m.store == nil || addr == "" {
		return ""
	}
	cached, err := m.store.GetEscrowCache(escrowID)
	if err != nil || cached == nil {
		return ""
	}
	return strings.TrimSpace(cached.SlotURLs[addr])
}

func escrowLookupEligible(info *bridge.EscrowInfo, err error, peer string) bool {
	if info == nil || peer == "" {
		return false
	}
	if err != nil && !errors.Is(err, bridge.ErrEscrowSettled) {
		return false
	}
	if info.CreatorAddress != "" && peer == info.CreatorAddress {
		return true
	}
	for _, slot := range info.Slots {
		if slot == peer {
			return true
		}
	}
	return false
}

func (m *HostManager) cachedEscrowLookup(escrowID string, now time.Time) (*bridge.EscrowInfo, error, bool) {
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	e, ok := m.escrowLookups[escrowID]
	if !ok || !now.Before(e.expiresAt) {
		if ok {
			delete(m.escrowLookups, escrowID)
		}
		return nil, nil, false
	}
	return cloneEscrowInfo(e.info), e.err, true
}

func (m *HostManager) rememberEscrowLookup(escrowID string, info *bridge.EscrowInfo, err error, now time.Time) {
	if err != nil && !errors.Is(err, bridge.ErrEscrowNotFound) && !errors.Is(err, bridge.ErrEscrowSettled) {
		return
	}
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	if m.escrowLookups == nil {
		m.escrowLookups = make(map[string]escrowLookupEntry)
	}
	for id, e := range m.escrowLookups {
		if !now.Before(e.expiresAt) {
			delete(m.escrowLookups, id)
		}
	}
	if len(m.escrowLookups) >= maxEscrowLookupCache {
		for id := range m.escrowLookups {
			delete(m.escrowLookups, id)
			if len(m.escrowLookups) < maxEscrowLookupCache {
				break
			}
		}
	}
	m.escrowLookups[escrowID] = escrowLookupEntry{
		info:      cloneEscrowInfo(info),
		err:       err,
		expiresAt: now.Add(unknownEscrowLookupTTL),
	}
}

func (m *HostManager) chargeEscrowLookup(peer string, now time.Time) (time.Time, error) {
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	_, known := m.knownCreators[peer]
	known = known && peer != ""
	if !known && countRecent(m.escrowLookupFloor, now) >= unknownEscrowFloorPerMin {
		return time.Time{}, bridge.ErrEscrowLookupLimited
	}
	if peer != "" && countRecent(m.escrowLookupPeer[peer], now) >= unknownEscrowPerPeerPerMin {
		return time.Time{}, bridge.ErrEscrowLookupLimited
	}
	if !known {
		m.escrowLookupFloor = appendRecent(m.escrowLookupFloor, now)
	}
	m.escrowLookupPeer = recordLookupTimes(m.escrowLookupPeer, peer, now)
	return now, nil
}

func (m *HostManager) noteKnownCreator(addr string, now time.Time) {
	if addr == "" {
		return
	}
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	if m.knownCreators == nil {
		m.knownCreators = make(map[string]time.Time)
	}
	if _, ok := m.knownCreators[addr]; !ok && len(m.knownCreators) >= maxKnownCreators {
		oldest, oldestAt := "", now
		for a, at := range m.knownCreators {
			if oldest == "" || at.Before(oldestAt) {
				oldest, oldestAt = a, at
			}
		}
		delete(m.knownCreators, oldest)
	}
	m.knownCreators[addr] = now
}

func (m *HostManager) isKnownCreator(addr string) bool {
	if addr == "" {
		return false
	}
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	_, ok := m.knownCreators[addr]
	return ok
}

func (m *HostManager) refundEscrowLookup(peer string, at time.Time) {
	if at.IsZero() {
		return
	}
	m.escrowLookupMu.Lock()
	defer m.escrowLookupMu.Unlock()
	m.escrowLookupFloor = removeTime(m.escrowLookupFloor, at)
	if peer != "" {
		m.escrowLookupPeer[peer] = removeTime(m.escrowLookupPeer[peer], at)
	}
}

func recordLookupTimes(times map[string][]time.Time, key string, now time.Time) map[string][]time.Time {
	if key == "" {
		return times
	}
	if times == nil {
		times = make(map[string][]time.Time)
	}
	if len(times) > maxEscrowLookupCache {
		times = make(map[string][]time.Time)
	}
	times[key] = appendRecent(times[key], now)
	return times
}

func removeTime(times []time.Time, at time.Time) []time.Time {
	for i := len(times) - 1; i >= 0; i-- {
		if times[i].Equal(at) {
			return append(times[:i], times[i+1:]...)
		}
	}
	return times
}

func countRecent(times []time.Time, now time.Time) int {
	cutoff := now.Add(-time.Minute)
	n := 0
	for _, ts := range times {
		if ts.After(cutoff) {
			n++
		}
	}
	return n
}

func appendRecent(times []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-time.Minute)
	kept := times[:0]
	for _, ts := range times {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	return append(kept, now)
}

func cloneEscrowInfo(e *bridge.EscrowInfo) *bridge.EscrowInfo {
	if e == nil {
		return nil
	}
	cp := *e
	if e.Slots != nil {
		cp.Slots = append([]string(nil), e.Slots...)
	}
	if e.AppHash != nil {
		cp.AppHash = append([]byte(nil), e.AppHash...)
	}
	return &cp
}
