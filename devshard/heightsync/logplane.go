package heightsync

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"common/chainoracle/blocks"
	"devshard/logging"
	"devshard/signing"
	"devshard/types"
)

var (
	ErrHeightRegression = errors.New("INVALID(height_regression)")
	ErrBadFraming       = errors.New("INVALID(bad_framing)")
	ErrAckSigInvalid    = errors.New("INVALID(ack_sig_invalid)")
	ErrAckCausality     = errors.New("INVALID(ack_causality)")
	ErrStrongRequired   = errors.New("INVALID(strong_required)")
)

const MaxObservedBlockHashBytes = 32

const MaxMainnetBlockHashHexChars = MaxObservedBlockHashBytes * 2

const MaxOriginSignatureBytes = 65

// See devshard/docs/height-sync-errors-and-disputes.md#optional-inputs.
type LogPlaneInput struct {
	Nonce        uint64
	Txs          []*types.DevshardTx
	Sec          *HeightSyncSection
	LocalAligned uint64
	Oracle       blocks.BlockOracle
	RequestLeg   *RequestLegEvidence
	Floor        *FloorIndex
}

type LogPlaneState struct {
	SlotsNum   uint64
	SlotKeys   map[uint32]string
	WarmKeys   map[uint32]string
	AcceptWarm func(slotID uint32, recovered, expected string) bool
	Verifier   signing.Verifier
	Tracker    *TurnTracker
	Floor      *FloorIndex
	Cfg        HeartbeatConfig
	EscrowID   string
}

type LogPlaneResult struct {
	Err           error
	Reason        string
	Marks         []AttributableMark
	DeferredFails []AttributableMark
	Suppressed    int
	limit         int
}

const MaxEnvelopeBindingMarks = 256

const MaxDiffLogPlaneMarks = DefaultMarkLogCapacity

func (r LogPlaneResult) invalid(err error, reason string) LogPlaneResult {
	r.Err = err
	r.Reason = reason
	return r
}

// See devshard/docs/height-sync-errors-and-disputes.md#marks-are-bounded-and-counted-once.
func (r *LogPlaneResult) mark(m AttributableMark) {
	if !r.admit() {
		return
	}
	r.Marks = append(r.Marks, m)
}

func (r *LogPlaneResult) admit() bool {
	if r.limit > 0 && len(r.Marks) >= r.limit {
		r.Suppressed++
		return false
	}
	return true
}

// See devshard/docs/height-sync-errors-and-disputes.md#log-plane-checks-edge-cases.
func CheckDiffLogPlane(ctx context.Context, in LogPlaneInput, st LogPlaneState) LogPlaneResult {
	st.Cfg = st.Cfg.withDefaults()
	if st.SlotsNum == 0 {
		st.SlotsNum = 1
	}
	out := LogPlaneResult{limit: MaxDiffLogPlaneMarks}

	hbs, acks := collectLogPlaneTxs(in.Nonce, in.Txs)

	if err := checkL1(in.Nonce, hbs, acks, st); err != nil {
		logLogPlane(in.Nonce, 0, "L1", "INVALID", err.Error(), "escrow", st.EscrowID)
		return out.invalid(err, "bad_framing")
	}
	if err := checkL2(acks, st); err != nil {
		logLogPlane(in.Nonce, 0, "L2", "INVALID", err.Error(), "escrow", st.EscrowID)
		return out.invalid(err, "ack_sig_invalid")
	}
	if err := checkL3(hbs, acks, st); err != nil {
		logLogPlane(in.Nonce, 0, "L3", "INVALID", err.Error(), "escrow", st.EscrowID)
		return out.invalid(err, "ack_causality")
	}
	if err := checkL0(in.Nonce, in.Txs, st, &out); err != nil {
		return out.invalid(err, "height_regression")
	}
	if err := checkL0b(in.Nonce, in.Txs, st); err != nil {
		return out.invalid(err, "height_regression")
	}

	idx := newTurnIndex(hbs, st)
	checkL7(hbs, acks, idx, st.Tracker, in.Nonce, &out)

	if in.Floor == nil {
		in.Floor = st.Floor
	}
	if in.Sec != nil {
		checkL4(in, hbs, acks, idx, &out)
		checkL5a(in, hbs, acks, idx, st.Cfg, &out)
	}
	checkL6(ctx, in, hbs, acks, idx, &out)

	if out.Err == nil {
		logLogPlane(in.Nonce, 0, "ok", "OK", "")
	}
	return out
}

