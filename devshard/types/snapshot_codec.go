package types

import (
	"common/chainoracle/blocks/lightproof"
	"fmt"
	"sort"

	"devshard/signing"
	"time"

	"google.golang.org/protobuf/proto"
)

// EscrowStateToProto maps domain EscrowState to its protobuf wire form.
func EscrowStateToProto(state *EscrowState) *EscrowStateProto {
	if state == nil {
		return nil
	}

	group := make([]*SlotAssignmentProto, len(state.Group))
	for i := range state.Group {
		group[i] = &SlotAssignmentProto{
			SlotId:           state.Group[i].SlotID,
			ValidatorAddress: state.Group[i].ValidatorAddress,
		}
	}

	inferences := make(map[uint64]*InferenceRecordProto, len(state.Inferences))
	for id, rec := range state.Inferences {
		inferences[id] = inferenceRecordToProto(id, rec)
	}

	hostStats := make(map[uint32]*HostStatsProto, len(state.HostStats))
	for slotID, stats := range state.HostStats {
		hostStats[slotID] = &HostStatsProto{
			SlotId:               slotID,
			Missed:               stats.Missed,
			Invalid:              stats.Invalid,
			Cost:                 stats.Cost,
			RequiredValidations:  stats.RequiredValidations,
			CompletedValidations: stats.CompletedValidations,
			Validated:            stats.Validated,
			Finished:             stats.Finished,
			Assigned:             stats.Assigned,
		}
	}

	cfg := state.Config
	return &EscrowStateProto{
		MainnetCheckpoint:           checkpointToProto(state.MainnetCheckpoint),
		EscrowId:                    state.EscrowID,
		StateRootAndProtocolVersion: state.StateRootAndProtocolVersion,
		Config: &SessionConfigProto{
			MainnetAnchorHeight:       cfg.MainnetAnchorHeight,
			MainnetAnchorHash:         append([]byte(nil), cfg.MainnetAnchorHash...),
			RefusalTimeout:            cfg.RefusalTimeout,
			ExecutionTimeout:          cfg.ExecutionTimeout,
			TokenPrice:                cfg.TokenPrice,
			CreateDevshardFee:         cfg.CreateDevshardFee,
			FeePerNonce:               cfg.FeePerNonce,
			VoteThreshold:             cfg.VoteThreshold,
			ValidationRate:            cfg.ValidationRate,
			InferenceSealGraceNonces:  cfg.InferenceSealGraceNonces,
			InferenceSealGraceSeconds: cfg.InferenceSealGraceSeconds,
			AutoSealEveryNNonces:      cfg.AutoSealEveryNNonces,
			HeightsyncTimeoutClock:    cfg.HeightsyncTimeoutClock,
			ChatFrameJoin:             cfg.ChatFrameJoin,
			ChatFrameSignEvery:        cfg.ChatFrameSignEvery,
		},
		Group:                         group,
		Balance:                       state.Balance,
		Fees:                          state.Fees,
		Phase:                         uint32(state.Phase),
		FinalizeNonce:                 state.FinalizeNonce,
		Inferences:                    inferences,
		HostStats:                     hostStats,
		WarmKeyHistory:                warmKeyHistoryToProto(state.WarmKeyHistory),
		LatestNonce:                   state.LatestNonce,
		SealedAcc:                     append([]byte(nil), state.SealedAcc...),
		HeightSyncForcedStart:         state.HeightSyncForcedStart,
		HeightSyncForcedEnd:           state.HeightSyncForcedEnd,
		HeightSyncCadenceSwallowUntil: state.HeightSyncCadenceSwallowUntil,
		HeightSyncSwallowFe:           state.HeightSyncSwallowFe,
		HeightSyncTurnK:               state.HeightSyncTurnK,
		HeightSyncTurnSlots:           state.HeightSyncTurnSlots,
		HeightSyncTurnReason:          state.HeightSyncTurnReason,
	}
}

