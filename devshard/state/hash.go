package state

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	"devshard/types"
)

var deterministicMarshal = proto.MarshalOptions{Deterministic: true}

// See docs/state-root.md, "Root layout".
func ComputeStateRoot(
	balance uint64,
	hostStats map[uint32]*types.HostStats,
	inferences map[uint64]*types.InferenceRecord,
	phase types.SessionPhase,
	warmKeys map[uint32]string,
	fees uint64,
	version string,
	heightSync ...types.HeightSyncEscrowCommit,
) ([]byte, error) {
	hostStatsHash, err := computeHostStatsHash(hostStats)
	if err != nil {
		return nil, err
	}
	acc := sealedAccBytes32(nil)
	var hs types.HeightSyncEscrowCommit
	if len(heightSync) > 0 {
		hs = heightSync[0]
	}
	restHash, err := ComputeRestHashV2(balance, acc, inferences, warmKeys, hs)
	if err != nil {
		return nil, err
	}

	return ComputeStateRootFromRestHash(hostStatsHash, restHash, fees, phase, version), nil
}

func ComputeHostStatsHash(hostStats map[uint32]*types.HostStats) ([]byte, error) {
	return computeHostStatsHash(hostStats)
}

func ComputeInferencesHashV2(sealedAcc [32]byte, liveInferences map[uint64]*types.InferenceRecord) ([]byte, error) {
	liveHash, err := computeInferencesHash(liveInferences)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(sealedAcc[:])
	h.Write(liveHash)
	return h.Sum(nil), nil
}

func hashHeightSyncEscrow(h types.HeightSyncEscrowCommit) []byte {
	buf := make([]byte, 8*6+4)
	binary.BigEndian.PutUint64(buf[0:], h.ForcedStart)
	binary.BigEndian.PutUint64(buf[8:], h.ForcedEnd)
	binary.BigEndian.PutUint64(buf[16:], h.CadenceSwallowUntil)
	binary.BigEndian.PutUint64(buf[24:], h.SwallowFe)
	binary.BigEndian.PutUint64(buf[32:], h.TurnK)
	binary.BigEndian.PutUint64(buf[40:], h.TurnSlots)
	reason := []byte(h.Reason)
	binary.BigEndian.PutUint32(buf[48:], uint32(len(reason)))
	hsh := sha256.New()
	hsh.Write(buf)
	hsh.Write(reason)
	return hsh.Sum(nil)
}

func ComputeRestHashV2(balance uint64, sealedAcc [32]byte, liveInferences map[uint64]*types.InferenceRecord, warmKeys map[uint32]string, heightSync types.HeightSyncEscrowCommit) ([]byte, error) {
	liveHash, err := computeInferencesHash(liveInferences)
	if err != nil {
		return nil, err
	}
	return restHashFromV2Parts(balance, sealedAcc, liveHash, computeWarmKeysHash(warmKeys), hashHeightSyncEscrow(heightSync)), nil
}

func restHashFromV2Parts(balance uint64, sealedAcc [32]byte, liveHash, warmKeysHash, heightSyncHash []byte) []byte {
	v2 := sha256.New()
	v2.Write(sealedAcc[:])
	v2.Write(liveHash)
	infHash := v2.Sum(nil)

	balBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(balBytes, balance)

	h := sha256.New()
	h.Write(balBytes)
	h.Write(infHash)
	h.Write(warmKeysHash)
	h.Write(heightSyncHash)
	return h.Sum(nil)
}

func sealedAccBytes32(b []byte) [32]byte {
	var z [32]byte
	if len(b) >= 32 {
		copy(z[:], b[:32])
	} else {
		copy(z[:], b)
	}
	return z
}

