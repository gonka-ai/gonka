package state

import (
	"fmt"

	"github.com/gtank/ristretto255"

	"devshard/heightsync"
	"devshard/types"
)

// See docs/state-machine.md, "Writing state inside an apply".
type mutationJournal struct {
	pre, post journalScalars

	inferences journalMap[uint64, *types.InferenceRecord]
	committed  journalMap[uint64, []byte]
	sealed     journalMap[uint64, uint64]
	owed       journalMap[uint64, struct{}]
	hostStats  journalMap[uint32, *types.HostStats]
	warmKeys   journalMap[uint32, string]

	trackerCopied bool
	floorCopied   bool
	kept          bool
}

type journalScalars struct {
	balance       uint64
	fees          uint64
	phase         types.SessionPhase
	finalizeNonce uint64
	latestNonce   uint64
	liveEntrySum  ristretto255.Element
	sealedAcc     []byte

	hsForcedStart         uint64
	hsForcedEnd           uint64
	hsCadenceSwallowUntil uint64
	hsSwallowFe           uint64
	hsTurnK               uint64
	hsTurnSlots           uint64
	hsTurnReason          string
	hsLastCompletedHeight uint64
	hsLatestTurnStart     uint64

	turnTracker     *heightsync.TurnTracker
	heightSyncFloor *heightsync.FloorIndex
}

func (sm *StateMachine) readScalarsLocked() journalScalars {
	st := sm.state
	return journalScalars{
		balance:               st.Balance,
		fees:                  st.Fees,
		phase:                 st.Phase,
		finalizeNonce:         st.FinalizeNonce,
		latestNonce:           st.LatestNonce,
		liveEntrySum:          sm.liveEntrySum,
		sealedAcc:             st.SealedAcc,
		hsForcedStart:         st.HeightSyncForcedStart,
		hsForcedEnd:           st.HeightSyncForcedEnd,
		hsCadenceSwallowUntil: st.HeightSyncCadenceSwallowUntil,
		hsSwallowFe:           st.HeightSyncSwallowFe,
		hsTurnK:               st.HeightSyncTurnK,
		hsTurnSlots:           st.HeightSyncTurnSlots,
		hsTurnReason:          st.HeightSyncTurnReason,
		hsLastCompletedHeight: st.HeightSyncLastCompletedHeight,
		hsLatestTurnStart:     st.HeightSyncLatestTurnStart,
		turnTracker:           sm.turnTracker,
		heightSyncFloor:       sm.heightSyncFloor,
	}
}

func (sm *StateMachine) writeScalarsLocked(s journalScalars) {
	st := sm.state
	st.Balance = s.balance
	st.Fees = s.fees
	st.Phase = s.phase
	st.FinalizeNonce = s.finalizeNonce
	st.LatestNonce = s.latestNonce
	sm.liveEntrySum = s.liveEntrySum
	st.SealedAcc = s.sealedAcc
	st.HeightSyncForcedStart = s.hsForcedStart
	st.HeightSyncForcedEnd = s.hsForcedEnd
	st.HeightSyncCadenceSwallowUntil = s.hsCadenceSwallowUntil
	st.HeightSyncSwallowFe = s.hsSwallowFe
	st.HeightSyncTurnK = s.hsTurnK
	st.HeightSyncTurnSlots = s.hsTurnSlots
	st.HeightSyncTurnReason = s.hsTurnReason
	st.HeightSyncLastCompletedHeight = s.hsLastCompletedHeight
	st.HeightSyncLatestTurnStart = s.hsLatestTurnStart
	sm.turnTracker = s.turnTracker
	sm.heightSyncFloor = s.heightSyncFloor
}

type journalSlot[V any] struct {
	v  V
	ok bool
}

type journalMap[K comparable, V any] struct {
	pre  map[K]journalSlot[V]
	post map[K]journalSlot[V]
}

func (m *journalMap[K, V]) seen(k K) bool {
	_, ok := m.pre[k]
	return ok
}

func (m *journalMap[K, V]) touch(live map[K]V, k K) {
	if m.seen(k) {
		return
	}
	if m.pre == nil {
		m.pre = make(map[K]journalSlot[V])
	}
	v, ok := live[k]
	m.pre[k] = journalSlot[V]{v: v, ok: ok}
}

func (m *journalMap[K, V]) undo(live map[K]V) {
	for k, s := range m.pre {
		if s.ok {
			live[k] = s.v
		} else {
			delete(live, k)
		}
	}
}

func (m *journalMap[K, V]) capture(live map[K]V) {
	m.post = make(map[K]journalSlot[V], len(m.pre))
	for k := range m.pre {
		v, ok := live[k]
		m.post[k] = journalSlot[V]{v: v, ok: ok}
	}
}

func (m *journalMap[K, V]) redo(live map[K]V) {
	for k, s := range m.post {
		if s.ok {
			live[k] = s.v
		} else {
			delete(live, k)
		}
	}
}

func (m *journalMap[K, V]) absorb(child journalMap[K, V]) {
	for k, s := range child.pre {
		if m.seen(k) {
			continue
		}
		if m.pre == nil {
			m.pre = make(map[K]journalSlot[V])
		}
		m.pre[k] = s
	}
}

type savepoint struct {
	parent, child *mutationJournal
}

func (sm *StateMachine) beginSavepointLocked() savepoint {
	sp := savepoint{parent: sm.journal, child: &mutationJournal{pre: sm.readScalarsLocked()}}
	sm.journal = sp.child
	return sp
}

func (sm *StateMachine) rollbackSavepointLocked(sp savepoint) {
	sm.undoJournalLocked(sp.child)
	sm.journal = sp.parent
}

