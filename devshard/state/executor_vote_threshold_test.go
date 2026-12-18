package state

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// votersDriver runs a session whose slots are split unevenly between validator
// addresses: signers[i] holds slots[i] consecutive slots, and the floor driver
// signs each slot's messages with the key of the address that holds it.
type votersDriver struct {
	*floorDriver
	signers []*signing.Secp256k1Signer
	slotsOf map[string][]uint32
	journal []types.DiffRecord
}

var votersFloorHash = []byte{0x64}

const votersFloorHeight = uint64(100)

func newVotersDriver(t *testing.T, version string, slots ...int) *votersDriver {
	t.Helper()
	signers := make([]*signing.Secp256k1Signer, len(slots))
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, slots)
	bySlot := make([]*signing.Secp256k1Signer, len(group))
	slotsOf := make(map[string][]uint32, len(signers))
	for i, slot := range group {
		for _, s := range signers {
			if s.Address() == slot.ValidatorAddress {
				bySlot[i] = s
			}
		}
		slotsOf[slot.ValidatorAddress] = append(slotsOf[slot.ValidatorAddress], slot.SlotID)
	}
	config := testutil.DefaultConfig(len(group))
	store := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 1_000_000)
	sm, err := NewStateMachine("escrow-1", config, group, 1_000_000, user.Address(), signing.NewSecp256k1Verifier(), store,
		WithStateRootAndProtocolVersion(version))
	require.NoError(t, err)
	d := &votersDriver{floorDriver: &floorDriver{t: t, sm: sm, user: user, hosts: bySlot}, signers: signers, slotsOf: slotsOf}
	d.raiseFloor()
	return d
}

// apply records every diff it applies, so the journal fold can replay them.
func (d *votersDriver) apply(txs ...*types.DevshardTx) error {
	diff := testutil.SignDiff(d.t, d.user, "escrow-1", d.next(), txs)
	if _, err := d.sm.ApplyDiff(diff); err != nil {
		return err
	}
	d.journal = append(d.journal, types.DiffRecord{Diff: diff})
	return nil
}

// raiseFloor is floorDriver.raiseClock for a group of any size: a heartbeat
// framed for the whole group, then the ack of the slot whose turn it is.
func (d *votersDriver) raiseFloor() {
	d.t.Helper()
	d.turn++
	ref := d.next()
	require.NoError(d.t, d.apply(&types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(len(d.hosts)),
		Reason:   string(heightsync.ReasonQuietSession),
	}}}))
	slot := uint32(d.turn % uint64(len(d.hosts)))
	ack := &types.MsgHeightAck{
		RefNonce:          ref,
		SlotId:            slot,
		ObservedHeight:    votersFloorHeight,
		ObservedBlockHash: votersFloorHash,
		ObservedTimeMs:    int64(votersFloorHeight) * testutil.HeightClockBlockMs,
		SyncState:         types.SyncState_SYNCED,
		PeerSeen:          bytes.Repeat([]byte{0xff}, (len(d.hosts)+7)/8),
	}
	require.NoError(d.t, heightsync.SignAck(d.hosts[slot], ack))
	require.NoError(d.t, d.apply(&types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}}))
}

// slotOf is the first slot of signer's address.
func (d *votersDriver) slotOf(signer *signing.Secp256k1Signer) uint32 {
	return d.slotsOf[signer.Address()][0]
}

// pendingOn starts an inference that executorSlot runs. A start's id is its
// diff nonce and the executor is slot id % groupSize, so empty diffs move the
// nonce onto that slot first.
func (d *votersDriver) pendingOn(executorSlot uint32) uint64 {
	d.t.Helper()
	for d.next()%uint64(len(d.hosts)) != uint64(executorSlot) {
		require.NoError(d.t, d.apply())
	}
	id := d.next()
	require.NoError(d.t, d.apply(startTxWithTime(id, votersFloorHeight, votersFloorHash, int64(votersFloorHeight)*testutil.HeightClockBlockMs)))
	return id
}

func (d *votersDriver) startedOn(executorSlot uint32) uint64 {
	d.t.Helper()
	id := d.pendingOn(executorSlot)
	require.NoError(d.t, d.apply(d.confirmClock(id, votersFloorHeight, votersFloorHash)))
	return id
}

func (d *votersDriver) finishedOn(executorSlot uint32) uint64 {
	d.t.Helper()
	id := d.startedOn(executorSlot)
	finish := &types.MsgFinishInference{
		InferenceId: id, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: executorSlot, EscrowId: "escrow-1",
	}
	finish.ProposerSig = testutil.SignProposerTx(d.t, d.hosts[executorSlot], finish)
	require.NoError(d.t, d.apply(txFinish(finish)))
	return id
}