// EscrowStateFromProto maps protobuf wire form to domain EscrowState.
func EscrowStateFromProto(msg *EscrowStateProto) *EscrowState {
	if msg == nil {
		return nil
	}

	group := make([]SlotAssignment, len(msg.Group))
	for i, slot := range msg.Group {
		if slot == nil {
			continue
		}
		group[i] = SlotAssignment{
			SlotID:           slot.SlotId,
			ValidatorAddress: slot.ValidatorAddress,
		}
	}

	inferences := make(map[uint64]*InferenceRecord, len(msg.Inferences))
	for id, rec := range msg.Inferences {
		inferences[id] = inferenceRecordFromProto(rec)
	}

	hostStats := make(map[uint32]*HostStats, len(msg.HostStats))
	for slotID, stats := range msg.HostStats {
		if stats == nil {
			continue
		}
		hostStats[slotID] = &HostStats{
			Missed:               stats.Missed,
			Invalid:              stats.Invalid,
			Cost:                 stats.Cost,
			RequiredValidations:  stats.RequiredValidations,
			CompletedValidations: stats.CompletedValidations,
			Validated:            stats.Validated,
			Finished:             stats.Finished,
			Assigned:             stats.Assigned,
		}
	}

	var cfg SessionConfig
	if msg.Config != nil {
		p := msg.Config
		cfg = SessionConfig{
			MainnetAnchorHeight:       p.MainnetAnchorHeight,
			MainnetAnchorHash:         append([]byte(nil), p.MainnetAnchorHash...),
			RefusalTimeout:            p.RefusalTimeout,
			ExecutionTimeout:          p.ExecutionTimeout,
			TokenPrice:                p.TokenPrice,
			CreateDevshardFee:         p.CreateDevshardFee,
			FeePerNonce:               p.FeePerNonce,
			VoteThreshold:             p.VoteThreshold,
			ValidationRate:            p.ValidationRate,
			InferenceSealGraceNonces:  p.InferenceSealGraceNonces,
			InferenceSealGraceSeconds: p.InferenceSealGraceSeconds,
			AutoSealEveryNNonces:      p.AutoSealEveryNNonces,
			HeightsyncTimeoutClock:    p.HeightsyncTimeoutClock,
			ChatFrameJoin:             p.ChatFrameJoin,
			ChatFrameSignEvery:        p.ChatFrameSignEvery,
		}
	}

	return &EscrowState{
		MainnetCheckpoint:             checkpointFromProto(msg.MainnetCheckpoint),
		EscrowID:                      msg.EscrowId,
		StateRootAndProtocolVersion:   msg.StateRootAndProtocolVersion,
		Config:                        cfg,
		Group:                         group,
		Balance:                       msg.Balance,
		Fees:                          msg.Fees,
		Phase:                         SessionPhase(msg.Phase),
		FinalizeNonce:                 msg.FinalizeNonce,
		Inferences:                    inferences,
		HostStats:                     hostStats,
		WarmKeyHistory:                warmKeyHistoryFromProto(msg.WarmKeyHistory),
		LatestNonce:                   msg.LatestNonce,
		SealedAcc:                     append([]byte(nil), msg.SealedAcc...),
		HeightSyncForcedStart:         msg.GetHeightSyncForcedStart(),
		HeightSyncForcedEnd:           msg.GetHeightSyncForcedEnd(),
		HeightSyncCadenceSwallowUntil: msg.GetHeightSyncCadenceSwallowUntil(),
		HeightSyncSwallowFe:           msg.GetHeightSyncSwallowFe(),
		HeightSyncTurnK:               msg.GetHeightSyncTurnK(),
		HeightSyncTurnSlots:           msg.GetHeightSyncTurnSlots(),
		HeightSyncTurnReason:          msg.GetHeightSyncTurnReason(),
	}
}

