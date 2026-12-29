package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestFirstVoteV7InvalidatesImmediately(t *testing.T) {
	scenario := applyFirstInvalidVote(t, "v7", 9)
	before := scenario.before
	after := scenario.sm.SnapshotState()
	rec := after.Inferences[scenario.inferenceID]
	require.Equal(t, types.StatusInvalidated, rec.Status,
		"one Phase-A invalid vote must invalidate immediately (weight=%d threshold=%d)",
		rec.VotesInvalid, after.Config.VoteThreshold)

	finished := before.Inferences[scenario.inferenceID]
	beforeStats := before.HostStats[finished.ExecutorSlot]
	afterStats := after.HostStats[finished.ExecutorSlot]
	require.Equal(t, beforeStats.Invalid+1, afterStats.Invalid)
	require.Equal(t, beforeStats.Cost-finished.ActualCost, afterStats.Cost)
	require.Equal(t, before.Balance+finished.ActualCost, after.Balance)
}

func TestFirstVoteV7RebuildInvalidates(t *testing.T) {
	scenario := applyFirstInvalidVote(t, "v7", 9)
	live, ok := scenario.sm.GetInference(scenario.inferenceID)
	require.True(t, ok)

	rebuilt := scenario.rebuild(t)
	require.Equal(t, types.StatusInvalidated, rebuilt.Status,
		"the journal's first Phase-A invalid vote must fold to Invalidated (weight=%d threshold=%d)",
		rebuilt.VotesInvalid, scenario.before.Config.VoteThreshold)
	require.Equal(t, live.Status, rebuilt.Status)
}

func TestFirstVoteV6StaysChallenged(t *testing.T) {
	scenario := applyFirstInvalidVote(t, "v6", 9)
	live, ok := scenario.sm.GetInference(scenario.inferenceID)
	require.True(t, ok)
	require.Equal(t, types.StatusChallenged, live.Status)
	scenario.requireAccountingUnchanged(t)

	rebuilt := scenario.rebuild(t)
	require.Equal(t, types.StatusChallenged, rebuilt.Status)
	scenario.requireAccountingUnchanged(t)
}

func TestFirstVoteV7AtThresholdStaysChallenged(t *testing.T) {
	scenario := applyFirstInvalidVote(t, "v7", 8)
	live, ok := scenario.sm.GetInference(scenario.inferenceID)
	require.True(t, ok)
	require.Equal(t, types.StatusChallenged, live.Status)
	scenario.requireAccountingUnchanged(t)
}

func TestFirstVoteV7ValidatesWithPriorValidMajority(t *testing.T) {
	executor := testutil.MustGenerateKey(t)
	validVoter := testutil.MustGenerateKey(t)
	invalidVoter := testutil.MustGenerateKey(t)
	otherHost := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(
		[]*signing.Secp256k1Signer{executor, validVoter, invalidVoter, otherHost}, []int{4, 9, 1, 2})
	scenario := newFirstVoteScenario(t, "v7", executor, group)

	scenario.vote(t, validVoter, true)
	scenario.before = scenario.sm.SnapshotState()
	finished := scenario.before.Inferences[scenario.inferenceID]
	require.NotNil(t, finished)
	require.Equal(t, types.StatusFinished, finished.Status)
	require.Equal(t, uint32(9), finished.VotesValid)
	require.Zero(t, finished.VotesInvalid)

	scenario.vote(t, invalidVoter, false)
	live, ok := scenario.sm.GetInference(scenario.inferenceID)
	require.True(t, ok)
	require.Equal(t, uint32(1), live.VotesInvalid)
	assert.Equal(t, types.StatusValidated, live.Status, "the first invalid vote must resolve the prior valid majority")
	scenario.assertNoValidationOwed(t, &live, otherHost.Address())
	scenario.requireAccountingUnchanged(t)

	rebuilt := scenario.rebuild(t)
	assert.Equal(t, types.StatusValidated, rebuilt.Status, "the journal must fold the prior valid majority to Validated")
	assert.Equal(t, live.Status, rebuilt.Status)
}