func (d *votersDriver) timeoutVotes(id uint64, reason types.TimeoutReason, voters ...*signing.Secp256k1Signer) *types.DevshardTx {
	d.t.Helper()
	votes := make([]*types.TimeoutVote, 0, len(voters))
	for _, s := range voters {
		vote := testutil.SignTimeoutVote(d.t, s, "escrow-1", id, reason, true)
		vote.VoterSlot = d.slotOf(s)
		votes = append(votes, vote)
	}
	return txTimeout(&types.MsgTimeoutInference{InferenceId: id, Reason: reason, Votes: votes})
}

func (d *votersDriver) errorMissVotes(id uint64, voters ...*signing.Secp256k1Signer) *types.DevshardTx {
	d.t.Helper()
	votes := make([]*types.ErrorMissVote, 0, len(voters))
	for _, s := range voters {
		vote := testutil.SignErrorMissVote(d.t, s, "escrow-1", id, true, testutil.TestResponseHash)
		vote.VoterSlot = d.slotOf(s)
		votes = append(votes, vote)
	}
	return txErrorMiss(&types.MsgErrorMiss{InferenceId: id, Votes: votes})
}

func (d *votersDriver) challenge(id uint64, by *signing.Secp256k1Signer) *types.DevshardTx {
	msg := &types.MsgValidation{InferenceId: id, ValidatorSlot: d.slotOf(by), Valid: false, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(d.t, by, msg)
	return txValidation(msg)
}

func (d *votersDriver) vote(id uint64, by *signing.Secp256k1Signer, valid bool) *types.DevshardTx {
	msg := &types.MsgValidationVote{InferenceId: id, VoterSlot: d.slotOf(by), VoteValid: valid, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(d.t, by, msg)
	return txVote(msg)
}

func (d *votersDriver) status(id uint64) types.InferenceStatus {
	d.t.Helper()
	rec, ok := d.sm.GetInference(id)
	require.True(d.t, ok)
	return rec.Status
}

// skewedVoters is a 16-slot group at the mainnet session threshold 8: big holds
// slots 0..7, a holds 8..10, b 11..13 and c 14..15.
func skewedVoters(t *testing.T, version string) (d *votersDriver, big, a, b, c *signing.Secp256k1Signer) {
	d = newVotersDriver(t, version, 8, 3, 3, 2)
	require.Equal(t, uint32(8), d.sm.VoteThreshold())
	return d, d.signers[0], d.signers[1], d.signers[2], d.signers[3]
}

// Test flow:
//  1. Start an inference that the 8-slot address runs, on v6 and on v7, and make its refusal due.
//  2. Post a refusal timeout with the accept votes of every other address (weight 8).
//  3. Assert v6 rejects it, since 8 never exceeds the threshold 8, and v7 applies it:
//     the executor takes a miss and the reservation goes back to the escrow.
func TestExecutorVoteThreshold_HalfSlotExecutorRefusalTimesOutOnlyOnV7(t *testing.T) {
	refused := types.TimeoutReason_TIMEOUT_REASON_REFUSED

	d6, _, a, b, c := skewedVoters(t, "v6")
	id := d6.pendingOn(3)
	makeTimeoutDue(t, d6.sm, id)
	require.Equal(t, uint32(8), d6.sm.VoteThresholdFor(id))
	require.ErrorIs(t, d6.apply(d6.timeoutVotes(id, refused, a, b, c)), types.ErrInsufficientVotes)
	require.Equal(t, types.StatusPending, d6.status(id))

	d7, _, a, b, c := skewedVoters(t, "v7")
	id = d7.pendingOn(3)
	makeTimeoutDue(t, d7.sm, id)
	require.Equal(t, uint32(4), d7.sm.VoteThresholdFor(id), "5 of the 8 voting slots")
	require.Equal(t, uint32(8), d7.sm.VoteThreshold(), "the session threshold itself is unchanged")
	before := d7.sm.SnapshotState()
	require.NoError(t, d7.apply(d7.timeoutVotes(id, refused, a, b, c)))
	after := d7.sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, after.Inferences[id].Status)
	require.Equal(t, uint32(1), after.HostStats[3].Missed)
	fee := after.Fees - before.Fees
	require.Equal(t, before.Balance+before.Inferences[id].ReservedCost-fee, after.Balance)
}

// Test flow:
//  1. On v7, start and confirm an inference that the 8-slot address runs.
//  2. Post execution timeouts with voting weight 2, 3 and 5.
//  3. Assert 2 and 3 are not enough and 5 is: the vote needs 5 of the 8 voting slots.
func TestExecutorVoteThreshold_V7NeedsFiveOfEightVotingSlots(t *testing.T) {
	execution := types.TimeoutReason_TIMEOUT_REASON_EXECUTION
	d, _, a, _, c := skewedVoters(t, "v7")
	id := d.startedOn(5)
	makeTimeoutDue(t, d.sm, id)
	require.ErrorIs(t, d.apply(d.timeoutVotes(id, execution, c)), types.ErrInsufficientVotes, "weight 2")
	require.ErrorIs(t, d.apply(d.timeoutVotes(id, execution, a)), types.ErrInsufficientVotes, "weight 3")
	require.NoError(t, d.apply(d.timeoutVotes(id, execution, a, c)), "weight 5")
	require.Equal(t, types.StatusTimedOut, d.status(id))
}

// Test flow:
//  1. On v7, start an inference that the 8-slot address runs and make its refusal due.
//  2. Post a timeout carrying the executor's own accept vote (weight 8) and one 3-slot voter.
//  3. Assert it is rejected: the executor's slots are not voters, so the weight that counts is 3.
func TestExecutorVoteThreshold_V7IgnoresTheExecutorsOwnVotes(t *testing.T) {
	refused := types.TimeoutReason_TIMEOUT_REASON_REFUSED
	d, big, a, _, _ := skewedVoters(t, "v7")
	id := d.pendingOn(2)
	makeTimeoutDue(t, d.sm, id)
	require.ErrorIs(t, d.apply(d.timeoutVotes(id, refused, big, a)), types.ErrInsufficientVotes)
	require.Equal(t, types.StatusPending, d.status(id))
}

// Test flow:
//  1. On v6 and v7, finish an inference that the 8-slot address runs.
//  2. Post an error miss with the accept votes of the other addresses.
//  3. Assert v6 rejects weight 8 and v7 applies weight 5: the executor takes a miss and is not paid.
func TestExecutorVoteThreshold_HalfSlotExecutorErrorMissAppliesOnlyOnV7(t *testing.T) {
	d6, _, a, b, c := skewedVoters(t, "v6")
	id := d6.finishedOn(1)
	require.ErrorIs(t, d6.apply(d6.errorMissVotes(id, a, b, c)), types.ErrInsufficientVotes)
	require.Equal(t, types.StatusFinished, d6.status(id))

	d7, _, a, _, c := skewedVoters(t, "v7")
	id = d7.finishedOn(1)
	require.NotZero(t, d7.sm.SnapshotState().HostStats[1].Cost)
	require.ErrorIs(t, d7.apply(d7.errorMissVotes(id, a)), types.ErrInsufficientVotes, "weight 3")
	require.NoError(t, d7.apply(d7.errorMissVotes(id, a, c)), "weight 5")
	st := d7.sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, st.Inferences[id].Status)
	require.Equal(t, uint32(1), st.HostStats[1].Missed)
	require.Zero(t, st.HostStats[1].Cost)
}

