package state

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/types"
)

const (
	cpuMethod       = types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU
	cpuValid        = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID
	cpuViolation    = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION
	cpuVerifier     = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER
	cpuRecord       = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD
	verifierFetch   = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH
	blameOff        = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED
	expired         = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED
	hashFault       = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH
	emptyFault      = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM
	unimplemented   = types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED
	invalidArgument = types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_INVALID_ARGUMENT
	closedCPU       = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU
	closedML        = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML
	closedHistory   = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED
)

func usageVoteDriver(t *testing.T, weighted bool) *floorDriver {
	t.Helper()
	d := newProtocolFloorDriver(t, "v7")
	d.hosts = append(d.hosts, testutil.MustGenerateKey(t))
	if weighted {
		d.hosts[1] = d.hosts[0]
	}
	d.sm = newSMWithKeys(t, d.user, d.hosts, "v7", headertime.New(), 0)
	raiseUsageVoteFloor(d, usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	return d
}

func raiseUsageVoteFloor(d *floorDriver, height uint64, hash []byte, timeMs int64) {
	d.t.Helper()
	d.turn++
	ref := d.next()
	heartbeat := divHeartbeatTx(0, nil)
	heartbeat.GetHeartbeat().SlotsNum = uint64(len(d.hosts))
	d.applyStore(heartbeat)
	slot := uint32(d.turn % uint64(len(d.hosts)))
	d.applyStore(divAckTxWithTime(d.t, d.hosts[slot], d.turn, ref, slot, height, hash, types.SyncState_SYNCED, timeMs))
	point, ok := d.sm.HeightSyncFloorPointAsOf(d.next())
	require.True(d.t, ok)
	require.Equal(d.t, timeMs, point.TimeMs)
}

func openUsageVote(t *testing.T, d *floorDriver) (uint64, *types.InferenceRecord) {
	t.Helper()
	id := startUsageChallengeInference(t, d, d.applyStore)
	d.applyStore(usageChallengeFinish(t, d, id))
	d.applyStore(usageChallengeTx(id, streamUnbound))
	rec, ok := d.sm.Inference(id)
	require.True(t, ok)
	return id, rec
}

func usageVoteSlot(t *testing.T, d *floorDriver, address string) uint32 {
	t.Helper()
	slots := d.sm.addressToSlots[address]
	require.NotEmpty(t, slots)
	return slots[0]
}

func signUsageVote(t *testing.T, d *floorDriver, escrow string, id uint64, hash []byte, vote *types.UsageChallengeVote, signerSlot uint32) *types.UsageChallengeVote {
	t.Helper()
	content := &types.UsageChallengeVoteContent{
		EscrowId: escrow, InferenceId: id, ResponseHash: hash, VoterSlot: vote.VoterSlot,
		Method: vote.Method, Outcome: vote.Outcome, Fault: vote.Fault, Deviation: vote.Deviation, Reason: vote.Reason,
	}
	data, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	vote.Signature, err = d.hosts[signerSlot].Sign(data)
	require.NoError(t, err)
	return vote
}

func signedUsageVote(t *testing.T, d *floorDriver, id uint64, rec *types.InferenceRecord, slot uint32, outcome types.UsageChallengeOutcome) *types.UsageChallengeVote {
	t.Helper()
	vote := &types.UsageChallengeVote{VoterSlot: slot, Method: cpuMethod, Outcome: outcome}
	switch outcome {
	case cpuViolation:
		vote.Fault = hashFault
	case cpuVerifier:
		vote.Reason = verifierFetch
	case cpuRecord:
		vote.Reason = expired
	}
	return signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, vote, slot)
}

func usageVoteTx(id uint64, vote *types.UsageChallengeVote, failures ...*types.UsageChallengeRPCFailure) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
		InferenceId: id, Vote: vote, RpcFailures: failures,
	}}}
}

func usageVotesTx(id uint64, history bool, votes ...*types.UsageChallengeVote) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{
		InferenceId: id, Votes: votes, ClosedByMl: history,
	}}}
}

func usageRPCFailure(address string, asOf uint64, timeMs int64) *types.UsageChallengeRPCFailure {
	return &types.UsageChallengeRPCFailure{Address: address, Code: unimplemented, FloorAsOfNonce: asOf, FloorTimeMs: timeMs}
}