func CheckEnvelopeBinding(in LogPlaneInput, cfg HeartbeatConfig) []AttributableMark {
	if in.Sec == nil {
		return nil
	}
	if err := CheckSectionWireBounds(in.Sec); err != nil {
		logLogPlane(in.Nonce, 0, "edge", "SKIP", err.Error())
		return nil
	}
	cfg = cfg.withDefaults()
	out := LogPlaneResult{limit: MaxEnvelopeBindingMarks}
	hbs, acks := collectLogPlaneTxs(in.Nonce, in.Txs)
	idx := newTurnIndex(hbs, LogPlaneState{Cfg: cfg})
	checkL4(in, hbs, acks, idx, &out)
	checkL5a(in, hbs, acks, idx, cfg, &out)
	if out.Suppressed > 0 {
		logging.Warn("heightsync: envelope binding marks capped",
			LogFieldSubsystem, "heightsync",
			LogFieldNonce, in.Nonce,
			"kept", len(out.Marks),
			"suppressed", out.Suppressed)
	}
	return out.Marks
}

type heartbeatRef struct {
	nonce uint64
	hb    *types.MsgHeartbeat
}

type ackRef struct {
	nonce uint64
	ack   *types.MsgHeightAck
}

func collectLogPlaneTxs(diffNonce uint64, txs []*types.DevshardTx) ([]heartbeatRef, []ackRef) {
	var hbs []heartbeatRef
	var acks []ackRef
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if hb := tx.GetHeartbeat(); hb != nil {
			hbs = append(hbs, heartbeatRef{nonce: diffNonce, hb: hb})
		}
		if ack := tx.GetHeightAck(); ack != nil {
			acks = append(acks, ackRef{nonce: diffNonce, ack: ack})
		}
	}
	return hbs, acks
}

// See devshard/docs/height-sync-errors-and-disputes.md#l1-bounds.
func checkL1(nonce uint64, hbs []heartbeatRef, acks []ackRef, st LogPlaneState) error {
	_ = nonce
	for _, ref := range hbs {
		hb := ref.hb
		if hb.SlotsNum != st.SlotsNum {
			return fmt.Errorf("%w: slots_num %d != group %d", ErrBadFraming, hb.SlotsNum, st.SlotsNum)
		}
		if len(hb.ObservedBlockHash) > MaxObservedBlockHashBytes {
			return fmt.Errorf("%w: observed_block_hash len %d", ErrBadFraming, len(hb.ObservedBlockHash))
		}
		if len(hb.SyncVector) > int(st.SlotsNum) {
			return fmt.Errorf("%w: sync_vector len %d for slots_num %d", ErrBadFraming, len(hb.SyncVector), st.SlotsNum)
		}
	}
	for _, ref := range acks {
		ack := ref.ack
		if ack.RefNonce == 0 {
			return fmt.Errorf("%w: ack ref_nonce 0", ErrBadFraming)
		}
		if uint64(ack.SlotId) >= st.SlotsNum {
			return fmt.Errorf("%w: slot %d >= %d", ErrBadFraming, ack.SlotId, st.SlotsNum)
		}
		if !PeerSeenByteLenValid(ack.PeerSeen, uint32(st.SlotsNum)) {
			return fmt.Errorf("%w: peer_seen len %d for slots_num %d", ErrBadFraming, len(ack.PeerSeen), st.SlotsNum)
		}
		if len(ack.ObservedBlockHash) > MaxObservedBlockHashBytes {
			return fmt.Errorf("%w: observed_block_hash len %d", ErrBadFraming, len(ack.ObservedBlockHash))
		}
	}
	return nil
}

func peerSeenMaxBytes(slots uint64) int {
	if slots == 0 {
		return 0
	}
	return int((slots + 7) / 8)
}

func PeerSeenByteLenValid(bits []byte, slotsNum uint32) bool {
	n := len(bits)
	if slotsNum == 0 {
		return n == 0
	}
	return 8*n >= int(slotsNum) && n <= peerSeenMaxBytes(uint64(slotsNum))
}