func TestFirstVoteV7InvalidationClearsOwedValidation(t *testing.T) {
	executor := testutil.MustGenerateKey(t)
	invalidVoter := testutil.MustGenerateKey(t)
	otherHost := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(
		[]*signing.Secp256k1Signer{executor, invalidVoter, otherHost}, []int{4, 9, 3})
	scenario := newFirstVoteScenario(t, "v7", executor, group)

	scenario.vote(t, invalidVoter, false)
	live, ok := scenario.sm.GetInference(scenario.inferenceID)
	require.True(t, ok)
	require.Equal(t, uint32(9), live.VotesInvalid)
	assert.Equal(t, types.StatusInvalidated, live.Status, "the first invalid vote must resolve the invalid majority")
	scenario.assertNoValidationOwed(t, &live, otherHost.Address())
}

const firstVoteEscrowID = "escrow-1"

type firstVoteScenario struct {
	sm          *StateMachine
	user        *signing.Secp256k1Signer
	inferenceID uint64
	before      types.EscrowState
	journal     []types.DiffRecord
}

func applyFirstInvalidVote(t *testing.T, version string, voterWeight int) firstVoteScenario {
	t.Helper()
	executor := testutil.MustGenerateKey(t)
	voter := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup([]*signing.Secp256k1Signer{executor, voter}, []int{16 - voterWeight, voterWeight})
	scenario := newFirstVoteScenario(t, version, executor, group)
	scenario.vote(t, voter, false)
	live, ok := scenario.sm.GetInference(scenario.inferenceID)
	require.True(t, ok)
	require.Equal(t, uint32(voterWeight), live.VotesInvalid)
	return scenario
}

func newFirstVoteScenario(t *testing.T, version string, executor *signing.Secp256k1Signer, group []types.SlotAssignment) firstVoteScenario {
	t.Helper()
	const (
		initialBalance = 100_000
		height         = 100
		timeMs         = height * testutil.HeightClockBlockMs
	)
	user := testutil.MustGenerateKey(t)
	config := testutil.DefaultConfig(len(group))
	require.Equal(t, uint32(8), config.VoteThreshold)
	store := testutil.MustMemoryStore(t, firstVoteEscrowID, user.Address(), config, group, initialBalance)
	sm, err := NewStateMachine(firstVoteEscrowID, config, group, initialBalance, user.Address(),
		signing.NewSecp256k1Verifier(), store, WithStateRootAndProtocolVersion(version))
	require.NoError(t, err)
	require.Equal(t, version, sm.ProtocolVersion())

	scenario := firstVoteScenario{sm: sm, user: user}

	// Give both versions the same journal, including the host stamp that establishes the v7 floor.
	hash := []byte{0x81}
	heartbeat := divHeartbeatTx(0, nil)
	heartbeat.GetHeartbeat().SlotsNum = uint64(len(group))
	scenario.apply(t, heartbeat)
	ack := &types.MsgHeightAck{
		RefNonce:          sm.LatestNonce(),
		SlotId:            0,
		ObservedHeight:    height,
		ObservedBlockHash: hash,
		ObservedTimeMs:    timeMs,
		SyncState:         types.SyncState_SYNCED,
		PeerSeen:          []byte{0x01, 0x00},
	}
	require.NoError(t, heightsync.SignAck(executor, ack))
	scenario.apply(t, &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}})

	id := sm.LatestNonce() + 1
	scenario.inferenceID = id
	executorSlot := group[id%uint64(len(group))]
	require.Equal(t, executor.Address(), executorSlot.ValidatorAddress)
	start := startTxWithTime(id, height, hash, timeMs)
	scenario.apply(t, start)
	started := start.GetStartInference()
	scenario.apply(t, txConfirm(&types.MsgConfirmStart{
		InferenceId: id,
		ExecutorSig: testutil.SignExecutorReceipt(t, executor, firstVoteEscrowID, id, started.PromptHash, started.Model,
			started.InputLength, started.MaxTokens, testutil.ReceiptStamp{Height: height, Hash: hash, TimeMs: timeMs}),
		ObservedHeight:    height,
		ObservedBlockHash: hash,
		ObservedTimeMs:    timeMs,
	}))
	finish := &types.MsgFinishInference{
		InferenceId: id, ExecutorSlot: executorSlot.SlotID, EscrowId: firstVoteEscrowID,
		ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40,
		ObservedHeight: height, ObservedBlockHash: hash, ObservedTimeMs: timeMs,
	}
	finish.ProposerSig = testutil.SignProposerTx(t, executor, finish)
	scenario.apply(t, txFinish(finish))

	scenario.before = sm.SnapshotState()
	finished := scenario.before.Inferences[id]
	require.NotNil(t, finished)
	require.Equal(t, types.StatusFinished, finished.Status)
	require.Zero(t, finished.VotesValid)
	require.Zero(t, finished.VotesInvalid)
	require.Positive(t, finished.ActualCost)
	require.GreaterOrEqual(t, scenario.before.HostStats[executorSlot.SlotID].Cost, finished.ActualCost)
	return scenario
}