// Test flow:
//  1. Place the floor around the verifier admission marks.
//  2. Check admission on each side of the boundaries.
func TestUsageChallengeAdmissionAtFloorBoundaries(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	require.Len(t, rec.UsageChallengeQueue, 4)
	attestations := make([]*types.UsageChallengeVote, len(rec.UsageChallengeQueue))
	for i, addr := range rec.UsageChallengeQueue {
		attestations[i] = signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, addr), cpuViolation)
	}
	first := usageVoteTx(id, attestations[0])
	batch := usageVotesTx(id, false, attestations[:3]...)
	try := func(tx *types.DevshardTx) error {
		_, err := d.sm.ValidateDiff(testutil.SignDiff(t, d.user, "escrow-1", d.next(), []*types.DevshardTx{tx}))
		return err
	}
	require.NoError(t, try(first))
	require.ErrorIs(t, try(usageVoteTx(id, attestations[1])), types.ErrInvalidTransition)
	d.applyStore()
	d.applyStore()
	require.ErrorIs(t, try(usageVoteTx(id, attestations[1])), types.ErrInvalidTransition)
	height := usageChallengeFloorHeight
	for i, boundary := range []int64{180_000, 360_000, 540_000, 720_000} {
		candidate := batch
		if i < 3 {
			candidate = usageVoteTx(id, attestations[i+1])
		}
		for _, offset := range []int64{-1, 0, 1} {
			height++
			raiseUsageVoteFloor(d, height, []byte{byte(height)}, usageChallengeFloorTimeMs+boundary+offset)
			if offset == -1 {
				require.ErrorIs(t, try(candidate), types.ErrInvalidTransition, "boundary %d", boundary)
			} else {
				require.NoError(t, try(candidate), "boundary %d offset %d", boundary, offset)
			}
			if i < 3 || offset < 0 {
				require.NoError(t, try(first))
			} else {
				require.ErrorIs(t, try(first), types.ErrInvalidTransition)
			}
		}
	}
	d.applyStore(batch)
	got, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, types.StatusInvalidated, got.Status)
}

// Test flow:
//  1. Submit each assigned verifier outcome.
//  2. Check whether it closes the dispute or advances the queue.
func TestUsageChallengeAssignedOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		outcome types.UsageChallengeOutcome
		closure types.UsageChallengeClosure
		group   int64
		yielded bool
	}{
		{"valid", cpuValid, closedCPU, 0, false},
		{"violation", cpuViolation, 0, usageChallengeFloorTimeMs, false},
		{"verifier inconclusive", cpuVerifier, 0, 0, true},
		{"record inconclusive", cpuRecord, closedCPU, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := usageVoteDriver(t, false)
			d.sm.SetOwedValidationPredicate(func(_ uint64, rec *types.InferenceRecord, _ uint32) bool {
				return rec.Status == types.StatusFinished
			})
			id, rec := openUsageVote(t, d)
			addr := rec.UsageChallengeQueue[0]
			vote := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, addr), tt.outcome)
			before := d.sm.ExportState()
			require.Equal(t, []uint64{id}, d.sm.OwedValidationIDs())
			d.applyStore(usageVoteTx(id, vote))
			after, got, ok := d.sm.SnapshotWithInference(id)
			require.True(t, ok)
			require.Equal(t, tt.closure, got.UsageChallengeClosure)
			require.Equal(t, tt.group, got.UsageChallengeGroupAdmittedAtMs)
			if tt.yielded {
				require.Equal(t, []types.UsageChallengeYield{{Address: addr, FloorTimeMs: usageChallengeFloorTimeMs, Reason: verifierFetch}}, got.UsageChallengeYields)
			} else {
				require.Empty(t, got.UsageChallengeYields)
			}
			require.Equal(t, []uint64{id}, d.sm.OwedValidationIDs())
			require.Equal(t, before.Balance, after.Balance)
			require.Equal(t, before.HostStats, after.HostStats)
			require.Equal(t, rec.ValidatedBy, got.ValidatedBy)
			require.Equal(t, rec.VotesValid, got.VotesValid)
			require.Equal(t, rec.VotesInvalid, got.VotesInvalid)
			require.Equal(t, rec.ActualCost, got.ActualCost)
			require.Equal(t, types.StatusFinished, got.Status)
			require.True(t, got.UsageChallenged)
			require.ErrorIs(t, d.apply(usageVoteTx(id, vote)), types.ErrInvalidTransition)
		})
	}
}

// Test flow:
//  1. Apply each signed inconclusive reason individually and inside a group vote.
//  2. Check yield or closure, zero vote weight and unchanged payment.
func TestUsageChallengeAppliesSignedRenderReasonsWithoutWeight(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		reason  types.UsageChallengeInconclusiveReason
		outcome types.UsageChallengeOutcome
	}{
		{"allowance unavailable", types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_ALLOWANCE_UNAVAILABLE, cpuVerifier},
		{"no render", types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER, cpuVerifier},
		{"render busy", types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY, cpuVerifier},
		{"render unavailable", types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_UNAVAILABLE, cpuVerifier},
		{"ambiguous refusal", types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS, cpuVerifier},
		{"render failed", types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, cpuVerifier},
		{"truncated tool argument", types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT, cpuRecord},
	} {
		for _, group := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/group=%t", testCase.name, group), func(t *testing.T) {
				d := usageVoteDriver(t, group)
				id, rec := openUsageVote(t, d)
				address := rec.UsageChallengeQueue[0]
				slot := usageVoteSlot(t, d, address)
				if group {
					slot = 0
				}
				vote := signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, &types.UsageChallengeVote{
					VoterSlot: slot, Method: cpuMethod, Outcome: testCase.outcome, Reason: testCase.reason,
				}, slot)
				tx := usageVoteTx(id, vote)
				if group {
					raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+540_000)
					tx = usageVotesTx(id, false, vote, signedUsageVote(t, d, id, rec, 2, cpuViolation))
				}
				before := d.sm.ExportState()
				require.NoError(t, d.apply(tx), "signed render reason must apply in the diff")
				after, got, ok := d.sm.SnapshotWithInference(id)
				require.True(t, ok)
				require.Equal(t, before.Balance, after.Balance)
				require.Equal(t, before.HostStats, after.HostStats)
				require.Equal(t, types.StatusFinished, got.Status)
				require.Equal(t, rec.ActualCost, got.ActualCost)
				require.Equal(t, rec.VotesValid, got.VotesValid)
				require.Equal(t, rec.VotesInvalid, got.VotesInvalid)
				if !group && testCase.outcome == cpuVerifier {
					require.Equal(t, []types.UsageChallengeYield{{Address: address, FloorTimeMs: usageChallengeFloorTimeMs, Reason: testCase.reason}}, got.UsageChallengeYields)
					require.Zero(t, got.UsageChallengeClosure)
				} else {
					require.Equal(t, closedCPU, got.UsageChallengeClosure)
				}
			})
		}
	}
}

