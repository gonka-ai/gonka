package heightsync

import (
	"slices"

	"devshard/types"
)

type TurnState int

const (
	TurnOpen TurnState = iota
	TurnComplete
	TurnDegraded
)

func (s TurnState) String() string {
	switch s {
	case TurnOpen:
		return "open"
	case TurnComplete:
		return "complete"
	case TurnDegraded:
		return "degraded"
	default:
		return "unknown"
	}
}

type AckRecord struct {
	Nonce     uint64
	Height    uint64
	Hash      []byte
	SyncState types.SyncState
	Late      bool
}

type SyncTurnRecord struct {
	TurnStart         uint64
	RequestSpan       [2]uint64
	HReq              uint64
	Acks              map[uint32]AckRecord
	State             TurnState
	CompletedAtHeight uint64
	Reason            string
}

const DefaultTurnRetain uint64 = 64

// See devshard/docs/height-sync-implementation.md#retention.
type TurnTracker struct {
	slotsNum          uint64
	quorum            int
	ackDeadline       uint64
	retain            uint64
	turns             map[uint64]*SyncTurnRecord
	heartbeatAt       map[uint64]uint64
	stampHeight       uint64
	latestTurnStart   uint64
	lastCompleted     uint64
	lastCompleteStart uint64
	blockAckTurns     map[uint32]int
}

func NewTurnTracker(slotsNum uint64, quorum int, cfg HeartbeatConfig) *TurnTracker {
	cfg = cfg.withDefaults()
	if slotsNum == 0 {
		slotsNum = 1
	}
	if quorum <= 0 {
		quorum = QuorumForRoster(int(slotsNum))
	}
	return &TurnTracker{
		slotsNum:      slotsNum,
		quorum:        quorum,
		ackDeadline:   cfg.AckDeadlineBlocks,
		retain:        DefaultTurnRetain,
		turns:         make(map[uint64]*SyncTurnRecord),
		heartbeatAt:   make(map[uint64]uint64),
		blockAckTurns: make(map[uint32]int),
	}
}

func (t *TurnTracker) Quorum() int {
	if t == nil {
		return 0
	}
	return t.quorum
}

func (t *TurnTracker) SlotsNum() uint64 {
	if t == nil {
		return 0
	}
	return t.slotsNum
}

func (t *TurnTracker) SlotsWithBlockAck() int {
	if t == nil {
		return 0
	}
	return len(t.blockAckTurns)
}

func (t *TurnTracker) BlockAckSlots() []uint32 {
	if t == nil || len(t.blockAckTurns) == 0 {
		return nil
	}
	out := make([]uint32, 0, len(t.blockAckTurns))
	for slot, n := range t.blockAckTurns {
		if n > 0 {
			out = append(out, slot)
		}
	}
	slices.Sort(out)
	return out
}

func blockAckPresent(height uint64, hash []byte) bool {
	return height > 0 && StampPresent(hash)
}

func (t *TurnTracker) noteBlockAck(slot uint32, hadBlock, hasBlock bool) {
	if hadBlock == hasBlock {
		return
	}
	if t.blockAckTurns == nil {
		t.blockAckTurns = make(map[uint32]int)
	}
	n := t.blockAckTurns[slot]
	if hasBlock {
		n++
	} else if n > 0 {
		n--
	}
	if n == 0 {
		delete(t.blockAckTurns, slot)
	} else {
		t.blockAckTurns[slot] = n
	}
}

func (t *TurnTracker) ArmingContext() (lastComplete uint64, degraded []uint64) {
	if t == nil {
		return 0, nil
	}
	for start, rec := range t.turns {
		if rec == nil {
			continue
		}
		if rec.State == TurnDegraded {
			degraded = append(degraded, start)
		}
	}
	slices.Sort(degraded)
	return t.lastCompleteStart, degraded
}