func FoldSealedAccumulator(acc [32]byte, sealNonce, infID uint64, committedEntry []byte) [32]byte {
	h := sha256.New()
	h.Write(acc[:])
	var u64be [8]byte
	binary.BigEndian.PutUint64(u64be[:], sealNonce)
	h.Write(u64be[:])
	binary.BigEndian.PutUint64(u64be[:], infID)
	h.Write(u64be[:])
	h.Write(committedEntry)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func ComputeStateRootFromRestHash(hostStatsHash []byte, restHash []byte, fees uint64, phase types.SessionPhase, version string) []byte {
	feesBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(feesBytes, fees)
	versionHash := ComputeVersionHash(version)

	h := sha256.New()
	h.Write(hostStatsHash)
	h.Write(feesBytes)
	h.Write(restHash)
	h.Write(versionHash)
	h.Write([]byte{uint8(phase)})
	return h.Sum(nil)
}

func ComputeVersionHash(version string) []byte {
	sum := sha256.Sum256([]byte(version))
	return sum[:]
}

func computeWarmKeysHash(warmKeys map[uint32]string) []byte {
	if len(warmKeys) == 0 {
		empty := sha256.Sum256(nil)
		return empty[:]
	}

	slotIDs := make([]uint32, 0, len(warmKeys))
	for id := range warmKeys {
		slotIDs = append(slotIDs, id)
	}
	slices.SortFunc(slotIDs, func(a, b uint32) int { return cmp.Compare(a, b) })

	h := sha256.New()
	buf := make([]byte, 4)
	for _, id := range slotIDs {
		binary.BigEndian.PutUint32(buf, id)
		h.Write(buf)
		addr := []byte(warmKeys[id])
		binary.BigEndian.PutUint32(buf, uint32(len(addr)))
		h.Write(buf)
		h.Write(addr)
	}
	sum := h.Sum(nil)
	return sum
}

func computeHostStatsHash(hostStats map[uint32]*types.HostStats) ([]byte, error) {
	slotIDs := make([]uint32, 0, len(hostStats))
	for id := range hostStats {
		slotIDs = append(slotIDs, id)
	}
	slices.SortFunc(slotIDs, func(a, b uint32) int { return cmp.Compare(a, b) })

	entries := make([]*types.HostStatsProto, 0, len(slotIDs))
	for _, id := range slotIDs {
		s := hostStats[id]
		entries = append(entries, &types.HostStatsProto{
			SlotId:               id,
			Missed:               s.Missed,
			Invalid:              s.Invalid,
			Cost:                 s.Cost,
			RequiredValidations:  s.RequiredValidations,
			CompletedValidations: s.CompletedValidations,
			Validated:            s.Validated,
			Finished:             s.Finished,
			Assigned:             s.Assigned,
		})
	}

	msg := &types.HostStatsMapProto{Entries: entries}
	data, err := deterministicMarshal.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal host stats: %w", err)
	}
	hash := sha256.Sum256(data)
	return hash[:], nil
}

func computeInferencesHash(inferences map[uint64]*types.InferenceRecord) ([]byte, error) {
	entries := make(map[uint64][]byte, len(inferences))
	for id, rec := range inferences {
		entry, err := marshalInferenceEntry(id, rec)
		if err != nil {
			return nil, err
		}
		entries[id] = entry
	}
	sum := sumLivePointsFromEntries(entries)
	enc := encodeLivePoint(&sum)
	return append([]byte(nil), enc[:]...), nil
}

// See docs/state-root.md, "What an inference entry contains".
func marshalInferenceEntry(id uint64, r *types.InferenceRecord) ([]byte, error) {
	data, err := deterministicMarshal.Marshal(&types.InferenceRecordProto{
		InferenceId:          id,
		Status:               uint32(r.Status),
		ExecutorSlot:         r.ExecutorSlot,
		Model:                r.Model,
		PromptHash:           r.PromptHash,
		ResponseHash:         r.ResponseHash,
		ServedHash:           r.ServedHash,
		InputLength:          r.InputLength,
		MaxTokens:            r.MaxTokens,
		InputTokens:          r.InputTokens,
		OutputTokens:         r.OutputTokens,
		ReservedCost:         r.ReservedCost,
		ActualCost:           r.ActualCost,
		StartedAt:            r.StartedAt,
		ConfirmedAt:          r.ConfirmedAt,
		StartedAtHeight:      r.StartedAtHeight,
		StartedAtBlockHash:   r.StartedAtBlockHash,
		ConfirmedAtHeight:    r.ConfirmedAtHeight,
		ConfirmedAtBlockHash: r.ConfirmedAtBlockHash,
		VotesValid:           r.VotesValid,
		VotesInvalid:         r.VotesInvalid,
		ValidatedBy:          r.ValidatedBy.Bytes(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal inference %d: %w", id, err)
	}
	return data, nil
}

func unmarshalInferenceEntry(data []byte) (uint64, *types.InferenceRecord, error) {
	msg := &types.InferenceRecordProto{}
	if err := proto.Unmarshal(data, msg); err != nil {
		return 0, nil, fmt.Errorf("unmarshal inference entry: %w", err)
	}
	rec := &types.InferenceRecord{
		Status:               types.InferenceStatus(msg.Status),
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
		VotesValid:           msg.VotesValid,
		VotesInvalid:         msg.VotesInvalid,
		ValidatedBy:          types.Bitmap128FromBytes(msg.ValidatedBy),
	}
	return msg.InferenceId, rec, nil
}
