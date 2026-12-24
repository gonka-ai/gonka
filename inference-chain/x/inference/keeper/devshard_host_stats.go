package keeper

import (
	"context"
	"fmt"
	"math"
	"math/bits"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

func (k Keeper) GetDevshardHostEpochStats(ctx context.Context, epochIndex uint64, participant sdk.AccAddress) (types.DevshardHostEpochStats, bool) {
	key := collections.Join(epochIndex, participant)
	v, err := k.DevshardHostEpochStatsMap.Get(ctx, key)
	if err != nil {
		return types.DevshardHostEpochStats{}, false
	}
	return restoredDevshardHostStats(key, v), true
}

// storedDevshardHostStats drops the epoch and participant the key holds; restoredDevshardHostStats
// fills them back. A record with no counters is stored whole so the value is never empty.
func storedDevshardHostStats(s types.DevshardHostEpochStats) types.DevshardHostEpochStats {
	trimmed := s
	trimmed.Participant, trimmed.EpochIndex = "", 0
	if trimmed == (types.DevshardHostEpochStats{}) {
		return s
	}
	return trimmed
}

func restoredDevshardHostStats(key collections.Pair[uint64, sdk.AccAddress], s types.DevshardHostEpochStats) types.DevshardHostEpochStats {
	if s.Participant == "" {
		s.Participant, s.EpochIndex = key.K2().String(), key.K1()
	}
	return s
}

func (k Keeper) AggregateDevshardHostStats(ctx context.Context, epochIndex uint64, participant sdk.AccAddress, slotStats types.DevshardSettlementHostStats) error {
	return k.UpdateDevshardHostEpochStats(ctx, epochIndex, participant, slotStats, false)
}

func (k Keeper) IncrementDevshardHostEscrowCount(ctx context.Context, epochIndex uint64, participant sdk.AccAddress) error {
	return k.UpdateDevshardHostEpochStats(ctx, epochIndex, participant, types.DevshardSettlementHostStats{}, true)
}

func (k Keeper) UpdateDevshardHostEpochStats(
	ctx context.Context,
	epochIndex uint64,
	participant sdk.AccAddress,
	slotStats types.DevshardSettlementHostStats,
	incrementEscrowCount bool,
) error {
	var d devshardHostStatsDelta
	d.add(slotStats)
	return k.applyDevshardHostStatsDelta(ctx, epochIndex, participant, d, incrementEscrowCount)
}

// devshardHostStatsDelta sums one host's slots of a settlement, so its epoch stats
// are read and written once per host instead of once per slot.
type devshardHostStatsDelta struct {
	missed, invalid, required, completed, validated, finished uint64
	cost                                                      uint64
	costOverflow                                              bool
}

func (d *devshardHostStatsDelta) add(s types.DevshardSettlementHostStats) {
	d.missed += uint64(s.Missed)
	d.invalid += uint64(s.Invalid)
	d.required += uint64(s.RequiredValidations)
	d.completed += uint64(s.CompletedValidations)
	d.validated += uint64(s.Validated)
	d.finished += uint64(s.Finished)
	var carry uint64
	d.cost, carry = bits.Add64(d.cost, s.Cost, 0)
	if carry != 0 {
		d.costOverflow = true
	}
}

func (k Keeper) applyDevshardHostStatsDelta(
	ctx context.Context,
	epochIndex uint64,
	participant sdk.AccAddress,
	d devshardHostStatsDelta,
	incrementEscrowCount bool,
) error {
	key := collections.Join(epochIndex, participant)
	existing, err := k.DevshardHostEpochStatsMap.Get(ctx, key)
	if err != nil {
		existing = types.DevshardHostEpochStats{}
	}
	if uint64(existing.Missed)+d.missed > math.MaxUint32 {
		return fmt.Errorf("missed overflow aggregating devshard host stats")
	}
	existing.Missed += uint32(d.missed)
	if uint64(existing.Invalid)+d.invalid > math.MaxUint32 {
		return fmt.Errorf("invalid overflow aggregating devshard host stats")
	}
	existing.Invalid += uint32(d.invalid)
	if d.costOverflow || existing.Cost > math.MaxUint64-d.cost {
		return fmt.Errorf("cost overflow aggregating devshard host stats")
	}
	existing.Cost += d.cost
	if uint64(existing.RequiredValidations)+d.required > math.MaxUint32 {
		return fmt.Errorf("required validations overflow aggregating devshard host stats")
	}
	existing.RequiredValidations += uint32(d.required)
	if uint64(existing.CompletedValidations)+d.completed > math.MaxUint32 {
		return fmt.Errorf("completed validations overflow aggregating devshard host stats")
	}
	existing.CompletedValidations += uint32(d.completed)
	if uint64(existing.Validated)+d.validated > math.MaxUint32 {
		return fmt.Errorf("validated overflow aggregating devshard host stats")
	}
	existing.Validated += uint32(d.validated)
	if uint64(existing.Finished)+d.finished > math.MaxUint32 {
		return fmt.Errorf("finished overflow aggregating devshard host stats")
	}
	existing.Finished += uint32(d.finished)
	if incrementEscrowCount {
		if existing.EscrowCount == math.MaxUint32 {
			return fmt.Errorf("escrow count overflow aggregating devshard host stats")
		}
		existing.EscrowCount++
	}
	return k.DevshardHostEpochStatsMap.Set(ctx, key, storedDevshardHostStats(restoredDevshardHostStats(key, existing)))
}

const DevshardSprtPassSlack = 2

// DevshardPassPolicy says how a settlement's host stats become SPRT passes.
type DevshardPassPolicy struct {
	PassCount         types.DevshardPassCount
	ValidationRateBps uint32
	// ApplySampled is DevshardEscrowParams.apply_sampled_pass_count.
	//
	// DERIVED (old versions, omitted policy, UNSPECIFIED): ignored. Always
	// credit assigned-missed-invalid and never log sampled.
	// SAMPLED + false: credit assigned-missed-invalid (old SPRT inputs), log
	// sampled (warn if derived exceeds the SPRT cap).
	// SAMPLED + true: credit capped HostStats.validated for SPRT.
	ApplySampled bool
	Logger       types.InferenceLogger
}

// DevshardPassPolicyFor builds the scoring policy for one settlement.
func DevshardPassPolicyFor(passCount types.DevshardPassCount, validationRateBps uint32) DevshardPassPolicy {
	return DevshardPassPolicy{PassCount: passCount, ValidationRateBps: validationRateBps}
}

// DevshardSprtPassCap bounds credited passes by the escrow's sampling rate.
func DevshardSprtPassCap(finished uint64, validationRateBps uint32) uint64 {
	return 2*finished*uint64(validationRateBps)/10000 + DevshardSprtPassSlack
}

func (p DevshardPassPolicy) checkSlot(hs *types.DevshardSettlementHostStats, completed, slotCount uint64) error {
	if hs == nil {
		return fmt.Errorf("nil host stats")
	}
	// finished is stored raw on the epoch aggregate. Bound it by completed
	// (assignment minus misses) for every policy. Omitted
	// finished is 0 and still settles.
	if uint64(hs.Finished) > completed {
		return fmt.Errorf("finished count %d exceeds completed %d", hs.Finished, completed)
	}
	if p.PassCount.Derived() {
		// 0.2.16 verification is missed ≤ assigned and invalid ≤ completed
		// (already applied).
		return nil
	}
	if uint64(hs.Validated) > completed*slotCount {
		return fmt.Errorf("validated count %d exceeds completed %d times %d slots", hs.Validated, completed, slotCount)
	}
	return nil
}

func (p DevshardPassPolicy) passScores(completed, invalid, validated, finished uint64) (applied, sampled, derived, cap uint64) {
	if finished > completed {
		finished = completed
	}
	cap = DevshardSprtPassCap(finished, p.ValidationRateBps)
	sampled = min(validated, cap)
	derived = completed - invalid
	if p.PassCount.Derived() {
		applied = derived
		return applied, sampled, derived, cap
	}
	if p.ApplySampled {
		applied = sampled
		return applied, sampled, derived, cap
	}
	applied = derived
	return applied, sampled, derived, cap
}

func (p DevshardPassPolicy) logSampledPassCount(participant string, slotID uint32, applied, sampled, derived, cap uint64) {
	if p.Logger == nil || p.PassCount.Derived() {
		return
	}
	kv := []interface{}{
		"participant", participant,
		"slot_id", slotID,
		"derived", derived,
		"sampled", sampled,
		"cap", cap,
		"applied", applied,
		"apply_sampled", p.ApplySampled,
	}
	if derived > cap {
		p.Logger.LogWarn("devshard derived pass count exceeds SPRT cap", types.Settle, kv...)
		return
	}
	p.Logger.LogInfo("devshard sampled pass count", types.Settle, kv...)
}

// AggregateDevshardHostStatsIntoCurrentEpochStats merges one slot's devshard
// settlement stats into the participant's current-epoch counters.
func AggregateDevshardHostStatsIntoCurrentEpochStats(
	participant *types.Participant,
	slotStats types.DevshardSettlementHostStats,
	assignedPerSlot uint64,
	slotCount uint64,
	policy DevshardPassPolicy,
) error {

	if participant == nil {
		return fmt.Errorf("participant is nil")
	}

	ensureParticipantEpochStats(participant)

	// uint64 safe because slotStats.Missed/Invalid/Validated are uint32
	missed := uint64(slotStats.Missed)
	invalid := uint64(slotStats.Invalid)
	validated := uint64(slotStats.Validated)

	if missed > assignedPerSlot {
		return fmt.Errorf("missed requests (%d) exceeds assigned per slot (%d) for %s", missed, assignedPerSlot, participant.Address)
	}
	completed := assignedPerSlot - missed

	if invalid > completed {
		return fmt.Errorf("invalid inferences (%d) exceeds completed requests (%d) for %s", invalid, completed, participant.Address)
	}
	if err := policy.checkSlot(&slotStats, completed, slotCount); err != nil {
		return fmt.Errorf("%w for %s", err, participant.Address)
	}
	applied, sampled, derived, cap := policy.passScores(completed, invalid, validated, uint64(slotStats.Finished))
	policy.logSampledPassCount(participant.Address, slotStats.SlotId, applied, sampled, derived, cap)
	validated = applied

	nextMissed, carry := bits.Add64(participant.CurrentEpochStats.MissedRequests, missed, 0)
	if carry != 0 {
		return fmt.Errorf("participant missed requests overflow for %s", participant.Address)
	}
	participant.CurrentEpochStats.MissedRequests = nextMissed

	nextInvalidated, carry := bits.Add64(participant.CurrentEpochStats.InvalidatedInferences, invalid, 0)
	if carry != 0 {
		return fmt.Errorf("participant invalidated inferences overflow for %s", participant.Address)
	}
	participant.CurrentEpochStats.InvalidatedInferences = nextInvalidated

	nextInferenceCount, carry := bits.Add64(participant.CurrentEpochStats.InferenceCount, completed, 0)
	if carry != 0 {
		return fmt.Errorf("participant inference count overflow for %s", participant.Address)
	}
	participant.CurrentEpochStats.InferenceCount = nextInferenceCount

	nextValidated, carry := bits.Add64(participant.CurrentEpochStats.ValidatedInferences, validated, 0)
	if carry != 0 {
		return fmt.Errorf("participant validated inferences overflow for %s", participant.Address)
	}
	participant.CurrentEpochStats.ValidatedInferences = nextValidated

	return nil
}