func (t *TurnTracker) Observe(diffNonce uint64, txs []*types.DevshardTx, hNow uint64) {
	if t == nil {
		return
	}
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if hb := tx.GetHeartbeat(); hb != nil {
			t.observeHeartbeat(diffNonce, hb)
		}
		if h, ok := executorInferenceStamp(tx); ok && h > t.stampHeight {
			t.stampHeight = h
		}
	}
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if ack := tx.GetHeightAck(); ack != nil {
			t.observeAck(diffNonce, ack)
		}
	}
	if t.stampHeight > hNow {
		hNow = t.stampHeight
	}
	t.AdvanceHeight(hNow)
}

func executorInferenceStamp(tx *types.DevshardTx) (uint64, bool) {
	if conf := tx.GetConfirmStart(); conf != nil {
		return inferenceStamp(conf)
	}
	if fin := tx.GetFinishInference(); fin != nil {
		return inferenceStamp(fin)
	}
	return 0, false
}

// See devshard/docs/height-sync-implementation.md#a-turn-is-named-by-its-first-nonce.
func (t *TurnTracker) turnStartFor(nonce uint64) uint64 {
	rec := t.turns[t.latestTurnStart]
	if rec != nil && nonce >= rec.RequestSpan[0] && nonce <= rec.RequestSpan[1] {
		return rec.RequestSpan[0]
	}
	return nonce
}

func (t *TurnTracker) observeHeartbeat(nonce uint64, hb *types.MsgHeartbeat) {
	if t.heartbeatAt == nil {
		t.heartbeatAt = make(map[uint64]uint64)
	}
	start := t.turnStartFor(nonce)
	t.heartbeatAt[nonce] = start
	if start > t.latestTurnStart {
		t.latestTurnStart = start
	}
	rec := t.turns[start]
	if rec == nil {
		slots := hb.SlotsNum
		if slots == 0 {
			slots = t.slotsNum
		}
		rec = &SyncTurnRecord{
			TurnStart:   start,
			RequestSpan: [2]uint64{start, start + slots - 1},
			HReq:        heartbeatRequestHeight(hb),
			Acks:        make(map[uint32]AckRecord),
			State:       TurnOpen,
			Reason:      hb.Reason,
		}
		t.turns[start] = rec
		SetTurnState("open")
		return
	}
	if rec.Reason == "" && hb.Reason != "" {
		rec.Reason = hb.Reason
	}
	if h := heartbeatRequestHeight(hb); h != 0 && (rec.HReq == 0 || h < rec.HReq) {
		rec.HReq = h
	}
}

func heartbeatRequestHeight(hb *types.MsgHeartbeat) uint64 {
	if hb == nil || hb.ObservedHeight == 0 || !StampPresent(hb.ObservedBlockHash) {
		return 0
	}
	return hb.ObservedHeight
}

func (t *TurnTracker) observeAck(nonce uint64, ack *types.MsgHeightAck) {
	start, ok := t.heartbeatAt[ack.RefNonce]
	if !ok {
		return
	}
	rec := t.turns[start]
	if rec == nil {
		return
	}
	late := rec.State == TurnDegraded
	if rec.HReq > 0 && ack.ObservedHeight > addSat(rec.HReq, t.ackDeadline) {
		late = true
	}
	existing, had := rec.Acks[ack.SlotId]
	if had {
		late = late || existing.Late
	}
	hadBlock := had && blockAckPresent(existing.Height, existing.Hash)
	rec.Acks[ack.SlotId] = AckRecord{
		Nonce:     nonce,
		Height:    ack.ObservedHeight,
		Hash:      append([]byte(nil), ack.ObservedBlockHash...),
		SyncState: ack.SyncState,
		Late:      late,
	}
	t.noteBlockAck(ack.SlotId, hadBlock, blockAckPresent(ack.ObservedHeight, ack.ObservedBlockHash))
	if !had {
		IncAck(ack.SyncState.String(), late)
	}
}

func (t *TurnTracker) AdvanceHeight(hNow uint64) {
	if t == nil {
		return
	}
	for _, rec := range t.turns {
		t.recompute(rec, hNow)
	}
	t.prune()
}

