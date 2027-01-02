package state

import (
	"context"
	"fmt"

	"devshard/heightsync"
	"devshard/logging"
	"devshard/storage"
	"devshard/types"
)

func logPlaneCtx() context.Context { return context.TODO() }

func countForceHeightSyncTurn(txs []*types.DevshardTx) int {
	n := 0
	for _, tx := range txs {
		if tx.GetForceHeightSyncTurn() != nil {
			n++
		}
	}
	return n
}

func (sm *StateMachine) clearExpiredHeightSyncFlags() {
	clearExpiredHeightSyncFlagsOf(sm.state)
}

func clearExpiredHeightSyncFlagsOf(st *types.EscrowState) {
	if st.HeightSyncForcedEnd != 0 && st.LatestNonce > st.HeightSyncForcedEnd {
		st.HeightSyncForcedStart = 0
		st.HeightSyncForcedEnd = 0
	}
	if st.HeightSyncCadenceSwallowUntil != 0 && st.LatestNonce > st.HeightSyncCadenceSwallowUntil {
		st.HeightSyncCadenceSwallowUntil = 0
		st.HeightSyncSwallowFe = 0
		st.HeightSyncTurnK = 0
		st.HeightSyncTurnSlots = 0
		st.HeightSyncTurnReason = ""
	}
}

func (sm *StateMachine) HeightSyncEscrowHints(defaultK, defaultSlots uint64) *heightsync.EscrowHeightSyncHints {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return heightsync.EscrowHintsFromState(sm.state, defaultK, defaultSlots)
}

func (sm *StateMachine) HeightSyncForcedTurnActive(nextNonce uint64) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.state.HeightSyncForcedEnd == 0 {
		return false
	}
	return nextNonce >= sm.state.HeightSyncForcedStart && nextNonce <= sm.state.HeightSyncForcedEnd
}

func (sm *StateMachine) applyForceHeightSyncTurn(msg *types.MsgForceHeightSyncTurn, diffNonce uint64) error {
	return applyForceHeightSyncTurnTo(sm.state, msg, diffNonce)
}

func applyForceHeightSyncTurnTo(st *types.EscrowState, msg *types.MsgForceHeightSyncTurn, diffNonce uint64) error {
	if msg == nil {
		return types.ErrEmptyTx
	}
	if st.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}
	slots := uint64(len(st.Group))
	if msg.TriggerNonce != diffNonce {
		return fmt.Errorf("%w: trigger_nonce must equal diff nonce", types.ErrInvalidNonce)
	}
	if msg.SlotsNum != slots {
		return fmt.Errorf("MsgForceHeightSyncTurn slots_num %d must equal group size %d", msg.SlotsNum, slots)
	}
	if msg.AnchorK < msg.SlotsNum {
		return heightsync.ErrInvalidConfig
	}
	expectedEnd := msg.TriggerNonce + msg.SlotsNum - 1
	if msg.EndNonce != expectedEnd {
		return fmt.Errorf("MsgForceHeightSyncTurn end_nonce must be trigger_nonce+slots_num-1")
	}
	if st.HeightSyncForcedEnd != 0 && diffNonce <= st.HeightSyncForcedEnd {
		return nil
	}

	st.HeightSyncForcedStart = msg.TriggerNonce
	st.HeightSyncForcedEnd = msg.EndNonce
	st.HeightSyncTurnK = msg.AnchorK
	st.HeightSyncTurnSlots = msg.SlotsNum
	st.HeightSyncTurnReason = msg.Reason

	if swallowUntil, swallowFe, ok := heightsync.ComputeCadenceSwallow(msg.TriggerNonce, msg.EndNonce, msg.AnchorK, msg.SlotsNum); ok {
		st.HeightSyncCadenceSwallowUntil = swallowUntil
		st.HeightSyncSwallowFe = swallowFe
	} else {
		st.HeightSyncCadenceSwallowUntil = 0
		st.HeightSyncSwallowFe = 0
	}
	return nil
}

// See docs/height-floor.md, "Log plane and forced turns".
func (sm *StateMachine) applyHeartbeat(msg *types.MsgHeartbeat) error {
	if msg == nil {
		return types.ErrEmptyTx
	}
	if sm.state.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}
	return sm.checkObservedStampTimeLocked("heartbeat", msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs)
}