// See devshard/docs/height-sync-errors-and-disputes.md#l2-accepts-the-identities-settlement-accepts.
func checkL2(acks []ackRef, st LogPlaneState) error {
	if st.Verifier == nil {
		if len(acks) == 0 {
			return nil
		}
		return fmt.Errorf("%w: verifier required", ErrAckSigInvalid)
	}
	actors := st.actors()
	for _, ref := range acks {
		key, ok := st.SlotKeys[ref.ack.SlotId]
		if !ok || key == "" {
			return fmt.Errorf("%w: no key for slot %d", ErrAckSigInvalid, ref.ack.SlotId)
		}
		recovered, err := RecoverAckSigner(st.Verifier, ref.ack)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrAckSigInvalid, err)
		}
		if !actors.Allows(ref.ack.SlotId, recovered) {
			return fmt.Errorf("%w: signer %q != slot key %q", ErrAckSigInvalid, recovered, key)
		}
	}
	return nil
}

func (st LogPlaneState) actors() signing.SlotActors {
	return signing.SlotActors{
		SlotKeys:   st.SlotKeys,
		WarmKeys:   st.WarmKeys,
		AcceptWarm: st.AcceptWarm,
	}
}

func checkL3(hbs []heartbeatRef, acks []ackRef, st LogPlaneState) error {
	inDiff := make(map[uint64]struct{}, len(hbs))
	for _, ref := range hbs {
		inDiff[ref.nonce] = struct{}{}
	}
	for _, ref := range acks {
		ack := ref.ack
		if _, ok := inDiff[ack.RefNonce]; ok {
			continue
		}
		if st.Tracker != nil {
			if _, ok := st.Tracker.HeartbeatTurn(ack.RefNonce); ok {
				continue
			}
		}
		return fmt.Errorf("%w: ref_nonce %d has no heartbeat", ErrAckCausality, ack.RefNonce)
	}
	return nil
}

// See devshard/docs/height-sync-errors-and-disputes.md#l0-above-the-floor-is-a-mark.
func checkL0(nonce uint64, txs []*types.DevshardTx, st LogPlaneState, out *LogPlaneResult) error {
	if st.Floor == nil {
		return nil
	}
	for _, tx := range txs {
		h, _, ok := RefStamp(tx)
		if !ok {
			continue
		}
		m, ok := RefProducingNonce(nonce, tx)
		if !ok {
			continue
		}
		floor, _, known := st.Floor.AsOf(m)
		if !known || floor == 0 {
			continue
		}
		if h < floor {
			err := fmt.Errorf("%w: %s height %d < floor %d as of nonce %d",
				ErrHeightRegression, refLegName(tx), h, floor, m)
			logLogPlane(nonce, 0, "L0", "INVALID", err.Error(),
				"escrow", st.EscrowID,
				LogFieldLeg, refLegName(tx),
				LogFieldHeight, h,
				LogFieldFloor, floor,
				LogFieldProducingNonce, m,
			)
			return err
		}
		if SequencerComposed(tx) && h > floor {
			detail := fmt.Sprintf("%s height %d > floor %d as of nonce %d",
				refLegName(tx), h, floor, m)
			out.mark(AttributableMark{
				Kind:   MarkHeightUnbacked,
				Nonce:  nonce,
				Detail: detail,
			})
			logLogPlaneMisbehaviour(nonce, 0, "L0", string(MarkHeightUnbacked),
				"escrow", st.EscrowID,
				LogFieldDetail, detail,
				LogFieldLeg, refLegName(tx),
				LogFieldHeight, h,
				LogFieldFloor, floor,
				LogFieldProducingNonce, m,
			)
		}
	}
	return nil
}

func refLegName(tx *types.DevshardTx) string {
	switch {
	case tx.GetStartInference() != nil:
		return "start"
	case tx.GetConfirmStart() != nil:
		return "confirm"
	case tx.GetFinishInference() != nil:
		return "finish"
	case tx.GetHeartbeat() != nil:
		return "heartbeat"
	case tx.GetHeightAck() != nil:
		return "ack"
	}
	return "stamp"
}