// MarshalStateSnapshotProto serializes a state snapshot envelope to protobuf.
// heightSyncFloor is derived RAM (not hashed); nil omits the field so legacy
// readers still load the hashed EscrowState.
func MarshalStateSnapshotProto(state *EscrowState, committedEntries map[uint64][]byte, sealedNonces map[uint64]uint64, heightSyncFloor *FloorIndexProto) ([]byte, error) {
	msg := &StateSnapshotProto{
		State:            EscrowStateToProto(state),
		CommittedEntries: cloneBytesMap(committedEntries),
		SealedNonces:     cloneUint64Map(sealedNonces),
		HeightSyncFloor:  heightSyncFloor,
	}
	return proto.Marshal(msg)
}

// UnmarshalStateSnapshotProto deserializes a protobuf state snapshot envelope.
// A nil height-sync floor means the snapshot predates the field (rebuild from the journal).
func UnmarshalStateSnapshotProto(data []byte) (*EscrowState, map[uint64][]byte, map[uint64]uint64, *FloorIndexProto, error) {
	msg := &StateSnapshotProto{}
	if err := proto.Unmarshal(data, msg); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("unmarshal state snapshot proto: %w", err)
	}
	if msg.State == nil {
		return nil, nil, nil, nil, fmt.Errorf("unmarshal state snapshot proto: missing state")
	}
	if len(msg.State.ProtoReflect().GetUnknown()) > 0 {
		// Field 11 was the v6 warm_keys map, reserved since v7. A snapshot
		// that carries it belongs to a session of an earlier protocol, whose
		// key rule this binary does not implement: refusing it here keeps a
		// v6 session from continuing under the v7 rule with its bindings
		// silently dropped.
		return nil, nil, nil, nil, ErrSnapshotFromEarlierProtocol
	}
	return EscrowStateFromProto(msg.State), cloneBytesMap(msg.CommittedEntries), cloneUint64Map(msg.SealedNonces), msg.HeightSyncFloor, nil
}

func inferenceRecordToProto(id uint64, rec *InferenceRecord) *InferenceRecordProto {
	if rec == nil {
		return &InferenceRecordProto{InferenceId: id}
	}
	return &InferenceRecordProto{
		InferenceId:          id,
		Status:               uint32(rec.Status),
		ExecutorSlot:         rec.ExecutorSlot,
		Model:                rec.Model,
		PromptHash:           append([]byte(nil), rec.PromptHash...),
		ResponseHash:         append([]byte(nil), rec.ResponseHash...),
		ServedHash:           append([]byte(nil), rec.ServedHash...),
		InputLength:          rec.InputLength,
		MaxTokens:            rec.MaxTokens,
		InputTokens:          rec.InputTokens,
		OutputTokens:         rec.OutputTokens,
		ReservedCost:         rec.ReservedCost,
		ActualCost:           rec.ActualCost,
		StartedAt:            rec.StartedAt,
		ConfirmedAt:          rec.ConfirmedAt,
		StartedAtHeight:      rec.StartedAtHeight,
		StartedAtBlockHash:   append([]byte(nil), rec.StartedAtBlockHash...),
		ConfirmedAtHeight:    rec.ConfirmedAtHeight,
		ConfirmedAtBlockHash: append([]byte(nil), rec.ConfirmedAtBlockHash...),
		StartedAtTimeMs:      rec.StartedAtTimeMs,
		ConfirmedAtTimeMs:    rec.ConfirmedAtTimeMs,
		VotesValid:           rec.VotesValid,
		VotesInvalid:         rec.VotesInvalid,
		ValidatedBy:          rec.ValidatedBy.Bytes(),
	}
}