// Test flow:
//  1. Sign a positive inflation deviation, mutate it and then sign zero and negative values.
//  2. Check signature binding and rejection of negative deviations.
func TestUsageChallengeVerifiesASignedUsageInflationDeviation(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
	vote := signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, &types.UsageChallengeVote{
		VoterSlot: slot, Method: cpuMethod, Outcome: cpuViolation, Fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED, Deviation: 4,
	}, slot)
	_, err := d.sm.VerifyUsageChallengeVote(id, vote)
	require.NoError(t, err, "signed usage inflation with a positive deviation must verify")
	vote.Deviation = 3
	_, err = d.sm.VerifyUsageChallengeVote(id, vote)
	require.ErrorIs(t, err, types.ErrInvalidVoteSig)
	for _, deviation := range []int64{0, -1} {
		vote.Deviation = deviation
		signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, vote, slot)
		_, err := d.sm.VerifyUsageChallengeVote(id, vote)
		if deviation == 0 {
			require.NoError(t, err, "an earlier malformed tool call can have a zero claim")
		} else {
			require.ErrorIs(t, err, types.ErrInvalidTransition)
		}
	}
}

// Test flow:
//  1. Submit a signed terminal error.
//  2. Verify the record closes with its original charge.
func TestUsageChallengeTerminalErrorClosesRecordWithoutRefund(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	before := d.sm.ExportState()
	slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
	vote := &types.UsageChallengeVote{
		VoterSlot: slot, Method: cpuMethod, Outcome: cpuVerifier,
		Reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR,
	}
	signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, vote, slot)
	require.ErrorIs(t, d.apply(usageVoteTx(id, vote)), types.ErrInvalidTransition)

	vote.Outcome = cpuRecord
	signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, vote, slot)
	d.applyStore(usageVoteTx(id, vote))
	after, got, ok := d.sm.SnapshotWithInference(id)
	require.True(t, ok)
	require.Equal(t, closedCPU, got.UsageChallengeClosure)
	require.Equal(t, types.StatusFinished, got.Status)
	require.Equal(t, rec.ActualCost, got.ActualCost)
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, before.HostStats, after.HostStats)
	require.Empty(t, got.UsageChallengeYields)
}

// Test flow:
//  1. Record an RPC failure and a signed yield.
//  2. Restore the snapshot and check the queue position.
func TestUsageChallengeRPCFailureAndSignedYieldAcrossSnapshot(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	first, second, third := rec.UsageChallengeQueue[0], rec.UsageChallengeQueue[1], rec.UsageChallengeQueue[2]
	secondVote := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, second), cpuVerifier)
	require.ErrorIs(t, d.apply(usageVoteTx(id, secondVote)), types.ErrInvalidTransition)

	failure := usageRPCFailure(first, d.next(), usageChallengeFloorTimeMs)
	thirdVote := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, third), cpuValid)
	require.ErrorIs(t, d.apply(usageVoteTx(id, thirdVote, failure)), types.ErrInvalidTransition)
	snapshot := usageChallengeSnapshot(t, d.sm)
	d.sm = newUsageChallengeReplica(t, d, d.sm.inferenceStore)
	restoreUsageChallengeSnapshot(t, d.sm, snapshot)

	d.applyStore(usageVoteTx(id, secondVote, failure))
	got, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, []types.UsageChallengeYield{
		{Address: first, FloorTimeMs: usageChallengeFloorTimeMs, RPCCode: unimplemented},
		{Address: second, FloorTimeMs: usageChallengeFloorTimeMs, Reason: verifierFetch},
	}, got.UsageChallengeYields)
	require.ErrorIs(t, d.apply(usageVoteTx(id, secondVote)), types.ErrInvalidTransition)

	snapshot = usageChallengeSnapshot(t, d.sm)
	d.sm = newUsageChallengeReplica(t, d, d.sm.inferenceStore)
	restoreUsageChallengeSnapshot(t, d.sm, snapshot)
	firstVote := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, first), cpuValid)
	_, err := d.sm.ValidateDiff(testutil.SignDiff(t, d.user, "escrow-1", d.next(), []*types.DevshardTx{usageVoteTx(id, firstVote)}))
	require.NoError(t, err, "an RPC failure does not consume a signed reply")
	_, err = d.sm.ValidateDiff(testutil.SignDiff(t, d.user, "escrow-1", d.next(), []*types.DevshardTx{usageVoteTx(id, thirdVote)}))
	require.NoError(t, err, "stored yields still admit the third verifier")
	d.applyStore(usageVoteTx(id, thirdVote, failure))
	got, ok = d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, closedCPU, got.UsageChallengeClosure)
	require.Len(t, got.UsageChallengeYields, 2)
}

