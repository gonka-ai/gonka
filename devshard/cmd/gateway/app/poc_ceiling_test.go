package app

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/limits"
)

// Test flow:
//  1. Run a table with one case per row of the design: not blocked, blocked with every preservation source, for both PoC and confirmation PoC, and a block that is neither.
//  2. Map each snapshot with `pocPhaseOf`.
//  3. Assert the ceiling source: off when serving or when every node counts, preserved for a current snapshot and for epoch PoC on the legacy rule, floor-only for confirmation PoC on the legacy rule and for weights carried over in either phase.
func TestPoCPhaseOfMapsEveryRowOfTheTable(t *testing.T) {
	off := limits.PoCPhaseOff
	cases := []struct {
		name     string
		snapshot chain.PhaseSnapshot
		want     limits.PoCPhase
	}{
		{"serving", chain.PhaseSnapshot{Preservation: chain.PreservationAll}, off},
		{"epoch PoC lead window or grace, every node counts", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonPoC, Preservation: chain.PreservationAll}, off},
		{"confirmation PoC grace, every node counts", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonConfirmationPoC, Preservation: chain.PreservationAll}, off},
		{"epoch PoC with the current snapshot", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonPoC, Preservation: chain.PreservationSnapshot}, limits.PoCPhase{Source: limits.PoCCeilingPreserved}},
		{"confirmation PoC with the current snapshot", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonConfirmationPoC, Preservation: chain.PreservationSnapshot}, limits.PoCPhase{Source: limits.PoCCeilingPreserved}},
		{"epoch PoC on the legacy rule", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonPoC, Preservation: chain.PreservationLegacy}, limits.PoCPhase{Source: limits.PoCCeilingPreserved}},
		{"confirmation PoC on the legacy rule", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonConfirmationPoC, Preservation: chain.PreservationLegacy}, limits.PoCPhase{Source: limits.PoCCeilingFloorOnly}},
		{"epoch PoC on weights carried over from an all-node view", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonPoC, Preservation: chain.PreservationCarried}, limits.PoCPhase{Source: limits.PoCCeilingFloorOnly}},
		{"confirmation PoC on weights carried over from an all-node view", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonConfirmationPoC, Preservation: chain.PreservationCarried}, limits.PoCPhase{Source: limits.PoCCeilingFloorOnly}},
		{"blocked by a stale chain snapshot", chain.PhaseSnapshot{RequestsBlocked: true, BlockReason: chain.BlockReasonSnapshotStale, Preservation: chain.PreservationSnapshot}, off},
		{"not blocked despite a snapshot rule", chain.PhaseSnapshot{BlockReason: chain.BlockReasonPoC, Preservation: chain.PreservationSnapshot}, off},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.want, pocPhaseOf(testCase.snapshot))
		})
	}
}

// Test flow:
//  1. Publish a serving snapshot, then an epoch PoC snapshot priced on preserved weight twice, a confirmation PoC one on the preserved snapshot, the same phase on the legacy rule carrying a fetch error, then a serving snapshot twice.
//  2. Collect the lines the ceiling narrator was handed.
//  3. Assert an armed line for each phase with the two hosts holding weight, one source-changed line carrying the error, and one lifted line: nothing per poll.
func TestTheCeilingIsNarratedOncePerEdge(t *testing.T) {
	tally := &resetTally{}
	reset := newEpochBoundaryReset(tally)
	weights := map[string]map[string]float64{"model-a": {"host-a": 100, "host-b": 50, "host-c": 0}}
	preserved := chain.PhaseSnapshot{
		RequestsBlocked: true, BlockReason: chain.BlockReasonPoC, Preservation: chain.PreservationSnapshot,
		FullWeightsByModel: weights, CurrentWeightsByModel: weights,
	}
	confirmation := preserved
	confirmation.BlockReason = chain.BlockReasonConfirmationPoC
	legacy := confirmation
	legacy.Preservation, legacy.LastError = chain.PreservationLegacy, "fetch preserved snapshot: unavailable"

	for _, snapshot := range []chain.PhaseSnapshot{{}, preserved, preserved, confirmation, legacy, {}, {}} {
		reset.observe(snapshot)
	}

	require.Equal(t, []string{
		"armed poc preserved 2",
		"armed confirmation_poc preserved 2",
		"changed preserved floor_only fetch preserved snapshot: unavailable",
		"lifted confirmation_poc",
	}, tally.ceilingLines)
}