func (sm *StateMachine) releaseSavepointLocked(sp savepoint) {
	sm.journal = sp.parent
	p, c := sp.parent, sp.child
	if p == nil {
		return
	}
	p.inferences.absorb(c.inferences)
	p.committed.absorb(c.committed)
	p.sealed.absorb(c.sealed)
	p.owed.absorb(c.owed)
	p.hostStats.absorb(c.hostStats)
	p.warmKeys.absorb(c.warmKeys)
	p.trackerCopied = p.trackerCopied || c.trackerCopied
	p.floorCopied = p.floorCopied || c.floorCopied
}

func (sm *StateMachine) beginJournalLocked() (*mutationJournal, error) {
	if sm.journal != nil {
		return nil, fmt.Errorf("state: apply journal already open")
	}
	j := &mutationJournal{pre: sm.readScalarsLocked()}
	sm.journal = j
	return j, nil
}

func (sm *StateMachine) closeJournalLocked(j *mutationJournal) {
	if sm.journal == j {
		sm.journal = nil
	}
	if !j.kept {
		sm.undoJournalLocked(j)
	}
}

func (sm *StateMachine) undoJournalLocked(j *mutationJournal) {
	j.inferences.undo(sm.state.Inferences)
	j.committed.undo(sm.committedEntries)
	j.sealed.undo(sm.sealedNonces)
	sm.ensureOwedMapLocked(j.owed.pre)
	j.owed.undo(sm.owed)
	j.hostStats.undo(sm.state.HostStats)
	j.warmKeys.undo(sm.state.WarmKeys)
	sm.writeScalarsLocked(j.pre)
}

func (sm *StateMachine) detachJournalLocked(j *mutationJournal) {
	j.post = sm.readScalarsLocked()
	j.inferences.capture(sm.state.Inferences)
	j.committed.capture(sm.committedEntries)
	j.sealed.capture(sm.sealedNonces)
	j.owed.capture(sm.owed)
	j.hostStats.capture(sm.state.HostStats)
	j.warmKeys.capture(sm.state.WarmKeys)
	sm.undoJournalLocked(j)
}

func (sm *StateMachine) redoJournalLocked(j *mutationJournal) {
	sm.installJournalLocked(j)
	sm.publishOwedIfTouchedLocked(j)
}

func (sm *StateMachine) installJournalLocked(j *mutationJournal) {
	if len(j.sealed.post) > 0 && sm.sealedNonces == nil {
		sm.sealedNonces = make(map[uint64]uint64, len(j.sealed.post))
	}
	j.inferences.redo(sm.state.Inferences)
	j.committed.redo(sm.committedEntries)
	j.sealed.redo(sm.sealedNonces)
	sm.ensureOwedMapLocked(j.owed.post)
	j.owed.redo(sm.owed)
	j.hostStats.redo(sm.state.HostStats)
	j.warmKeys.redo(sm.state.WarmKeys)
	sm.writeScalarsLocked(j.post)
}

func (sm *StateMachine) ensureOwedMapLocked(slots map[uint64]journalSlot[struct{}]) {
	if sm.owed != nil {
		return
	}
	for _, s := range slots {
		if s.ok {
			sm.owed = make(map[uint64]struct{}, len(slots))
			return
		}
	}
}

// See docs/state-machine.md, "Writing state inside an apply".
func (sm *StateMachine) inferenceForWriteLocked(id uint64) (*types.InferenceRecord, bool) {
	rec, ok := sm.state.Inferences[id]
	if !ok {
		return nil, false
	}
	j := sm.journal
	if j == nil || j.inferences.seen(id) {
		return rec, true
	}
	j.inferences.touch(sm.state.Inferences, id)
	cp := *rec
	sm.state.Inferences[id] = &cp
	return &cp, true
}

func (sm *StateMachine) putInferenceLocked(id uint64, rec *types.InferenceRecord) {
	if j := sm.journal; j != nil {
		j.inferences.touch(sm.state.Inferences, id)
	}
	sm.state.Inferences[id] = rec
}

func (sm *StateMachine) deleteInferenceLocked(id uint64) {
	if j := sm.journal; j != nil {
		j.inferences.touch(sm.state.Inferences, id)
	}
	delete(sm.state.Inferences, id)
	sm.syncOwedLocked(id)
}

func (sm *StateMachine) hostStatsForWriteLocked(slot uint32) *types.HostStats {
	hs := sm.state.HostStats[slot]
	j := sm.journal
	if j == nil || hs == nil || j.hostStats.seen(slot) {
		return hs
	}
	j.hostStats.touch(sm.state.HostStats, slot)
	cp := *hs
	sm.state.HostStats[slot] = &cp
	return &cp
}

func (sm *StateMachine) setSealedNonceLocked(id, nonce uint64) {
	if sm.sealedNonces == nil {
		sm.sealedNonces = make(map[uint64]uint64)
	}
	if j := sm.journal; j != nil {
		j.sealed.touch(sm.sealedNonces, id)
	}
	sm.sealedNonces[id] = nonce
}

func (sm *StateMachine) setWarmKeyLocked(slot uint32, addr string) {
	if j := sm.journal; j != nil {
		j.warmKeys.touch(sm.state.WarmKeys, slot)
	}
	sm.state.WarmKeys[slot] = addr
}

func (sm *StateMachine) journalHeightSyncLocked(txs []*types.DevshardTx) {
	j := sm.journal
	if j == nil {
		return
	}
	if !j.trackerCopied {
		sm.turnTracker = sm.turnTracker.Clone()
		j.trackerCopied = true
	}
	if !j.floorCopied && len(floorClaims(sm.state, txs)) > 0 {
		sm.heightSyncFloor = sm.heightSyncFloor.Clone()
		j.floorCopied = true
	}
}