// See docs/height-floor.md, "Log plane and forced turns".
func (sm *StateMachine) applyHeightAck(msg *types.MsgHeightAck) error {
	if msg == nil {
		return types.ErrEmptyTx
	}
	if sm.state.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}
	expected, ok := sm.slotToAddress[msg.SlotId]
	if !ok {
		return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, msg.SlotId)
	}
	recovered, err := heightsync.RecoverAckSigner(sm.verifier, msg)
	if err != nil {
		return fmt.Errorf("%w: %v", heightsync.ErrAckSigInvalid, err)
	}
	if !sm.hostSignerAllowedLocked(msg.SlotId, recovered) {
		return fmt.Errorf("%w: expected %s, got %s", heightsync.ErrAckSigInvalid, expected, recovered)
	}
	if err := sm.checkObservedStampTimeLocked("height_ack", msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs); err != nil {
		return err
	}
	sm.noteAcceptedHostAckLocked(msg)
	return nil
}

func (sm *StateMachine) checkLogPlaneLocked(nonce uint64, txs []*types.DevshardTx) error {
	res := heightsync.CheckDiffLogPlane(logPlaneCtx(), heightsync.LogPlaneInput{
		Nonce: nonce,
		Txs:   txs,
	}, sm.logPlaneStateLocked())
	if res.Err != nil {
		heightsync.ObserveLogPlaneReject(res.Reason)
		return res.Err
	}
	if res.Suppressed > 0 {
		logging.Warn("heightsync: diff log-plane marks capped",
			"subsystem", "heightsync",
			"nonce", nonce,
			"kept", len(res.Marks),
			"suppressed", res.Suppressed)
	}
	sm.recordMarksLocked(res.Marks)
	return nil
}

func (sm *StateMachine) logPlaneErrLocked(nonce uint64, txs []*types.DevshardTx) (string, error) {
	res := heightsync.CheckDiffLogPlane(logPlaneCtx(), heightsync.LogPlaneInput{
		Nonce: nonce,
		Txs:   txs,
	}, sm.logPlaneStateLocked())
	return res.Reason, res.Err
}

func (sm *StateMachine) recordMarksLocked(ms []heightsync.AttributableMark) {
	if len(ms) == 0 {
		return
	}
	if sm.marksDeferred != nil {
		*sm.marksDeferred = append(*sm.marksDeferred, ms...)
		return
	}
	sm.heightSyncMarks.AppendAll(ms)
}

func (sm *StateMachine) logPlaneStateLocked() heightsync.LogPlaneState {
	return heightsync.LogPlaneState{
		SlotsNum: uint64(len(sm.state.Group)),
		SlotKeys: sm.slotToAddress,
		WarmKeys: sm.state.WarmKeys,
		AcceptWarm: func(_ uint32, recovered, expected string) bool {
			return sm.CheckWarmKey(recovered, expected)
		},
		Verifier: sm.verifier,
		Tracker:  sm.turnTracker,
		Floor:    sm.heightSyncFloor,
		Cfg:      sm.heartbeatCfg,
		EscrowID: sm.state.EscrowID,
	}
}

func (sm *StateMachine) HeightSyncFloorAsOf(nonce uint64) (uint64, []byte, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	h, hash, known := sm.heightSyncFloor.AsOf(nonce)
	return h, append([]byte(nil), hash...), known
}

func (sm *StateMachine) HeightSyncFloorPointAsOf(nonce uint64) (heightsync.FloorPoint, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.heightSyncFloor == nil || !sm.floorReady {
		return heightsync.FloorPoint{}, false
	}
	p, known := sm.heightSyncFloor.PointAsOf(nonce)
	if !known {
		return heightsync.FloorPoint{}, false
	}
	if len(p.Hash) > 0 {
		p.Hash = append([]byte(nil), p.Hash...)
	}
	return p, true
}

func (sm *StateMachine) FloorPointAtHeight(height uint64) (heightsync.FloorPoint, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.heightSyncFloor == nil || !sm.floorReady {
		return heightsync.FloorPoint{}, false
	}
	return sm.heightSyncFloor.PointAtHeight(height)
}

func (sm *StateMachine) HeightSyncFloorReady() bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.floorReady
}

// See docs/height-floor.md, "Restore".
func (sm *StateMachine) ExportHeightSyncFloor() *types.FloorIndexProto {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.heightSyncFloor == nil || !sm.floorReady {
		return nil
	}
	return sm.heightSyncFloor.ToProto()
}

func (sm *StateMachine) observeHeightSyncLocked(nonce uint64, txs []*types.DevshardTx) {
	if sm.turnTracker == nil {
		return
	}
	sm.journalHeightSyncLocked(txs)
	observeHeightSync(sm.state, sm.turnTracker, sm.heightSyncFloor, nonce, txs, floorClaims(sm.state, txs))
}