// Test flow:
//  1. Follow a recorded RPC failure with a signed yield.
//  2. Check the verifier contributes one yield.
func TestUsageChallengeSignedYieldAfterRPCFailureIsRecordedOnce(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	first, second := rec.UsageChallengeQueue[0], rec.UsageChallengeQueue[1]
	failure := usageRPCFailure(first, d.next(), usageChallengeFloorTimeMs)
	d.applyStore(usageVoteTx(id, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, second), cpuVerifier), failure))
	raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+1000)

	before, ok := d.sm.Inference(id)
	require.True(t, ok)
	late := usageVoteTx(id, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, first), cpuVerifier))
	_, err := d.sm.ValidateDiff(testutil.SignDiff(t, d.user, "escrow-1", d.next(), []*types.DevshardTx{late}))
	require.NoError(t, err)
	trial, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, before, trial)

	d.applyStore(late)
	got, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, []types.UsageChallengeYield{
		{Address: first, FloorTimeMs: usageChallengeFloorTimeMs, RPCCode: unimplemented, Reason: verifierFetch},
		{Address: second, FloorTimeMs: usageChallengeFloorTimeMs, Reason: verifierFetch},
	}, got.UsageChallengeYields)
	require.ErrorIs(t, d.apply(late), types.ErrInvalidTransition)
}

// Test flow:
//  1. Restore after one verifier yields.
//  2. Apply the next yield and check early admission.
func TestUsageChallengeEarlyAdmissionAfterSnapshotBetweenYields(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	first, second, third := rec.UsageChallengeQueue[0], rec.UsageChallengeQueue[1], rec.UsageChallengeQueue[2]
	d.applyStore(usageVoteTx(id, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, first), cpuVerifier)))
	snapshot := usageChallengeSnapshot(t, d.sm)
	d.sm = newUsageChallengeReplica(t, d, d.sm.inferenceStore)
	restoreUsageChallengeSnapshot(t, d.sm, snapshot)

	vote := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, third), cpuValid)
	require.ErrorIs(t, d.apply(usageVoteTx(id, vote)), types.ErrInvalidTransition)
	failure := usageRPCFailure(second, d.next(), usageChallengeFloorTimeMs)
	d.applyStore(usageVoteTx(id, vote, failure))
	got, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, []types.UsageChallengeYield{
		{Address: first, FloorTimeMs: usageChallengeFloorTimeMs, Reason: verifierFetch},
		{Address: second, FloorTimeMs: usageChallengeFloorTimeMs, RPCCode: unimplemented},
	}, got.UsageChallengeYields)
	require.Equal(t, closedCPU, got.UsageChallengeClosure)
}

// Test flow:
//  1. Reference an unavailable floor point in a failure.
//  2. Verify the queue stays in place.
func TestUsageChallengeUnrecoverableRPCPointDoesNotMoveQueue(t *testing.T) {
	for _, name := range []string{"wrong time", "future nonce", "pruned prefix", "before opening at same floor"} {
		t.Run(name, func(t *testing.T) {
			d := usageVoteDriver(t, false)
			id, rec := openUsageVote(t, d)
			failure := usageRPCFailure(rec.UsageChallengeQueue[0], d.next(), usageChallengeFloorTimeMs)
			switch name {
			case "before opening at same floor":
				failure.FloorAsOfNonce = rec.UsageChallengeOpenedAtNonce
			case "wrong time":
				failure.FloorTimeMs++
			case "future nonce":
				failure.FloorAsOfNonce = d.next() + 1
			case "pruned prefix":
				raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+10)
				index := d.sm.ExportHeightSyncFloor()
				index.Entries = index.Entries[1:]
				index.Truncated = true
				var err error
				d.sm.heightSyncFloor, err = heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, index)
				require.NoError(t, err)
				_, known := d.sm.HeightSyncFloorPointAsOf(failure.FloorAsOfNonce)
				require.False(t, known)
			}
			second := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, rec.UsageChallengeQueue[1]), cpuValid)
			require.ErrorIs(t, d.apply(usageVoteTx(id, second, failure)), types.ErrInvalidTransition)
			raiseUsageVoteFloor(d, usageChallengeFloorHeight+2, []byte{0xac}, usageChallengeFloorTimeMs+180_000)
			if name == "future nonce" {
				failure.FloorAsOfNonce = d.next() + 1
			}
			d.applyStore(usageVoteTx(id, second, failure))
			got, ok := d.sm.Inference(id)
			require.True(t, ok)
			require.Empty(t, got.UsageChallengeYields)
		})
	}
}