func (s *firstVoteScenario) apply(t *testing.T, tx *types.DevshardTx) {
	t.Helper()
	diff := testutil.SignDiff(t, s.user, firstVoteEscrowID, s.sm.LatestNonce()+1, []*types.DevshardTx{tx})
	_, err := s.sm.ApplyDiff(diff)
	require.NoError(t, err)
	s.journal = append(s.journal, types.DiffRecord{Diff: diff})
}

func (s *firstVoteScenario) vote(t *testing.T, voter *signing.Secp256k1Signer, valid bool) {
	t.Helper()
	slots := s.sm.addressToSlots[voter.Address()]
	require.NotEmpty(t, slots)
	vote := &types.MsgValidation{InferenceId: s.inferenceID, ValidatorSlot: slots[0], Valid: valid, EscrowId: firstVoteEscrowID}
	vote.ProposerSig = testutil.SignProposerTx(t, voter, vote)
	s.apply(t, txValidation(vote))
}

func (s firstVoteScenario) assertNoValidationOwed(t *testing.T, rec *types.InferenceRecord, address string) {
	t.Helper()
	const seed = 42
	slots := s.sm.addressToSlots[address]
	require.NotEmpty(t, slots)
	mySlots := make(map[uint32]bool, len(slots))
	for _, slot := range slots {
		mySlots[slot] = true
	}
	executorSlots := s.sm.AddressSlotCount(s.sm.SlotAddress(rec.ExecutorSlot))
	assert.False(t, OwedValidation(seed, s.inferenceID, rec, mySlots, uint32(len(mySlots)),
		executorSlots, s.sm.TotalSlots(), s.sm.Config().ValidationRate),
		"a host that has not voted must stop owing validation once the inference is resolved")
}

func (s firstVoteScenario) rebuild(t *testing.T) types.InferenceRecord {
	t.Helper()
	require.NoError(t, s.sm.SealInference(s.inferenceID))
	_, live := s.sm.GetInference(s.inferenceID)
	require.False(t, live, "the rebuilt row must come from the diff journal")
	store := s.sm.inferenceStore
	require.NoError(t, store.DeleteSealedInferences(s.before.EscrowID))
	require.NoError(t, s.sm.RebuildSealedInferenceIndexFromDiffs(store, s.journal))
	rebuilt, ok := s.sm.LookupSealedInference(s.inferenceID)
	require.True(t, ok)
	return rebuilt
}

func (s firstVoteScenario) requireAccountingUnchanged(t *testing.T) {
	t.Helper()
	after := s.sm.SnapshotStateNoInferences()
	executorSlot := s.before.Inferences[s.inferenceID].ExecutorSlot
	require.Equal(t, s.before.HostStats[executorSlot].Invalid, after.HostStats[executorSlot].Invalid)
	require.Equal(t, s.before.HostStats[executorSlot].Cost, after.HostStats[executorSlot].Cost)
	require.Equal(t, s.before.Balance, after.Balance)
}
