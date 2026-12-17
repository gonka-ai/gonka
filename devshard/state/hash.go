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

// ComputeStateRoot computes a flat commitment hash over the session state:
//
//	version_hash = sha256(version_utf8)
//	state_root   = sha256(host_stats_hash || fees_be || rest_hash || version_hash || phase_byte)
//
// where:
//
//	host_stats_hash = sha256(proto(sorted host stats))    -- 32 bytes
//	rest_hash       = sha256(balance_be || inferences_hash_v2 || warm_keys_hash || height_sync_hash) -- 32 bytes
//	fees_be         = uint64 fees in big-endian            -- 8 bytes
//	version_hash    = sha256(protocol version tag)       -- 32 bytes
//	warm_keys_hash  = sha256(sorted slot_id_be || addr_bytes)
//	live_hash       = Ristretto255 sum of hash-to-curve(framed entry)
//	phase_byte      = uint8(phase): 0x00=Active, 0x01=Finalizing, 0x02=Settlement
//
// All components have fixed, known lengths (32 + 8 + 32 + 32 + 1), so the
// concatenation is unambiguous without length prefixes.
//
// Mainnet settlement hardcodes phase_byte=0x02 when recomputing, rejecting
// any pre-settlement state.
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

// ComputeHostStatsHash computes sha256(proto(sorted host stats)).
// Exported for settlement verification on mainnet.
func ComputeHostStatsHash(hostStats map[uint32]*types.HostStats) ([]byte, error) {
	return computeHostStatsHash(hostStats)
}

// ComputeInferencesHashV2 returns sha256(sealed_acc || live_inferences_hash).
// live_inferences_hash is the 32-byte encoding of the sum of one Ristretto255
// point per live record. The frame is the protowire tag, varint length, and
// canonical protobuf entry, hashed to the curve with RFC 9380.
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

// ComputeRestHashV2 returns sha256(balance_be || inferences_hash_v2 || warm_keys_hash || height_sync_hash)
// for Phase 1 v2 sessions (sealed accumulator + live inference set + height-sync escrow flags).
func ComputeRestHashV2(balance uint64, sealedAcc [32]byte, liveInferences map[uint64]*types.InferenceRecord, warmKeys map[uint32]string, heightSync types.HeightSyncEscrowCommit) ([]byte, error) {
	liveHash, err := computeInferencesHash(liveInferences)
	if err != nil {
		return nil, err
	}
	return restHashFromV2Parts(balance, sealedAcc, liveHash, computeWarmKeysHash(warmKeys), hashHeightSyncEscrow(heightSync)), nil
}

// restHashFromV2Parts assembles sha256(balance_be || inferences_hash_v2 || warm_keys_hash || height_sync_hash)
// from hashes that have already been computed. inferences_hash_v2 is sha256(sealed_acc || live_inferences_hash).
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

// FoldSealedAccumulator updates the v2 sealed accumulator:
//
//	out = sha256(acc || seal_nonce_be || inf_id_be || committed_entry)
//
// committed_entry must be the canonical protobuf bytes for that inference at
// seal time (same bytes that contributed to the v1 inference hash).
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

// ComputeStateRootFromRestHash computes the canonical state root when host
// stats hash and rest hash are already available.
func ComputeStateRootFromRestHash(hostStatsHash []byte, restHash []byte, fees uint64, phase types.SessionPhase, version string) []byte {
	// Encode fees as fixed-width big-endian to preserve deterministic hashing.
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

// ComputeVersionHash computes sha256 over the bound session version string.
func ComputeVersionHash(version string) []byte {
	sum := sha256.Sum256([]byte(version))
	return sum[:]
}

// computeWarmKeysHash computes sha256 over sorted (slotID, address) pairs.
// Deterministic: entries sorted by slot ID, each serialized as 4-byte BE slot
// ID followed by UTF-8 address bytes with a 4-byte BE length prefix.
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
	// Sort slot IDs for determinism.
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

// marshalInferenceEntry is the canonical inference bytes in the state root.
// Wall StartedAt / ConfirmedAt are included so legacy timeout mode is
// consensus-visible. StartedAtTimeMs and ConfirmedAtTimeMs stay omitted:
// apply copies carried stamp times into the live record for seal/drain, but
// the root still commits to stamp heights and hashes (plus wall) so replicas
// stay identical when only the header map differs.
func marshalInferenceEntry(id uint64, r *types.InferenceRecord) ([]byte, error) {
	var yields []*types.UsageChallengeYieldProto
	for _, yield := range r.UsageChallengeYields {
		yields = append(yields, &types.UsageChallengeYieldProto{
			Address:     yield.Address,
			RpcCode:     yield.RPCCode,
			Reason:      yield.Reason,
			FloorTimeMs: yield.FloorTimeMs,
		})
	}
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

		UsageChallenged:                 r.UsageChallenged,
		UsageChallengeReason:            r.UsageChallengeReason,
		UsageChallengeOpenedAtMs:        r.UsageChallengeOpenedAtMs,
		UsageChallengeQueue:             r.UsageChallengeQueue,
		UsageChallengeYields:            yields,
		UsageChallengeGroupAdmittedAtMs: r.UsageChallengeGroupAdmittedAtMs,
		UsageChallengeClosure:           r.UsageChallengeClosure,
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
	var yields []types.UsageChallengeYield
	for _, yield := range msg.UsageChallengeYields {
		yields = append(yields, types.UsageChallengeYield{
			Address:     yield.Address,
			RPCCode:     yield.RpcCode,
			Reason:      yield.Reason,
			FloorTimeMs: yield.FloorTimeMs,
		})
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
		// Stamp *TimeMs are never written by marshalInferenceEntry; leave zero
		// on root-decode so seal/drain keep using the live record / floor.
		VotesValid:   msg.VotesValid,
		VotesInvalid: msg.VotesInvalid,
		ValidatedBy:  types.Bitmap128FromBytes(msg.ValidatedBy),

		UsageChallenged:                 msg.UsageChallenged,
		UsageChallengeReason:            msg.UsageChallengeReason,
		UsageChallengeOpenedAtMs:        msg.UsageChallengeOpenedAtMs,
		UsageChallengeQueue:             msg.UsageChallengeQueue,
		UsageChallengeYields:            yields,
		UsageChallengeGroupAdmittedAtMs: msg.UsageChallengeGroupAdmittedAtMs,
		UsageChallengeClosure:           msg.UsageChallengeClosure,
	}
	return msg.InferenceId, rec, nil
}