// Test flow:
//  1. Submit invalid RPC failure evidence.
//  2. Check the state machine refuses it.
func TestUsageChallengeBadRPCFailures(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	first, second, third, fourth := rec.UsageChallengeQueue[0], rec.UsageChallengeQueue[1], rec.UsageChallengeQueue[2], rec.UsageChallengeQueue[3]
	vote := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, third), cpuValid)
	makeFailure := func(addr string) *types.UsageChallengeRPCFailure {
		return usageRPCFailure(addr, d.next(), usageChallengeFloorTimeMs)
	}
	unknown := makeFailure(first)
	unknown.Code = 2
	for _, tt := range []struct {
		name     string
		failures []*types.UsageChallengeRPCFailure
	}{
		{"foreign", []*types.UsageChallengeRPCFailure{makeFailure("foreign"), makeFailure(second)}},
		{"duplicate", []*types.UsageChallengeRPCFailure{makeFailure(first), makeFailure(second), makeFailure(first)}},
		{"reverse order", []*types.UsageChallengeRPCFailure{makeFailure(second), makeFailure(first)}},
		{"unknown code", []*types.UsageChallengeRPCFailure{unknown, makeFailure(second)}},
		{"executor", []*types.UsageChallengeRPCFailure{makeFailure(first), makeFailure(second), makeFailure(d.hosts[rec.ExecutorSlot].Address())}},
		{"signed vote", []*types.UsageChallengeRPCFailure{makeFailure(first), makeFailure(second), makeFailure(third)}},
		{"later verifier", []*types.UsageChallengeRPCFailure{makeFailure(first), makeFailure(second), makeFailure(fourth)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Error(t, d.apply(usageVoteTx(id, vote, tt.failures...)))
		})
	}
	secondFailure := makeFailure(second)
	secondFailure.Code = invalidArgument
	d.applyStore(usageVoteTx(id, vote, makeFailure(first), secondFailure))
}

// Test flow:
//  1. Vary the slot weight of group answers.
//  2. Check the threshold and resulting refund.
func TestUsageChallengeBatchWeightAndRefund(t *testing.T) {
	for _, tt := range []struct {
		name         string
		weightedVote types.UsageChallengeOutcome
		otherVote    types.UsageChallengeOutcome
		lastVote     types.UsageChallengeOutcome
		otherFault   types.UsageChallengeFault
		want         types.InferenceStatus
	}{
		{"threshold", cpuViolation, cpuValid, cpuVerifier, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED, types.StatusFinished},
		{"record inconclusive at threshold", cpuViolation, cpuRecord, cpuValid, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED, types.StatusFinished},
		{"above threshold", cpuViolation, cpuViolation, cpuRecord, emptyFault, types.StatusInvalidated},
		{"inflation above threshold", cpuViolation, cpuViolation, cpuRecord, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED, types.StatusInvalidated},
		{"zero weight", cpuVerifier, cpuValid, cpuRecord, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED, types.StatusFinished},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := usageVoteDriver(t, true)
			id, rec := openUsageVote(t, d)
			require.Equal(t, uint32(2), d.sm.Config().VoteThreshold)
			require.Equal(t, uint32(3), rec.ExecutorSlot)
			first := signedUsageVote(t, d, id, rec, 0, tt.weightedVote)
			second := signedUsageVote(t, d, id, rec, 2, tt.otherVote)
			if tt.otherVote == cpuViolation {
				second.Fault = tt.otherFault
				signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, second, 2)
			}
			last := signedUsageVote(t, d, id, rec, 4, tt.lastVote)
			raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+540_000)
			before := d.sm.ExportState()
			batch := usageVotesTx(id, false, first, second, last)
			d.applyStore(batch)
			after, got, ok := d.sm.SnapshotWithInference(id)
			require.True(t, ok)
			require.Equal(t, tt.want, got.Status)
			require.Equal(t, closedCPU, got.UsageChallengeClosure)
			require.Equal(t, rec.ValidatedBy, got.ValidatedBy)
			require.Zero(t, got.VotesValid)
			require.Zero(t, got.VotesInvalid)
			wantStats := *before.HostStats[rec.ExecutorSlot]
			wantBalance := before.Balance
			if tt.want == types.StatusInvalidated {
				require.Positive(t, rec.ActualCost)
				wantBalance += rec.ActualCost
				wantStats.Cost -= rec.ActualCost
				wantStats.Invalid++
			}
			require.Equal(t, wantBalance, after.Balance)
			require.Equal(t, wantStats, *after.HostStats[rec.ExecutorSlot])
			require.ErrorIs(t, d.apply(batch), types.ErrInvalidTransition)
			require.Equal(t, wantBalance, d.sm.ExportState().Balance)
		})
	}
}