// See devshard/docs/height-sync-errors-and-disputes.md#l0b-compares-one-signer-with-itself.
func checkL0b(nonce uint64, txs []*types.DevshardTx, st LogPlaneState) error {
	type infStamps struct {
		confirm, finish       uint64
		hasConfirm, hasFinish bool
	}
	byID := make(map[uint64]*infStamps)
	stamp := func(id uint64) *infStamps {
		s := byID[id]
		if s == nil {
			s = &infStamps{}
			byID[id] = s
		}
		return s
	}
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if conf := tx.GetConfirmStart(); conf != nil {
			if h, ok := inferenceStamp(conf); ok {
				s := stamp(conf.InferenceId)
				s.hasConfirm, s.confirm = true, h
			}
		}
		if fin := tx.GetFinishInference(); fin != nil {
			if h, ok := inferenceStamp(fin); ok {
				s := stamp(fin.InferenceId)
				s.hasFinish, s.finish = true, h
			}
		}
	}
	for id, s := range byID {
		if s.hasConfirm && s.hasFinish && s.finish < s.confirm {
			err := fmt.Errorf("%w: inference %d finish %d < confirm %d", ErrHeightRegression, id, s.finish, s.confirm)
			logLogPlane(nonce, 0, "L0b", "INVALID", err.Error(),
				"escrow", st.EscrowID,
				LogFieldLeg, "finish",
				LogFieldHeight, s.finish,
				"confirm_height", s.confirm,
				"inference_id", id,
			)
			return err
		}
	}
	return nil
}

func inferenceStamp(msg any) (uint64, bool) {
	type stamped interface {
		GetObservedHeight() uint64
		GetObservedBlockHash() []byte
	}
	s, ok := msg.(stamped)
	if !ok {
		return 0, false
	}
	if !StampPresent(s.GetObservedBlockHash()) {
		return 0, false
	}
	return s.GetObservedHeight(), true
}

// See devshard/docs/height-sync-implementation.md#a-turn-is-named-by-its-first-nonce.
type turnIndex struct {
	byHeartbeat map[uint64]uint64
	tracker     *TurnTracker
}

func newTurnIndex(hbs []heartbeatRef, st LogPlaneState) turnIndex {
	idx := turnIndex{
		byHeartbeat: make(map[uint64]uint64, len(hbs)),
		tracker:     st.Tracker,
	}
	var openStart, openEnd uint64
	if st.Tracker != nil {
		if rec := st.Tracker.Latest(); rec != nil {
			openStart, openEnd = rec.RequestSpan[0], rec.RequestSpan[1]
		}
	}
	for _, ref := range hbs {
		if openStart != 0 && ref.nonce >= openStart && ref.nonce <= openEnd {
			idx.byHeartbeat[ref.nonce] = openStart
			continue
		}
		slots := ref.hb.SlotsNum
		if slots == 0 {
			slots = st.SlotsNum
		}
		if slots == 0 {
			slots = 1
		}
		openStart, openEnd = ref.nonce, addSat(ref.nonce, slots-1)
		idx.byHeartbeat[ref.nonce] = openStart
	}
	return idx
}

func (idx turnIndex) forHeartbeat(nonce uint64) uint64 {
	return idx.byHeartbeat[nonce]
}

func (idx turnIndex) forAck(refNonce uint64) uint64 {
	if start, ok := idx.byHeartbeat[refNonce]; ok {
		return start
	}
	if idx.tracker != nil {
		if start, ok := idx.tracker.HeartbeatTurn(refNonce); ok {
			return start
		}
	}
	return 0
}

func checkL7(hbs []heartbeatRef, acks []ackRef, idx turnIndex, tracker *TurnTracker, nonce uint64, out *LogPlaneResult) {
	acksByTurn := make(map[uint64]map[uint32]AckRecord, len(acks))
	for _, ref := range acks {
		if ref.ack == nil {
			continue
		}
		turn := idx.forAck(ref.ack.RefNonce)
		m := acksByTurn[turn]
		if m == nil {
			m = make(map[uint32]AckRecord)
			acksByTurn[turn] = m
		}
		m[ref.ack.SlotId] = AckRecord{
			Nonce:     nonce,
			Height:    ref.ack.ObservedHeight,
			Hash:      append([]byte(nil), ref.ack.ObservedBlockHash...),
			SyncState: ref.ack.SyncState,
		}
	}
	for _, ref := range hbs {
		if len(ref.hb.SyncVector) == 0 {
			continue
		}
		turn := idx.forHeartbeat(ref.nonce)
		prevStart := tracker.TurnBefore(turn)
		logAcks := map[uint32]AckRecord{}
		if prev := tracker.Record(prevStart); prev != nil {
			logAcks = prev.Acks
		}
		if extra := acksByTurn[prevStart]; extra != nil {
			for slot, a := range extra {
				logAcks[slot] = a
			}
		}
		for _, c := range CheckVectorAgainstLog(ref.hb.SyncVector, logAcks) {
			out.mark(AttributableMark{
				Kind:      MarkVectorContradiction,
				Slot:      c.Slot,
				TurnStart: turn,
				Nonce:     nonce,
				Detail:    fmt.Sprintf("ACKED nonce=%d h=%d missing from log", c.ClaimedNonce, c.ClaimedH),
			})
			logLogPlane(nonce, c.Slot, "L7", "MARK", "vector_contradiction")
		}
	}
}

