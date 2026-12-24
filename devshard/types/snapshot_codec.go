package types

import (
	"fmt"
	"slices"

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
	var openings map[uint64]uint64
	for id, rec := range state.Inferences {
		if rec != nil && rec.UsageChallengeOpenedAtNonce != 0 {
			if openings == nil {
				openings = make(map[uint64]uint64)
			}
			openings[id] = rec.UsageChallengeOpenedAtNonce
		}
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

	warmKeys := make(map[uint32]string, len(state.WarmKeys))
	for slotID, addr := range state.WarmKeys {
		warmKeys[slotID] = addr
	}

	cfg := state.Config
	return &EscrowStateProto{
		EscrowId:                    state.EscrowID,
		StateRootAndProtocolVersion: state.StateRootAndProtocolVersion,
		Config: &SessionConfigProto{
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
		WarmKeys:                      warmKeys,
		LatestNonce:                   state.LatestNonce,
		LastDiffRoot:                  slices.Clone(state.LastDiffRoot),
		UsageChallengeOpeningNonces:   openings,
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
		inferences[id].UsageChallengeOpenedAtNonce = msg.UsageChallengeOpeningNonces[id]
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

	warmKeys := make(map[uint32]string, len(msg.WarmKeys))
	for slotID, addr := range msg.WarmKeys {
		warmKeys[slotID] = addr
	}

	var cfg SessionConfig
	if msg.Config != nil {
		p := msg.Config
		cfg = SessionConfig{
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
		WarmKeys:                      warmKeys,
		LatestNonce:                   msg.LatestNonce,
		LastDiffRoot:                  slices.Clone(msg.LastDiffRoot),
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

		UsageChallenged:                 rec.UsageChallenged,
		UsageChallengeReason:            rec.UsageChallengeReason,
		UsageChallengeOpenedAtMs:        rec.UsageChallengeOpenedAtMs,
		UsageChallengeQueue:             slices.Clone(rec.UsageChallengeQueue),
		UsageChallengeYields:            UsageChallengeYieldsToProto(rec.UsageChallengeYields),
		UsageChallengeGroupAdmittedAtMs: rec.UsageChallengeGroupAdmittedAtMs,
		UsageChallengeClosure:           rec.UsageChallengeClosure,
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

		UsageChallenged:                 msg.UsageChallenged,
		UsageChallengeReason:            msg.UsageChallengeReason,
		UsageChallengeOpenedAtMs:        msg.UsageChallengeOpenedAtMs,
		UsageChallengeQueue:             slices.Clone(msg.UsageChallengeQueue),
		UsageChallengeYields:            UsageChallengeYieldsFromProto(msg.UsageChallengeYields),
		UsageChallengeGroupAdmittedAtMs: msg.UsageChallengeGroupAdmittedAtMs,
		UsageChallengeClosure:           msg.UsageChallengeClosure,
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

// UsageChallengeYieldsToProto converts the ordered yields shared by snapshots and commitments.
func UsageChallengeYieldsToProto(values []UsageChallengeYield) []*UsageChallengeYieldProto {
	var yields []*UsageChallengeYieldProto
	for _, yield := range values {
		yields = append(yields, &UsageChallengeYieldProto{
			Address:     yield.Address,
			RpcCode:     yield.RPCCode,
			Reason:      yield.Reason,
			FloorTimeMs: yield.FloorTimeMs,
		})
	}
	return yields
}

// UsageChallengeYieldsFromProto converts the ordered yields shared by snapshots and commitments.
func UsageChallengeYieldsFromProto(values []*UsageChallengeYieldProto) []UsageChallengeYield {
	var yields []UsageChallengeYield
	for _, yield := range values {
		yields = append(yields, UsageChallengeYield{
			Address:     yield.GetAddress(),
			RPCCode:     yield.GetRpcCode(),
			Reason:      yield.GetReason(),
			FloorTimeMs: yield.GetFloorTimeMs(),
		})
	}
	return yields
}