// Test flow:
//  1. Include a faulty vote in a group batch.
//  2. Verify the entire batch is rejected even when a quorum precedes a bad trailing vote.
//  3. Commit only the heartbeat and then apply the valid quorum on its own.
func TestUsageChallengeBatchValidatesEveryVote(t *testing.T) {
	d := usageVoteDriver(t, true)
	id, rec := openUsageVote(t, d)
	raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+540_000)
	weighted := signedUsageVote(t, d, id, rec, 0, cpuViolation)
	other := signedUsageVote(t, d, id, rec, 2, cpuViolation)
	fresh := func() *types.UsageChallengeVote { return proto.CloneOf(other) }
	mutations := []struct {
		name   string
		change func(*types.UsageChallengeVote)
	}{
		{"method", func(v *types.UsageChallengeVote) { v.Method = 0 }},
		{"outcome", func(v *types.UsageChallengeVote) { v.Outcome = cpuValid }},
		{"fault", func(v *types.UsageChallengeVote) { v.Fault = emptyFault }},
		{"deviation", func(v *types.UsageChallengeVote) { v.Deviation = 1 }},
		{"reason", func(v *types.UsageChallengeVote) { v.Reason = verifierFetch }},
		{"slot", func(v *types.UsageChallengeVote) { v.VoterSlot = 100 }},
	}
	for _, tt := range mutations {
		t.Run(tt.name, func(t *testing.T) {
			vote := fresh()
			tt.change(vote)
			require.Error(t, d.apply(usageVotesTx(id, false, weighted, vote)))
		})
	}
	for _, tt := range []struct {
		name string
		vote *types.UsageChallengeVote
		err  error
	}{
		{"sibling slot", signedUsageVote(t, d, id, rec, 1, cpuViolation), types.ErrDuplicateVote},
		{"executor", signedUsageVote(t, d, id, rec, 3, cpuViolation), types.ErrSelfValidation},
		{"foreign signature", signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, fresh(), 4), types.ErrInvalidVoteSig},
		{"foreign escrow", signUsageVote(t, d, "other-escrow", id, rec.ResponseHash, fresh(), 2), types.ErrInvalidVoteSig},
		{"another inference", signUsageVote(t, d, "escrow-1", id+1, rec.ResponseHash, fresh(), 2), types.ErrInvalidVoteSig},
		{"another finish", signUsageVote(t, d, "escrow-1", id, []byte{0xff}, fresh(), 2), types.ErrInvalidVoteSig},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorIs(t, d.apply(usageVotesTx(id, false, weighted, tt.vote)), tt.err)
		})
	}
	inconclusive := signedUsageVote(t, d, id, rec, 4, cpuVerifier)
	inconclusive.Reason = blameOff
	require.ErrorIs(t, d.apply(usageVotesTx(id, false, weighted, inconclusive)), types.ErrInvalidVoteSig)
	require.ErrorIs(t, d.apply(usageVotesTx(id, false)), types.ErrInvalidTransition)
	bad := signUsageVote(t, d, "escrow-1", id, rec.ResponseHash,
		&types.UsageChallengeVote{VoterSlot: 4, Method: cpuMethod, Outcome: cpuValid}, 2)
	const noObservedHeight = 0
	heartbeat := snapHeartbeat(d.turn+1, noObservedHeight, uint64(len(d.hosts)), nil)
	requireRejectedUsageChallenge(t, d, usageVotesTx(id, false, weighted, other, bad), heartbeat, types.ErrInvalidVoteSig)
	d.applyStore(usageVotesTx(id, false, weighted, other))
}

// Test flow:
//  1. Vary signed vote fields by outcome.
//  2. Check which combinations are accepted.
func TestUsageChallengeSignedVoteShape(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
	for _, tt := range []struct {
		name      string
		outcome   types.UsageChallengeOutcome
		fault     types.UsageChallengeFault
		deviation int64
		reason    types.UsageChallengeInconclusiveReason
		valid     bool
	}{
		{"valid", cpuValid, 0, 0, 0, true},
		{"valid with fault", cpuValid, hashFault, 0, 0, false},
		{"valid with deviation", cpuValid, 0, 1, 0, false},
		{"valid with reason", cpuValid, 0, 0, expired, false},
		{"violation", cpuViolation, emptyFault, 0, 0, true},
		{"violation with deviation", cpuViolation, emptyFault, -2, 0, false},
		{"violation without fault", cpuViolation, 0, 0, 0, false},
		{"violation with unknown fault", cpuViolation, 99, 0, 0, false},
		{"violation with reason", cpuViolation, hashFault, 0, verifierFetch, false},
		{"verifier failure", cpuVerifier, 0, 0, verifierFetch, true},
		{"blame disabled", cpuVerifier, 0, 0, blameOff, true},
		{"verifier with record reason", cpuVerifier, 0, 0, expired, false},
		{"verifier with unknown reason", cpuVerifier, 0, 0, 99, false},
		{"verifier with deviation", cpuVerifier, 0, 1, verifierFetch, false},
		{"expired record", cpuRecord, 0, 0, expired, true},
		{"record with verifier reason", cpuRecord, 0, 0, verifierFetch, false},
		{"record with fault", cpuRecord, emptyFault, 0, expired, false},
		{"unknown outcome", 99, 0, 0, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vote := signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, &types.UsageChallengeVote{
				VoterSlot: slot, Method: cpuMethod, Outcome: tt.outcome, Fault: tt.fault, Deviation: tt.deviation, Reason: tt.reason,
			}, slot)
			address, err := d.sm.VerifyUsageChallengeVote(id, vote)
			if tt.valid {
				require.NoError(t, err)
				require.Equal(t, rec.UsageChallengeQueue[0], address)
			} else {
				require.ErrorIs(t, err, types.ErrInvalidTransition)
			}
		})
	}
}