// See devshard/docs/height-sync-errors-and-disputes.md#l4-ties-both-legs-to-one-producer-rule.
func checkL4(in LogPlaneInput, hbs []heartbeatRef, acks []ackRef, idx turnIndex, out *LogPlaneResult) {
	sec := in.Sec
	if !IsAnchorSection(sec) {
		return
	}
	envH := uint64(sec.MainnetHeight)
	expect := func(m uint64) (uint64, bool) {
		if in.Floor == nil {
			return envH, false
		}
		floor, _, known := in.Floor.AsOf(m)
		if !known {
			return envH, false
		}
		if floor > envH {
			return floor, true
		}
		return envH, true
	}
	bad := func(h, want uint64, exact bool) bool {
		if exact {
			return h != want
		}
		return h < want
	}
	if sec.Direction == "response" {
		var blob, sig []byte
		ready := false
		for _, ref := range acks {
			if !StampPresent(ref.ack.ObservedBlockHash) {
				continue
			}
			m, _ := RefProducingNonce(in.Nonce, &types.DevshardTx{
				Tx: &types.DevshardTx_HeightAck{HeightAck: ref.ack},
			})
			want, exact := expect(m)
			if !bad(ref.ack.ObservedHeight, want, exact) {
				continue
			}
			if !out.admit() {
				continue
			}
			if !ready {
				blob, _ = CanonicalOriginBytes(sec)
				blob = capMarkBlob(blob)
				sig = append([]byte(nil), sec.SenderSignature...)
				ready = true
			}
			out.mark(AttributableMark{
				Kind:      MarkDisputeOriginator,
				Slot:      ref.ack.SlotId,
				TurnStart: idx.forAck(ref.ack.RefNonce),
				Nonce:     in.Nonce,
				Blob:      blob,
				Sig:       sig,
				Detail: fmt.Sprintf("ack height %d != max(response section %d, floor) = %d",
					ref.ack.ObservedHeight, envH, want),
			})
			logLogPlane(in.Nonce, ref.ack.SlotId, "L4", "MARK", "dispute_originator")
		}
		return
	}
	if isCarryForwardAnchor(sec) {
		return
	}
	var blob, sig []byte
	var ts int64
	escrow := ""
	ready := false
	for _, ref := range hbs {
		if !StampPresent(ref.hb.ObservedBlockHash) {
			continue
		}
		m, _ := RefProducingNonce(in.Nonce, &types.DevshardTx{
			Tx: &types.DevshardTx_Heartbeat{Heartbeat: ref.hb},
		})
		want, exact := expect(m)
		if !bad(ref.hb.ObservedHeight, want, exact) {
			continue
		}
		if !out.admit() {
			continue
		}
		if !ready && in.RequestLeg != nil {
			blob = CanonicalRequestLegBytes(in.RequestLeg.EscrowID, in.RequestLeg.Body, in.RequestLeg.Timestamp)
			sig = in.RequestLeg.Sig
			ts = in.RequestLeg.Timestamp
			escrow = in.RequestLeg.EscrowID
		}
		ready = true
		out.mark(AttributableMark{
			Kind:      MarkDisputeCarrier,
			TurnStart: idx.forHeartbeat(ref.nonce),
			Nonce:     in.Nonce,
			Blob:      blob,
			Sig:       sig,
			EscrowID:  escrow,
			Timestamp: ts,
			Detail: fmt.Sprintf("heartbeat height %d != max(request section %d, floor) = %d",
				ref.hb.ObservedHeight, envH, want),
		})
		logLogPlane(in.Nonce, 0, "L4", "MARK", "dispute_carrier")
	}
}