func observeHeightSync(st *types.EscrowState, tracker *heightsync.TurnTracker, floor *heightsync.FloorIndex, nonce uint64, txs []*types.DevshardTx, claims []heightsync.FloorClaim) {
	tracker.Observe(nonce, txs, heightsync.LogResidentHeight(txs, tracker.LastCompletedHeight()))
	before := floorPoints(floor)
	floor.Observe(nonce, claims)
	logFloorTimeRaises(st.EscrowID, before, floorPoints(floor))
	for _, mm := range floor.DrainTimeMismatches() {
		logging.Warn("floor stamp time disagrees with an earlier floor time",
			"subsystem", "heightsync",
			"height", mm.Height,
			"hash", fmt.Sprintf("%x", mm.Hash),
			"kept_time_ms", mm.Kept,
			"got_time_ms", mm.Got,
		)
	}
	st.HeightSyncLastCompletedHeight = tracker.LastCompletedHeight()
	st.HeightSyncLatestTurnStart = tracker.LatestTurnStart()
}

func floorPoints(floor *heightsync.FloorIndex) []heightsync.FloorPoint {
	if floor == nil {
		return nil
	}
	return floor.Points()
}

func logFloorTimeRaises(escrowID string, before, after []heightsync.FloorPoint) {
	prevTime := make(map[uint64]int64, len(before))
	for _, p := range before {
		prevTime[p.Height] = p.TimeMs
	}
	for i, p := range after {
		if i == 0 || !timeRaisePastDelta(after[i-1].TimeMs, p.TimeMs) {
			continue
		}
		old, existed := prevTime[p.Height]
		if existed && old > 0 {
			continue
		}
		logging.Warn(stampTimeRaiseDeferredMsg,
			"subsystem", "heightsync",
			"stage", "floor",
			"escrow_id", escrowID,
			"height", p.Height,
			"author", p.Author,
			"prev_time_ms", after[i-1].TimeMs,
			"carried_time_ms", p.TimeMs,
		)
	}
}

type heightSyncRestore struct {
	tracker *heightsync.TurnTracker
	floor   *heightsync.FloorIndex
	ready   bool
	err     error
}

func (r heightSyncRestore) installLocked(sm *StateMachine) error {
	sm.turnTracker = r.tracker
	sm.heightSyncFloor = r.floor
	sm.floorReady = r.ready
	return r.err
}

// See docs/height-floor.md, "Restore".
func foldHeightSync(store storage.DiffReader, st *types.EscrowState, hbCfg heightsync.HeartbeatConfig, snapFloor *heightsync.FloorIndex) heightSyncRestore {
	savedLast := st.HeightSyncLastCompletedHeight
	savedStart := st.HeightSyncLatestTurnStart
	slots := uint64(len(st.Group))
	tracker := heightsync.NewTurnTracker(slots, 0, hbCfg)
	cfg := heightsync.FloorConfig{}
	emptyFloor := heightsync.NewFloorIndexWith(cfg)

	restore := func(floor *heightsync.FloorIndex, ready bool, err error) heightSyncRestore {
		st.HeightSyncLastCompletedHeight = savedLast
		st.HeightSyncLatestTurnStart = savedStart
		return heightSyncRestore{tracker: tracker, floor: floor, ready: ready, err: err}
	}

	if st.LatestNonce == 0 {
		return restore(emptyFloor, true, nil)
	}

	if store != nil {
		savedForcedStart := st.HeightSyncForcedStart
		savedForcedEnd := st.HeightSyncForcedEnd
		savedCadence := st.HeightSyncCadenceSwallowUntil
		savedSwallowFe := st.HeightSyncSwallowFe
		savedTurnK := st.HeightSyncTurnK
		savedTurnSlots := st.HeightSyncTurnSlots
		savedReason := st.HeightSyncTurnReason

		foldTracker := heightsync.NewTurnTracker(slots, 0, hbCfg)
		foldFloor := heightsync.NewFloorIndexWith(cfg)
		err := storage.ReadDiffPages(store, st.EscrowID, 1, st.LatestNonce, func(page []types.DiffRecord) error {
			for _, rec := range page {
				for _, tx := range rec.Txs {
					if msg := tx.GetForceHeightSyncTurn(); msg != nil {
						_ = applyForceHeightSyncTurnTo(st, msg, rec.Nonce)
					}
				}
				observeHeightSync(st, foldTracker, foldFloor, rec.Nonce, rec.Txs, floorClaims(st, rec.Txs))
			}
			return nil
		})
		if err == nil {
			clearExpiredHeightSyncFlagsOf(st)
			return heightSyncRestore{tracker: foldTracker, floor: foldFloor, ready: true}
		}
		st.HeightSyncForcedStart = savedForcedStart
		st.HeightSyncForcedEnd = savedForcedEnd
		st.HeightSyncCadenceSwallowUntil = savedCadence
		st.HeightSyncSwallowFe = savedSwallowFe
		st.HeightSyncTurnK = savedTurnK
		st.HeightSyncTurnSlots = savedTurnSlots
		st.HeightSyncTurnReason = savedReason
		if snapFloor == nil {
			logging.Warn("heightsync: snapshot restore could not load diffs",
				"escrow_id", st.EscrowID, "error", err)
			tracker.SeedCompleted(savedLast, savedStart)
			return restore(emptyFloor, false, fmt.Errorf("%w: %v", types.ErrFloorNotRestored, err))
		}
		logging.Warn("heightsync: snapshot restore could not load diffs; using snapshot floor",
			"escrow_id", st.EscrowID, "error", err)
	} else if snapFloor == nil {
		return restore(emptyFloor, false, fmt.Errorf("%w: no inference store", types.ErrFloorNotRestored))
	}

	tracker.SeedCompleted(savedLast, savedStart)
	cloned := snapFloor.Clone()
	cloned.ApplyConfig(cfg)
	return restore(cloned, true, nil)
}