func (t *TurnTracker) prune() {
	if t.retain == 0 {
		t.retain = DefaultTurnRetain
	}
	if uint64(len(t.turns)) <= t.retain {
		return
	}
	starts := make([]uint64, 0, len(t.turns))
	for start := range t.turns {
		starts = append(starts, start)
	}
	slices.Sort(starts)
	for _, start := range starts[:uint64(len(starts))-t.retain] {
		if rec := t.turns[start]; rec != nil {
			for slot, ack := range rec.Acks {
				if blockAckPresent(ack.Height, ack.Hash) {
					t.noteBlockAck(slot, true, false)
				}
			}
		}
		delete(t.turns, start)
	}
}

// See devshard/docs/height-sync-implementation.md#ack-window-and-lateness.
func (t *TurnTracker) windowClosed(rec *SyncTurnRecord, hNow uint64) bool {
	if rec.HReq == 0 {
		return false
	}
	deadline := addSat(rec.HReq, t.ackDeadline)
	if hNow > deadline {
		return true
	}
	for _, a := range rec.Acks {
		if a.Height > deadline {
			return true
		}
	}
	return false
}

// See devshard/docs/height-sync-implementation.md#completion-is-reachability-and-a-settled-turn-is-final.
func (t *TurnTracker) countingAcks(rec *SyncTurnRecord) int {
	n := 0
	for _, a := range rec.Acks {
		if a.Late {
			continue
		}
		n++
	}
	return n
}

func (t *TurnTracker) recompute(rec *SyncTurnRecord, hNow uint64) {
	if rec.State != TurnOpen {
		return
	}
	counting := t.countingAcks(rec)
	if counting >= t.quorum {
		rec.State = TurnComplete
		rec.CompletedAtHeight = hNow
		if hNow > t.lastCompleted {
			t.lastCompleted = hNow
		}
		if rec.TurnStart > t.lastCompleteStart {
			t.lastCompleteStart = rec.TurnStart
		}
		IncHeartbeatTurn(rec.Reason, "complete")
		SetTurnState("complete")
		return
	}
	if t.windowClosed(rec, hNow) && counting < t.quorum {
		rec.State = TurnDegraded
		IncHeartbeatTurn(rec.Reason, "degraded")
		SetTurnState("degraded")
		return
	}
}

func (t *TurnTracker) Record(turnStart uint64) *SyncTurnRecord {
	if t == nil {
		return nil
	}
	rec := t.turns[turnStart]
	if rec == nil {
		return nil
	}
	return cloneTurn(rec)
}

func (t *TurnTracker) Latest() *SyncTurnRecord {
	if t == nil || t.latestTurnStart == 0 {
		return nil
	}
	rec := t.turns[t.latestTurnStart]
	if rec == nil {
		return nil
	}
	return cloneTurn(rec)
}

func (t *TurnTracker) HeartbeatTurn(nonce uint64) (uint64, bool) {
	if t == nil {
		return 0, false
	}
	start, ok := t.heartbeatAt[nonce]
	return start, ok
}

func (t *TurnTracker) TurnStartFor(nonce uint64) uint64 {
	if t == nil {
		return nonce
	}
	return t.turnStartFor(nonce)
}

func (t *TurnTracker) TurnBefore(start uint64) uint64 {
	if t == nil {
		return 0
	}
	var prev uint64
	for s := range t.turns {
		if s < start && s > prev {
			prev = s
		}
	}
	return prev
}

func (t *TurnTracker) LatestTurnStart() uint64 {
	if t == nil {
		return 0
	}
	return t.latestTurnStart
}

func (t *TurnTracker) TurnCount() int {
	if t == nil {
		return 0
	}
	return len(t.turns)
}

func (t *TurnTracker) HeartbeatAtCount() int {
	if t == nil {
		return 0
	}
	return len(t.heartbeatAt)
}