// Test flow:
//  1. On v6 and v7, finish an inference that the 8-slot address runs and challenge it from a 3-slot address.
//  2. Vote it invalid from the other addresses.
//  3. Assert v6 leaves it Challenged even at invalid weight 8, and v7 invalidates it at weight 5:
//     the executor takes an invalid and is not paid.
func TestExecutorVoteThreshold_HalfSlotExecutorChallengeResolvesOnlyOnV7(t *testing.T) {
	d6, _, a, b, c := skewedVoters(t, "v6")
	id := d6.finishedOn(4)
	require.NoError(t, d6.apply(d6.challenge(id, a)))
	require.NoError(t, d6.apply(d6.vote(id, b, false), d6.vote(id, c, false)))
	rec, ok := d6.sm.GetInference(id)
	require.True(t, ok)
	require.Equal(t, types.StatusChallenged, rec.Status)
	require.Equal(t, uint32(8), rec.VotesInvalid, "every slot that can vote is against it, and it still stands")

	d7, _, a, b, c := skewedVoters(t, "v7")
	id = d7.finishedOn(4)
	require.NoError(t, d7.apply(d7.challenge(id, a)))
	require.Equal(t, types.StatusChallenged, d7.status(id), "weight 3 is not 5")
	require.NotZero(t, d7.sm.SnapshotState().HostStats[4].Cost)
	require.NoError(t, d7.apply(d7.vote(id, c, false)))
	st := d7.sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, st.Inferences[id].Status)
	require.Equal(t, uint32(1), st.HostStats[4].Invalid)
	require.Zero(t, st.HostStats[4].Cost, "the executor is not paid for the invalid answer")
	require.NoError(t, d7.apply(d7.vote(id, b, false)), "a late vote on a resolved record is a no-op")
}