// Test flow:
//  1. Resolve a CPU challenge and supply history or ML votes.
//  2. Check the effects on the closed record.
func TestUsageChallengeHistoryAndMLAfterCPU(t *testing.T) {
	for _, pass := range []bool{true, false} {
		t.Run(fmt.Sprintf("ML valid %t", pass), func(t *testing.T) {
			d := usageVoteDriver(t, false)
			id, rec := openUsageVote(t, d)
			slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
			vote := signedUsageVote(t, d, id, rec, slot, cpuViolation)
			history := usageVotesTx(id, true, vote)
			require.ErrorIs(t, d.apply(history), types.ErrInvalidTransition)
			d.applyStore(validationTx(t, d.hosts, "escrow-1", id, slot, pass))
			require.ErrorIs(t, d.apply(usageVotesTx(id, false, vote)), types.ErrInvalidTransition)
			require.ErrorIs(t, d.apply(usageVoteTx(id, vote)), types.ErrInvalidTransition)

			bad := signUsageVote(t, d, "escrow-1", id, rec.ResponseHash, proto.CloneOf(vote), rec.ExecutorSlot)
			require.ErrorIs(t, d.apply(usageVotesTx(id, true, bad)), types.ErrInvalidVoteSig)
			before := d.sm.ExportState()
			require.Equal(t, closedML, before.Inferences[id].UsageChallengeClosure)
			d.applyStore(history)
			after := d.sm.ExportState()
			require.Equal(t, closedHistory, after.Inferences[id].UsageChallengeClosure)
			before.Inferences[id].UsageChallengeClosure = closedHistory
			before.LatestNonce++
			require.Equal(t, before, after)
			require.ErrorIs(t, d.apply(history), types.ErrInvalidTransition)
		})
	}
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
	vote := signedUsageVote(t, d, id, rec, slot, cpuValid)
	d.applyStore(usageVoteTx(id, vote))
	d.applyStore(validationTx(t, d.hosts, "escrow-1", id, slot, true))
	after := d.sm.ExportState()
	require.Equal(t, closedCPU, after.Inferences[id].UsageChallengeClosure)
	require.Equal(t, uint32(1), after.HostStats[rec.ExecutorSlot].Validated)
	require.ErrorIs(t, d.apply(usageVotesTx(id, true, vote)), types.ErrInvalidTransition)
}

// Test flow:
//  1. Supply RPC failures with a group batch.
//  2. Verify they establish admission for the batch.
func TestUsageChallengeBatchMayUseRPCFailuresForAdmission(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	last := rec.UsageChallengeQueue[3]
	batch := usageVotesTx(id, false, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, last), cpuValid))
	for _, addr := range rec.UsageChallengeQueue[:3] {
		batch.GetUsageChallengeVotes().RpcFailures = append(batch.GetUsageChallengeVotes().RpcFailures,
			usageRPCFailure(addr, d.next(), usageChallengeFloorTimeMs))
	}
	require.ErrorIs(t, d.apply(batch), types.ErrInvalidTransition, "the last verifier still has its window")
	raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+180_000)
	bad := proto.CloneOf(batch)
	bad.GetUsageChallengeVotes().RpcFailures = append(bad.GetUsageChallengeVotes().RpcFailures,
		usageRPCFailure(last, d.next(), usageChallengeFloorTimeMs+180_000))
	require.ErrorIs(t, d.apply(bad), types.ErrDuplicateVote)
	d.applyStore(batch)
	got, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, closedCPU, got.UsageChallengeClosure)
}

// Test flow:
//  1. Record an assigned violation before the group answers.
//  2. Verify its slot weight is counted only in the batch.
func TestUsageChallengeAssignedViolationHasNoAdditionalBatchWeight(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+180_001)
	votes := make([]*types.UsageChallengeVote, 0, len(rec.UsageChallengeQueue))
	for _, address := range rec.UsageChallengeQueue {
		votes = append(votes, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, address), cpuViolation))
	}
	d.applyStore(usageVoteTx(id, votes[0]))
	group, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, usageChallengeFloorTimeMs+180_001, group.UsageChallengeGroupAdmittedAtMs)
	d.applyStore(usageVotesTx(id, false, votes[1:3]...))
	got, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, got.Status)
	require.Equal(t, closedCPU, got.UsageChallengeClosure)
}