func (t *TurnTracker) Clone() *TurnTracker {
	if t == nil {
		return nil
	}
	cp := &TurnTracker{
		slotsNum:          t.slotsNum,
		quorum:            t.quorum,
		ackDeadline:       t.ackDeadline,
		retain:            t.retain,
		turns:             make(map[uint64]*SyncTurnRecord, len(t.turns)),
		heartbeatAt:       make(map[uint64]uint64, len(t.heartbeatAt)),
		stampHeight:       t.stampHeight,
		latestTurnStart:   t.latestTurnStart,
		lastCompleted:     t.lastCompleted,
		lastCompleteStart: t.lastCompleteStart,
		blockAckTurns:     make(map[uint32]int, len(t.blockAckTurns)),
	}
	for slot, n := range t.blockAckTurns {
		cp.blockAckTurns[slot] = n
	}
	for k, v := range t.turns {
		cp.turns[k] = cloneTurn(v)
	}
	for k, v := range t.heartbeatAt {
		cp.heartbeatAt[k] = v
	}
	return cp
}

func (t *TurnTracker) SeedCompleted(lastCompleted, latestTurnStart uint64) {
	if t == nil {
		return
	}
	if lastCompleted > t.lastCompleted {
		t.lastCompleted = lastCompleted
	}
	if latestTurnStart > t.latestTurnStart {
		t.latestTurnStart = latestTurnStart
		t.lastCompleteStart = latestTurnStart
	}
}

func (t *TurnTracker) LastCompletedHeight() uint64 {
	if t == nil {
		return 0
	}
	h := t.lastCompleted
	if t.stampHeight > h {
		return t.stampHeight
	}
	return h
}

func (t *TurnTracker) MissingAcks(turnStart uint64) []uint32 {
	if t == nil {
		return nil
	}
	rec := t.turns[turnStart]
	if rec == nil {
		return nil
	}
	missing := make([]uint32, 0)
	for slot := uint32(0); slot < uint32(t.slotsNum); slot++ {
		if _, ok := rec.Acks[slot]; !ok {
			missing = append(missing, slot)
		}
	}
	return missing
}

// See devshard/docs/height-sync-implementation.md#trigger.
func (t *TurnTracker) MissingAcksDue(turnStart, hNow uint64) []uint32 {
	if t == nil {
		return nil
	}
	rec := t.turns[turnStart]
	if rec == nil || rec.HReq == 0 {
		return nil
	}
	if rec.State != TurnDegraded && !t.windowClosed(rec, hNow) {
		return nil
	}
	return t.MissingAcks(turnStart)
}

type RepairDue struct {
	TurnStart uint64
	Missing   []uint32
}

func (t *TurnTracker) RepairDueAll() []RepairDue {
	if t == nil {
		return nil
	}
	hNow := t.LastCompletedHeight()
	starts := make([]uint64, 0, len(t.turns))
	for start := range t.turns {
		starts = append(starts, start)
	}
	slices.Sort(starts)
	var out []RepairDue
	for _, start := range starts {
		missing := t.MissingAcksDue(start, hNow)
		if len(missing) == 0 {
			continue
		}
		out = append(out, RepairDue{TurnStart: start, Missing: missing})
	}
	return out
}

func HeartbeatNonceForSlot(spanStart uint64, slot, slotsNum uint32) uint64 {
	if slotsNum == 0 {
		return spanStart
	}
	n := uint64(slotsNum)
	for i := uint64(0); i < n; i++ {
		nonce := spanStart + i
		if SlotForNonce(nonce, n) == slot {
			return nonce
		}
	}
	return spanStart
}

func (t *TurnTracker) CompletedAtOrAbove(h uint64) bool {
	if t == nil || h == 0 {
		return false
	}
	for _, rec := range t.turns {
		if rec.State != TurnComplete {
			continue
		}
		n := 0
		for _, a := range rec.Acks {
			if a.Height >= h {
				n++
			}
		}
		if n >= t.quorum {
			return true
		}
	}
	return false
}

func cloneTurn(rec *SyncTurnRecord) *SyncTurnRecord {
	cp := *rec
	cp.Acks = make(map[uint32]AckRecord, len(rec.Acks))
	for k, v := range rec.Acks {
		v.Hash = append([]byte(nil), v.Hash...)
		cp.Acks[k] = v
	}
	return &cp
}