func checkL5a(in LogPlaneInput, hbs []heartbeatRef, acks []ackRef, idx turnIndex, cfg HeartbeatConfig, out *LogPlaneResult) {
	if in.LocalAligned == 0 {
		return
	}
	d := cfg.DeltaBlocks
	check := func(h uint64, hash []byte, slot uint32, turn uint64, who string) {
		if !StampPresent(hash) {
			return
		}
		if absU64(h, in.LocalAligned) <= d {
			return
		}
		if !out.admit() {
			return
		}
		out.mark(AttributableMark{
			Kind:      MarkAdmissionDelta,
			Slot:      slot,
			TurnStart: turn,
			Nonce:     in.Nonce,
			Detail:    fmt.Sprintf("%s height %d |Δ| vs local %d > D=%d", who, h, in.LocalAligned, d),
		})
		logLogPlane(in.Nonce, slot, "L5a", "MARK", "l5a_admission")
	}
	for _, ref := range hbs {
		check(ref.hb.ObservedHeight, ref.hb.ObservedBlockHash, 0, idx.forHeartbeat(ref.nonce), "heartbeat")
	}
	for _, ref := range acks {
		check(ref.ack.ObservedHeight, ref.ack.ObservedBlockHash, ref.ack.SlotId, idx.forAck(ref.ack.RefNonce), "ack")
	}
}

// See devshard/docs/height-sync-errors-and-disputes.md#l6-blames-the-author-of-the-pair.
func checkL6(ctx context.Context, in LogPlaneInput, hbs []heartbeatRef, acks []ackRef, idx turnIndex, out *LogPlaneResult) {
	if in.Oracle == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	check := func(h uint64, hash []byte, slot uint32, turn, producedAt uint64) {
		if !StampPresent(hash) || h == 0 {
			return
		}
		hdr, err := in.Oracle.At(ctx, int64(h))
		if err != nil || hdr == nil {
			return
		}
		if blocks.IsDummyHeader(hdr) {
			return
		}
		if bytes.Equal(hdr.BlockHash, hash) {
			return
		}
		if !out.admit() {
			return
		}
		m := AttributableMark{
			Kind:      MarkDeferredFail,
			Slot:      slot,
			TurnStart: turn,
			Nonce:     in.Nonce,
			Blob:      append([]byte(nil), hash...),
			Detail:    fmt.Sprintf("hash at height %d != oracle %s", h, hex.EncodeToString(hdr.BlockHash)),
		}
		if origin, ok := carriedFrom(in.Floor, producedAt, h, hash); ok {
			m.Origin = FloorAuthorLabel(origin.Author)
			m.OriginNonce = origin.Nonce
			m.Detail += fmt.Sprintf("; carried from F(%d), set by %s at nonce %d",
				producedAt, m.Origin, origin.Nonce)
		}
		out.DeferredFails = append(out.DeferredFails, m)
		out.Marks = append(out.Marks, m)
		logLogPlane(in.Nonce, slot, "L6", "DEFERRED_FAIL", m.Detail)
	}
	for _, ref := range hbs {
		check(ref.hb.ObservedHeight, ref.hb.ObservedBlockHash, 0, idx.forHeartbeat(ref.nonce), in.Nonce)
	}
	for _, ref := range acks {
		check(ref.ack.ObservedHeight, ref.ack.ObservedBlockHash, ref.ack.SlotId,
			idx.forAck(ref.ack.RefNonce), ref.ack.RefNonce+1)
	}
}

func carriedFrom(floor *FloorIndex, producedAt, h uint64, hash []byte) (FloorPoint, bool) {
	if floor == nil {
		return FloorPoint{}, false
	}
	p, known := floor.PointAsOf(producedAt)
	if !known || p.Height != h || !bytes.Equal(p.Hash, hash) {
		return FloorPoint{}, false
	}
	return p, true
}

func absU64(a, b uint64) uint64 {
	if a > b {
		return a - b
	}
	return b - a
}

func logLogPlane(nonce uint64, slot uint32, check, verdict, reason string, extra ...any) {
	kvs := logPlaneFields(nonce, slot, check, verdict, reason, extra...)
	switch verdict {
	case "INVALID":
		logging.Error("heightsync: logplane", kvs...)
	default:
		logging.Debug("heightsync: logplane", kvs...)
	}
}

func logLogPlaneMisbehaviour(nonce uint64, slot uint32, check, reason string, extra ...any) {
	logging.Error("heightsync: logplane",
		logPlaneFields(nonce, slot, check, "MARK", reason, extra...)...)
}

func logPlaneFields(nonce uint64, slot uint32, check, verdict, reason string, extra ...any) []any {
	kvs := []any{
		LogFieldSubsystem, "heightsync",
		LogFieldNonce, nonce,
		LogFieldCheck, check,
		LogFieldVerdict, verdict,
	}
	if slot != 0 {
		kvs = append(kvs, "slot", slot)
	}
	if reason != "" {
		kvs = append(kvs, LogFieldReason, reason)
	}
	return append(kvs, extra...)
}