// Test flow:
//  1. Preview a yield and change its slice.
//  2. Verify the original queue state is intact.
func TestUsageChallengeYieldPreviewOwnsItsSlice(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	first, second := rec.UsageChallengeQueue[0], rec.UsageChallengeQueue[1]
	d.applyStore(usageVoteTx(id, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, first), cpuVerifier)))
	live := d.sm.state.Inferences[id]
	spare := make([]types.UsageChallengeYield, 1, 4)
	copy(spare, live.UsageChallengeYields)
	live.UsageChallengeYields = spare
	before := d.sm.ExportState()
	tx := usageVoteTx(id, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, second), cpuVerifier))
	preview, err := d.sm.PreviewLocalBestEffort(d.next(), []*types.DevshardTx{tx})
	require.NoError(t, err)
	require.Len(t, preview.Applied, 1)
	require.Equal(t, before, d.sm.ExportState())
	require.Zero(t, spare[:2][1])
	require.True(t, d.sm.CommitValidated(preview))
	require.Len(t, d.sm.state.Inferences[id].UsageChallengeYields, 2)
	require.Zero(t, spare[:2][1])
}

// Test flow:
//  1. Submit votes against different record states.
//  2. Check the corresponding admission errors.
func TestUsageChallengeVoteRecordGates(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
	vote := signedUsageVote(t, d, id, rec, slot, cpuValid)
	require.ErrorIs(t, d.apply(usageVoteTx(id+100, vote)), types.ErrInferenceNotFound)
	require.ErrorIs(t, d.apply(usageVotesTx(id+100, false, vote)), types.ErrInferenceNotFound)

	slots := make([]uint32, 0, 3)
	for i, address := range rec.UsageChallengeQueue {
		if i == 3 {
			break
		}
		slots = append(slots, usageVoteSlot(t, d, address))
	}
	d.applyStore(txErrorMiss(&types.MsgErrorMiss{InferenceId: id,
		Votes: errorTimeoutVotes(t, d.hosts, id, rec.ResponseHash, slots),
	}))
	got, ok := d.sm.Inference(id)
	require.True(t, ok)
	require.Equal(t, types.StatusTimedOut, got.Status)
	require.ErrorIs(t, d.apply(usageVoteTx(id, vote)), types.ErrInvalidTransition)
	require.ErrorIs(t, d.apply(usageVotesTx(id, false, vote)), types.ErrInvalidTransition)
	require.NoError(t, d.sm.SealInference(id))
	require.ErrorIs(t, d.apply(usageVoteTx(id, vote)), types.ErrInferenceSealed)
	require.ErrorIs(t, d.apply(usageVotesTx(id, false, vote)), types.ErrInferenceSealed)
}

// Test flow:
//  1. Submit a vote without current floor time.
//  2. Verify it cannot be applied.
func TestUsageChallengeVoteRequiresCurrentFloorTime(t *testing.T) {
	for _, tt := range []struct {
		name   string
		adjust func(*types.FloorIndexProto)
		err    error
	}{
		{"missing time", func(p *types.FloorIndexProto) { p.Entries[0].TimeMs = 0 }, types.ErrFloorTimeMissing},
		{"negative time", func(p *types.FloorIndexProto) { p.Entries[0].TimeMs = -1 }, types.ErrFloorTimeMissing},
		{"unknown point", func(p *types.FloorIndexProto) {
			p.Truncated = true
			p.Entries[0].Nonce = 10_000
		}, types.ErrStampNotFloor},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := usageVoteDriver(t, false)
			id, rec := openUsageVote(t, d)
			slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
			vote := signedUsageVote(t, d, id, rec, slot, cpuValid)
			floor := d.sm.ExportHeightSyncFloor()
			tt.adjust(floor)
			var err error
			d.sm.heightSyncFloor, err = heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, floor)
			require.NoError(t, err)
			require.ErrorIs(t, d.apply(usageVoteTx(id, vote)), tt.err)
			require.ErrorIs(t, d.apply(usageVotesTx(id, false, vote)), tt.err)
			d.applyStore(validationTx(t, d.hosts, "escrow-1", id, slot, true))
			require.ErrorIs(t, d.apply(usageVotesTx(id, true, vote)), tt.err)
		})
	}
}

// Test flow:
//  1. Verify a vote signed by a warm key.
//  2. Check verification leaves the key binding unchanged.
func TestVerifyUsageChallengeVoteDoesNotBindWarmKey(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	address := rec.UsageChallengeQueue[0]
	slot := usageVoteSlot(t, d, address)
	warm := testutil.MustGenerateKey(t)
	d.sm.warmResolver = func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warm.Address() && coldAddr == address, nil
	}
	content := &types.UsageChallengeVoteContent{
		EscrowId: "escrow-1", InferenceId: id, VoterSlot: slot, ResponseHash: rec.ResponseHash, Method: cpuMethod, Outcome: cpuValid,
	}
	data, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	sig, err := warm.Sign(data)
	require.NoError(t, err)
	vote := &types.UsageChallengeVote{VoterSlot: slot, Method: cpuMethod, Outcome: cpuValid, Signature: sig}

	signer, err := d.sm.VerifyUsageChallengeVote(id, vote)
	require.NoError(t, err)
	require.Equal(t, address, signer)
	require.Empty(t, d.sm.WarmKeys())

	d.applyStore(usageVoteTx(id, vote))
	require.Equal(t, warm.Address(), d.sm.WarmKeys()[slot])
}