// See docs/height-floor.md, "The floor".
func floorClaims(st *types.EscrowState, txs []*types.DevshardTx) []heightsync.FloorClaim {
	claims := make([]heightsync.FloorClaim, 0, len(txs))
	for _, tx := range txs {
		h, hash, ok := heightsync.RefStamp(tx)
		if !ok {
			continue
		}
		signer := heightsync.SequencerSigner
		switch {
		case tx.GetHeightAck() != nil:
			signer = tx.GetHeightAck().SlotId
		case tx.GetFinishInference() != nil:
			signer = tx.GetFinishInference().ExecutorSlot
		case tx.GetConfirmStart() != nil:
			rec := st.Inferences[tx.GetConfirmStart().InferenceId]
			if rec == nil {
				continue
			}
			signer = rec.ExecutorSlot
		}
		claims = append(claims, heightsync.FloorClaim{
			Signer: signer,
			Height: h,
			Hash:   hash,
			TimeMs: stampObservedTimeMs(tx),
		})
	}
	return claims
}

func stampObservedTimeMs(tx *types.DevshardTx) int64 {
	if tx == nil {
		return 0
	}
	switch {
	case tx.GetStartInference() != nil:
		return tx.GetStartInference().GetObservedTimeMs()
	case tx.GetConfirmStart() != nil:
		return tx.GetConfirmStart().GetObservedTimeMs()
	case tx.GetFinishInference() != nil:
		return tx.GetFinishInference().GetObservedTimeMs()
	case tx.GetHeartbeat() != nil:
		return tx.GetHeartbeat().GetObservedTimeMs()
	case tx.GetHeightAck() != nil:
		return tx.GetHeightAck().GetObservedTimeMs()
	default:
		return 0
	}
}

func (sm *StateMachine) HeightSyncLatestTurnStart() uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.HeightSyncLatestTurnStart
}

func (sm *StateMachine) HeightSyncCloneTurnTracker() *heightsync.TurnTracker {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.turnTracker == nil {
		return nil
	}
	return sm.turnTracker.Clone()
}

func (sm *StateMachine) HeightSyncRepairDue() []heightsync.RepairDue {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.turnTracker == nil {
		return nil
	}
	return sm.turnTracker.RepairDueAll()
}

func (sm *StateMachine) HeightSyncArmingContext() (lastComplete uint64, degraded []uint64) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.turnTracker == nil {
		return 0, nil
	}
	return sm.turnTracker.ArmingContext()
}

func (sm *StateMachine) HeightSyncMissingAcks(turnStart uint64) []uint32 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.turnTracker == nil {
		return nil
	}
	return sm.turnTracker.MissingAcksDue(turnStart, sm.turnTracker.LastCompletedHeight())
}

func (sm *StateMachine) HeightSyncSlotsWithBlockAck() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.turnTracker == nil {
		return 0
	}
	return sm.turnTracker.SlotsWithBlockAck()
}

func (sm *StateMachine) HeightSyncBlockAckSlots() []uint32 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.turnTracker == nil {
		return nil
	}
	return sm.turnTracker.BlockAckSlots()
}

func (sm *StateMachine) HeightSyncTurnRecord(turnStart uint64) *heightsync.SyncTurnRecord {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.turnTracker == nil {
		return nil
	}
	return sm.turnTracker.Record(turnStart)
}

func (sm *StateMachine) HeightSyncMarks() []heightsync.AttributableMark {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.heightSyncMarks == nil {
		return nil
	}
	return sm.heightSyncMarks.All()
}