func inferenceRecordFromProto(msg *InferenceRecordProto) *InferenceRecord {
	if msg == nil {
		return &InferenceRecord{}
	}
	return &InferenceRecord{
		Status:               InferenceStatus(msg.Status),
		ExecutorSlot:         msg.ExecutorSlot,
		Model:                msg.Model,
		PromptHash:           append([]byte(nil), msg.PromptHash...),
		ResponseHash:         append([]byte(nil), msg.ResponseHash...),
		ServedHash:           append([]byte(nil), msg.ServedHash...),
		InputLength:          msg.InputLength,
		MaxTokens:            msg.MaxTokens,
		InputTokens:          msg.InputTokens,
		OutputTokens:         msg.OutputTokens,
		ReservedCost:         msg.ReservedCost,
		ActualCost:           msg.ActualCost,
		StartedAt:            msg.StartedAt,
		ConfirmedAt:          msg.ConfirmedAt,
		StartedAtHeight:      msg.StartedAtHeight,
		StartedAtBlockHash:   append([]byte(nil), msg.StartedAtBlockHash...),
		ConfirmedAtHeight:    msg.ConfirmedAtHeight,
		ConfirmedAtBlockHash: append([]byte(nil), msg.ConfirmedAtBlockHash...),
		StartedAtTimeMs:      msg.StartedAtTimeMs,
		ConfirmedAtTimeMs:    msg.ConfirmedAtTimeMs,
		VotesValid:           msg.VotesValid,
		VotesInvalid:         msg.VotesInvalid,
		ValidatedBy:          Bitmap128FromBytes(msg.ValidatedBy),
	}
}

func cloneBytesMap(src map[uint64][]byte) map[uint64][]byte {
	if len(src) == 0 {
		return nil
	}
	out := make(map[uint64][]byte, len(src))
	for k, v := range src {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

func cloneUint64Map(src map[uint64]uint64) map[uint64]uint64 {
	if len(src) == 0 {
		return nil
	}
	out := make(map[uint64]uint64, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// warmKeyHistoryToProto flattens the history in slot order and binding order.
func warmKeyHistoryToProto(h signing.WarmKeyHistory) []*WarmKeyBindingProto {
	if len(h) == 0 {
		return nil
	}
	slots := make([]uint32, 0, len(h))
	for slot := range h {
		slots = append(slots, slot)
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	var out []*WarmKeyBindingProto
	for _, slot := range slots {
		for _, b := range h[slot] {
			out = append(out, &WarmKeyBindingProto{
				SlotId:         slot,
				Address:        b.Addr,
				FromNonce:      b.FromNonce,
				GrantId:        b.GrantID,
				RevokedAtNonce: b.RevokedAtNonce,
			})
		}
	}
	return out
}

// warmKeyHistoryFromProto rebuilds the history, keeping the binding order of
// the wire form within each slot.
func warmKeyHistoryFromProto(entries []*WarmKeyBindingProto) signing.WarmKeyHistory {
	h := make(signing.WarmKeyHistory, len(entries))
	for _, e := range entries {
		if e == nil {
			continue
		}
		h[e.SlotId] = append(h[e.SlotId], signing.WarmKeyBinding{
			Addr:           e.Address,
			FromNonce:      e.FromNonce,
			GrantID:        e.GrantId,
			RevokedAtNonce: e.RevokedAtNonce,
		})
	}
	return h
}

func checkpointToProto(cp lightproof.Checkpoint) *MainnetCheckpointProto {
	if cp.Height == 0 {
		return nil
	}
	var ns int64
	if !cp.Time.IsZero() {
		ns = cp.Time.UnixNano()
	}
	return &MainnetCheckpointProto{Height: cp.Height, Hash: append([]byte(nil), cp.Hash...), NextValidatorsHash: append([]byte(nil), cp.NextValidatorsHash...), TimeUnixNano: ns, ChainId: cp.ChainID}
}
func checkpointFromProto(cp *MainnetCheckpointProto) lightproof.Checkpoint {
	if cp == nil {
		return lightproof.Checkpoint{}
	}
	var t time.Time
	if cp.TimeUnixNano != 0 {
		t = time.Unix(0, cp.TimeUnixNano).UTC()
	}
	return lightproof.Checkpoint{Height: cp.Height, Hash: append([]byte(nil), cp.Hash...), NextValidatorsHash: append([]byte(nil), cp.NextValidatorsHash...), Time: t, ChainID: cp.ChainId}
}