// Test flow:
//  1. On v7, finish an inference that the 8-slot address runs and challenge it.
//  2. Vote it valid from the two remaining addresses (weight 6).
//  3. Assert it is validated: the same bar applies to either verdict.
func TestExecutorVoteThreshold_V7ValidatesAChallengedAnswerOfAHalfSlotExecutor(t *testing.T) {
	d, _, a, b, c := skewedVoters(t, "v7")
	id := d.finishedOn(6)
	require.NoError(t, d.apply(d.challenge(id, c)))
	require.NoError(t, d.apply(d.vote(id, a, true), d.vote(id, b, true)))
	require.Equal(t, types.StatusValidated, d.status(id))
}

// Test flow:
//  1. On v7, start an inference that a 3-slot address runs (13 voting slots) and make its refusal due.
//  2. Post timeouts with voting weight 5 and then 8.
//  3. Assert 5 is rejected and 8 passes: ceil(9*13/16) = 8, the same share of the voters as before.
func TestExecutorVoteThreshold_V7SmallExecutorStillNeedsTheSameShare(t *testing.T) {
	refused := types.TimeoutReason_TIMEOUT_REASON_REFUSED
	d, big, _, b, c := skewedVoters(t, "v7")
	id := d.pendingOn(8)
	require.Equal(t, uint32(7), d.sm.VoteThresholdFor(id))
	makeTimeoutDue(t, d.sm, id)
	require.ErrorIs(t, d.apply(d.timeoutVotes(id, refused, b, c)), types.ErrInsufficientVotes, "weight 5")
	require.NoError(t, d.apply(d.timeoutVotes(id, refused, big)), "weight 8")
	require.Equal(t, types.StatusTimedOut, d.status(id))
}

// Test flow:
//  1. On v7, put one address on 15 slots and another on 1.
//  2. Ask for the threshold of a nonce each of them runs.
//  3. Assert the one-slot executor keeps the session threshold, and the one other slot can vote on the big executor.
func TestExecutorVoteThreshold_V7OneSlotExecutorKeepsTheSessionThreshold(t *testing.T) {
	d := newVotersDriver(t, "v7", 15, 1)
	require.Equal(t, uint32(8), d.sm.VoteThresholdFor(15), "slot 15 is the one-slot address")
	require.Equal(t, uint32(0), d.sm.VoteThresholdFor(0), "one vote of the one other slot")
}

// Test flow:
//  1. On v7, give every slot to one address.
//  2. Ask for the threshold of its nonce.
//  3. Assert the session threshold is kept: no other slot can vote, as before.
func TestExecutorVoteThreshold_V7SingleAddressGroupKeepsTheSessionThreshold(t *testing.T) {
	d := newVotersDriver(t, "v7", 16)
	require.Equal(t, uint32(8), d.sm.VoteThresholdFor(0))
}

// Test flow:
//  1. On v7, invalidate an 8-slot executor's answer by a challenge and one vote (weight 5).
//  2. Fold the journal into inference records, under v7 and under v6.
//  3. Assert the v7 fold reaches the live verdict, and the v6 fold of the same journal stays Challenged.
func TestExecutorVoteThreshold_V7FoldMatchesLiveApply(t *testing.T) {
	d, _, a, _, c := skewedVoters(t, "v7")
	id := d.finishedOn(7)
	require.NoError(t, d.apply(d.challenge(id, a), d.vote(id, c, false)))
	require.Equal(t, types.StatusInvalidated, d.status(id))

	st := d.sm.SnapshotState()
	folded := d.sm.foldInferenceRecordsFromDiffs(st.Group, st.Config.TokenPrice, st.Config.VoteThreshold, st.StateRootAndProtocolVersion, d.journal)
	require.NotNil(t, folded[id])
	require.Equal(t, types.StatusInvalidated, folded[id].Status)
	require.Equal(t, uint32(5), folded[id].VotesInvalid)

	v6 := d.sm.foldInferenceRecordsFromDiffs(st.Group, st.Config.TokenPrice, st.Config.VoteThreshold, "v6", d.journal)
	require.Equal(t, types.StatusChallenged, v6[id].Status)
}
