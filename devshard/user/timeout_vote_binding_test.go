package user

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"
)

type nopErrorMiss struct{}

func (nopErrorMiss) VerifyErrorMiss(context.Context, uint64, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, nil, "", nil
}

type slotClaimingVerifier struct {
	nopErrorMiss
	signer      *signing.Secp256k1Signer
	claimedSlot uint32
	escrowID    string
}

func (m *slotClaimingVerifier) VerifyTimeout(_ context.Context, inferenceID uint64, reason types.TimeoutReason, _ *host.InferencePayload, _ []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	data, err := types.CanonicalSignedBytes(&types.TimeoutVoteContent{
		EscrowId:    m.escrowID,
		InferenceId: inferenceID,
		Reason:      reason,
		Accept:      true,
	})
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	sig, err := m.signer.Sign(data)
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	return true, sig, m.claimedSlot, nil, "", nil
}

type timeoutVoteFixture struct {
	session *Session
	userSM  *state.StateMachine
	signers []*signing.Secp256k1Signer
	group   []types.SlotAssignment
	config  types.SessionConfig
	rig     *floorRig
	id      uint64
}

func sendUnreceiptedAtSlotOne(t *testing.T, session *Session, rig *floorRig, slots int) uint64 {
	t.Helper()
	ctx := context.Background()
	for (session.Nonce()+1)%uint64(slots) != 1 {
		err := session.sendDiffRound(ctx, nil, false)
		require.NoError(t, err)
	}
	id := session.Nonce() + 1
	for i, c := range session.clients {
		session.clients[i] = noReceiptClient{c}
	}
	_, err := session.SendInference(ctx, InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	})
	require.NoError(t, err)
	session.mu.Lock()
	session.clearPendingTxs()
	session.mu.Unlock()
	rig.raise(t, session, 100_000)
	return id
}

func newTimeoutVoteFixture(t *testing.T) *timeoutVoteFixture {
	t.Helper()

	signers := make([]*signing.Secp256k1Signer, 4)
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 4, 1})
	config := types.SessionConfig{
		RefusalTimeout:   1,
		ExecutionTimeout: 1200,
		TokenPrice:       1,
		FeePerNonce:      5,
		VoteThreshold:    uint32(len(group)) / 2, // 7/2 = 3, need >3
	}
	session, _, rig := armedSessionFor(t, group, signers, config, 100000, 100)
	id := sendUnreceiptedAtSlotOne(t, session, rig, len(group))
	userSM := session.StateMachine()
	require.Equal(t, types.StatusPending, userSM.SnapshotState().Inferences[id].Status)

	return &timeoutVoteFixture{session: session, userSM: userSM, signers: signers, group: group, config: config, rig: rig, id: id}
}

// coverRefusal waits out RefusalTimeout after the start stamp, then moves the
// floor. The chain accepts a refusal only once the new floor's polled header
// time is past the start stamp's header time by that window.
func (f *timeoutVoteFixture) coverRefusal(t *testing.T) {
	t.Helper()
	rec := f.userSM.SnapshotState().Inferences[f.id]
	f.rig.coverTimeout(t, f.session, headerStampMs(t, f.userSM, rec.StartedAtHeight, rec.StartedAtBlockHash), time.Second)
}

func (f *timeoutVoteFixture) dropHostReceipts() {
	f.session.mu.Lock()
	defer f.session.mu.Unlock()
	f.session.clearPendingTxs()
}

func (f *timeoutVoteFixture) collect(t *testing.T, verifiers map[int]TimeoutVerifier) []*types.TimeoutVote {
	t.Helper()
	votes, _, _, err := f.session.CollectTimeoutVotes(context.Background(), f.id,
		types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		&host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		}, verifiers, nil)
	require.NoError(t, err)
	return votes
}

func timeoutTxFor(inferenceID uint64, votes []*types.TimeoutVote) *types.DevshardTx {
	return &types.DevshardTx{
		Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
			InferenceId: inferenceID,
			Reason:      types.TimeoutReason_TIMEOUT_REASON_REFUSED,
			Votes:       votes,
		}},
	}
}

func TestCollectTimeoutVotes_RejectsSpoofedVoterSlot(t *testing.T) {
	f := newTimeoutVoteFixture(t)

	const spoofedSlot = uint32(2)
	require.Equal(t, f.signers[2].Address(), f.userSM.SlotAddress(spoofedSlot))
	require.Equal(t, uint32(4), f.userSM.AddressSlotCount(f.signers[2].Address()))

	votes := f.collect(t, map[int]TimeoutVerifier{
		0: &slotClaimingVerifier{signer: f.signers[0], claimedSlot: spoofedSlot, escrowID: "escrow-1"},
	})

	require.Empty(t, votes, "vote claiming another validator's slot must not be collected")
	require.False(t, f.session.HasSufficientTimeoutVotes(f.id, votes))
}

type delayedVerifier struct {
	inner TimeoutVerifier
	delay time.Duration
}

func (d *delayedVerifier) VerifyTimeout(ctx context.Context, inferenceID uint64, reason types.TimeoutReason, p *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	select {
	case <-time.After(d.delay):
	case <-ctx.Done():
		return false, nil, 0, nil, "", ctx.Err()
	}
	return d.inner.VerifyTimeout(ctx, inferenceID, reason, p, diffs, artifacts)
}

func (d *delayedVerifier) VerifyErrorMiss(ctx context.Context, inferenceID uint64, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return d.inner.VerifyErrorMiss(ctx, inferenceID, diffs, artifacts)
}

func TestCollectTimeoutVotes_SpoofedVoteDoesNotDisplaceHonestQuorum(t *testing.T) {
	f := newTimeoutVoteFixture(t)

	honest := func(signer *signing.Secp256k1Signer, slotIdx int) TimeoutVerifier {
		return &delayedVerifier{
			inner: &mockTimeoutVerifier{accept: true, signer: signer, group: f.group, slotIdx: slotIdx},
			delay: 50 * time.Millisecond,
		}
	}

	// Executor is group[1 % 7] = signers[1], which CollectTimeoutVotes excludes.
	votes := f.collect(t, map[int]TimeoutVerifier{
		0: &slotClaimingVerifier{signer: f.signers[0], claimedSlot: 2, escrowID: "escrow-1"}, // spoofer
		2: honest(f.signers[2], 2),
		6: honest(f.signers[3], 6),
	})

	require.NotEmpty(t, votes, "honest votes are still collected after the spoofed one is dropped")
	for _, v := range votes {
		require.NotEqual(t, f.signers[0].Address(), f.userSM.SlotAddress(v.VoterSlot),
			"no vote may be credited to the spoofing responder")
	}
	require.True(t, f.session.HasSufficientTimeoutVotes(f.id, votes), "honest weight exceeds threshold 3")
	f.coverRefusal(t)

	before := f.userSM.SnapshotState()
	_, applied, err := f.userSM.ApplyLocalBestEffort(before.LatestNonce+1, []*types.DevshardTx{timeoutTxFor(f.id, votes)})
	require.NoError(t, err)
	require.Len(t, applied, 1, "timeout tx applies")
	require.Equal(t, types.StatusTimedOut, f.userSM.SnapshotState().Inferences[f.id].Status)
}

func TestCollectTimeoutVotes_AcceptsPrimarySlotOfMultiSlotHost(t *testing.T) {
	f := newTimeoutVoteFixture(t)

	// signers[2] owns slots 2..5. Contact it at index 3 while it reports slot 2.
	require.Equal(t, uint32(3), f.group[3].SlotID)
	require.Equal(t, f.signers[2].Address(), f.group[3].ValidatorAddress)

	votes := f.collect(t, map[int]TimeoutVerifier{
		3: &slotClaimingVerifier{signer: f.signers[2], claimedSlot: 2, escrowID: "escrow-1"},
	})

	require.Len(t, votes, 1, "a host signing for another of its own slots is valid")
	require.Equal(t, uint32(2), votes[0].VoterSlot)
	require.True(t, f.session.HasSufficientTimeoutVotes(f.id, votes), "weight 4 exceeds threshold 3")
}

func TestCollectTimeoutVotes_RejectsForeignEscrowSignature(t *testing.T) {
	f := newTimeoutVoteFixture(t)

	votes := f.collect(t, map[int]TimeoutVerifier{
		2: &slotClaimingVerifier{signer: f.signers[2], claimedSlot: 2, escrowID: "escrow-other"},
	})

	require.Empty(t, votes, "vote signed over a different escrow id must not be collected")
}

// Test flow:
//  1. Build a v6 and a v7 session over a 16-slot group where one address holds 8 slots and three others hold 3, 3 and 2.
//  2. Ask whether votes on a nonce of the 8-slot address are sufficient: from every other address, from two of them, and with the executor's own vote added.
//  3. Assert v6 needs more than 8 and so never passes, while v7 passes weight 5 and does not count the executor's own vote.
func TestHasSufficientTimeoutVotes_MeasuresTheThresholdOverTheVoters(t *testing.T) {
	signers := make([]*signing.Secp256k1Signer, 4)
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{8, 3, 3, 2})
	config := types.SessionConfig{
		RefusalTimeout: 60, ExecutionTimeout: 1200, TokenPrice: 1,
		VoteThreshold: uint32(len(group)) / 2,
	}
	verifier := signing.NewSecp256k1Verifier()
	accept := func(slots ...uint32) []*types.TimeoutVote {
		votes := make([]*types.TimeoutVote, 0, len(slots))
		for _, slot := range slots {
			votes = append(votes, &types.TimeoutVote{VoterSlot: slot, Accept: true})
		}
		return votes
	}
	// Nonce 3 runs on slot 3, held by signers[0]; slots 8, 11 and 14 are the first of the other three addresses.
	const nonce = uint64(3)
	for _, tc := range []struct {
		version           string
		threshold         uint32
		allOthers, twoOf  bool
		withExecutorVotes bool
	}{
		{version: "v6", threshold: 8, allOthers: false, twoOf: false, withExecutorVotes: true},
		{version: "v7", threshold: 4, allOthers: true, twoOf: true, withExecutorVotes: false},
	} {
		t.Run(tc.version, func(t *testing.T) {
			sm := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, userKey.Address(), verifier,
				state.WithStateRootAndProtocolVersion(tc.version))
			session, err := NewSession(sm, userKey, "escrow-1", group, make([]HostClient, len(group)), verifier)
			require.NoError(t, err)
			require.Equal(t, tc.threshold, sm.VoteThresholdFor(nonce))
			require.Equal(t, tc.allOthers, session.HasSufficientTimeoutVotes(nonce, accept(8, 11, 14)), "weight 8")
			require.Equal(t, tc.twoOf, session.HasSufficientTimeoutVotes(nonce, accept(8, 14)), "weight 5")
			require.Equal(t, tc.withExecutorVotes, session.HasSufficientTimeoutVotes(nonce, accept(0, 8)), "executor 8 + weight 3")
		})
	}
}

func TestHasSufficientTimeoutVotes_DedupesByAddress(t *testing.T) {
	signers := make([]*signing.Secp256k1Signer, 4)
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{2, 2, 2, 1})
	config := types.SessionConfig{
		RefusalTimeout: 60, ExecutionTimeout: 1200, TokenPrice: 1,
		VoteThreshold: uint32(len(group)) / 2,
	}
	verifier := signing.NewSecp256k1Verifier()
	sm := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, userKey.Address(), verifier)
	clients := make([]HostClient, len(group))
	session, err := NewSession(sm, userKey, "escrow-1", group, clients, verifier)
	require.NoError(t, err)

	// Slots 0 and 1 are both owned by signers[0].
	require.Equal(t, sm.SlotAddress(0), sm.SlotAddress(1))
	votes := []*types.TimeoutVote{
		{VoterSlot: 0, Accept: true},
		{VoterSlot: 1, Accept: true},
	}
	require.False(t, session.HasSufficientTimeoutVotes(6, votes),
		"one address must contribute weight 2 once, not 2 twice")
}

func TestApplyTimeout_SingleSpoofedVoteRejectsWholeTx(t *testing.T) {
	signers := make([]*signing.Secp256k1Signer, 4)
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 4, 1})
	config := types.SessionConfig{
		RefusalTimeout: 1, ExecutionTimeout: 1200, TokenPrice: 1, FeePerNonce: 5,
		VoteThreshold: uint32(len(group)) / 2, // 3
	}
	verifier := signing.NewSecp256k1Verifier()
	id := uint64(len(group)) + 1
	feed := openPollFeed(t)
	feed.progress(t, 100)

	signVote := func(s *signing.Secp256k1Signer, slot uint32) *types.TimeoutVote {
		data, err := types.CanonicalSignedBytes(&types.TimeoutVoteContent{
			EscrowId: "escrow-1", InferenceId: id,
			Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Accept: true,
		})
		require.NoError(t, err)
		sig, err := s.Sign(data)
		require.NoError(t, err)
		return &types.TimeoutVote{VoterSlot: slot, Accept: true, Signature: sig}
	}

	seed := func(sm *state.StateMachine) {
		raiseRawFloor(t, sm, signers[0], uint64(len(group)), 100)
		for sm.LatestNonce()+1 < id {
			_, _, err := sm.ApplyLocalBestEffort(sm.LatestNonce()+1, nil)
			require.NoError(t, err)
		}
		_, applied, err := sm.ApplyLocalBestEffort(id, []*types.DevshardTx{{
			Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
				InferenceId: id, Model: "llama", InputLength: 100, MaxTokens: testutil.TestMaxTokens,
				ObservedHeight: 100, ObservedBlockHash: []byte{0xaa},
			}},
		}})
		require.NoError(t, err)
		require.Len(t, applied, 1)
	}

	// signers[2] (slot 2, weight 4) + signers[3] (slot 6, weight 1) = 5 > 3.
	honest := []*types.TimeoutVote{signVote(signers[2], 2), signVote(signers[3], 6)}
	spoofed := signVote(signers[0], 2) // own key, someone else's slot

	clean := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, userKey.Address(), verifier, state.WithHeaderTimes(feed.gateway))
	seed(clean)
	stamp, ok := feed.gateway.StoredAt(100)
	require.True(t, ok)
	target := time.UnixMilli(stamp.TimeMs).Add(time.Second)
	if d := time.Until(target); d > 0 {
		time.Sleep(d + 30*time.Millisecond)
	}
	feed.progress(t, 101)
	raiseRawFloor(t, clean, signers[0], uint64(len(group)), 101)
	_, applied, err := clean.ApplyLocalBestEffort(clean.LatestNonce()+1, []*types.DevshardTx{timeoutTxFor(id, honest)})
	require.NoError(t, err)
	require.Len(t, applied, 1, "honest quorum alone applies")
	require.Equal(t, types.StatusTimedOut, clean.SnapshotState().Inferences[id].Status)

	poisoned := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, userKey.Address(), verifier, state.WithHeaderTimes(feed.gateway))
	seed(poisoned)
	raiseRawFloor(t, poisoned, signers[0], uint64(len(group)), 101)
	before := poisoned.SnapshotState()
	all := append(append([]*types.TimeoutVote{}, honest...), spoofed)
	_, applied, err = poisoned.ApplyLocalBestEffort(poisoned.LatestNonce()+1, []*types.DevshardTx{timeoutTxFor(id, all)})
	require.NoError(t, err, "the surrounding best-effort diff still commits")
	require.Empty(t, applied, "one spoofed vote rejects the entire timeout tx")

	after := poisoned.SnapshotState()
	require.Equal(t, types.StatusPending, after.Inferences[id].Status, "inference not timed out")
	require.Equal(t, before.LatestNonce+1, after.LatestNonce, "nonce still consumed")
	require.Equal(t, before.Balance-config.FeePerNonce, after.Balance, "fee still charged")
}

func TestSendPendingDiff_ReportsDroppedTimeoutTx(t *testing.T) {
	t.Run("dropped", func(t *testing.T) {
		f := newTimeoutVoteFixture(t)
		f.dropHostReceipts()
		data, err := types.CanonicalSignedBytes(&types.TimeoutVoteContent{
			EscrowId: "escrow-1", InferenceId: f.id,
			Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Accept: true,
		})
		require.NoError(t, err)
		sig, err := f.signers[0].Sign(data)
		require.NoError(t, err)

		f.session.AddPendingTimeoutTx(f.id, types.TimeoutReason_TIMEOUT_REASON_REFUSED,
			[]*types.TimeoutVote{{VoterSlot: 2, Accept: true, Signature: sig}})

		before := f.userSM.SnapshotState()
		diff, err := f.session.sendPendingDiff(context.Background(), nil, nil)
		require.NoError(t, err)
		require.False(t, HasMsgTimeout(diff.Txs, f.id), "rejected timeout tx is not in the diff")

		after := f.userSM.SnapshotState()
		require.Equal(t, types.StatusPending, after.Inferences[f.id].Status)
		require.Equal(t, before.LatestNonce, after.LatestNonce)
		require.Equal(t, before.Fees, after.Fees)
		require.Zero(t, diff.Nonce)
		require.Empty(t, f.session.PendingTxs())
	})

	t.Run("applied", func(t *testing.T) {
		f := newTimeoutVoteFixture(t)
		f.dropHostReceipts()
		votes := f.collect(t, map[int]TimeoutVerifier{
			2: &mockTimeoutVerifier{accept: true, signer: f.signers[2], group: f.group, slotIdx: 2},
			6: &mockTimeoutVerifier{accept: true, signer: f.signers[3], group: f.group, slotIdx: 6},
		})
		require.True(t, f.session.HasSufficientTimeoutVotes(f.id, votes))
		f.coverRefusal(t)

		f.session.AddPendingTimeoutTx(f.id, types.TimeoutReason_TIMEOUT_REASON_REFUSED, votes)
		diff, err := f.session.sendPendingDiff(context.Background(), nil, nil)
		require.NoError(t, err)
		require.True(t, HasMsgTimeout(diff.Txs, f.id))
		require.Equal(t, types.StatusTimedOut, f.userSM.SnapshotState().Inferences[f.id].Status)
	})
}

func TestVoteTimeout_ReservedSpaceCarriesTimeoutInOnePaidNonce(t *testing.T) {
	f := newTimeoutVoteFixture(t)
	f.dropHostReceipts()
	s := f.session
	verifier := &mockTimeoutVerifier{accept: true, signer: f.signers[2], group: f.group, slotIdx: 2}
	votes := f.collect(t, map[int]TimeoutVerifier{2: verifier})
	require.True(t, s.HasSufficientTimeoutVotes(f.id, votes))
	s.diffTxByteLimit = proto.Size(timeoutTxFor(f.id, votes))

	var invalid []*types.DevshardTx
	for _, slot := range []uint32{2, 6} {
		tx := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{
			InferenceId: f.id, ValidatorSlot: slot, EscrowId: s.escrowID,
			ProposerSig: make([]byte, 65),
		}}}
		invalid = append(invalid, tx)
	}
	require.Greater(t, proto.Size(invalid[0])+proto.Size(invalid[1]), s.diffTxByteLimit)
	require.NoError(t, s.ProcessResponse(2, &host.HostResponse{Mempool: invalid}, f.id))
	require.Equal(t, invalid, s.PendingTxs())
	for i, client := range s.clients {
		s.clients[i] = struct{ HostClient }{client}
	}
	s.clients[2] = struct {
		HostClient
		TimeoutVerifier
	}{s.clients[2], verifier}
	before := s.sm.SnapshotState()

	result, needsWait, err := s.VoteTimeout(context.Background(), f.id, time.Now().Add(-time.Hour), nil,
		types.TimeoutReason_TIMEOUT_REASON_REFUSED)

	require.ErrorContains(t, err, "timed out")
	require.False(t, needsWait)
	require.True(t, result.Applied)
	after := s.sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, after.Inferences[f.id].Status)
	require.Equal(t, before.LatestNonce+1, after.LatestNonce)
	require.Equal(t, before.Config.FeePerNonce, after.Fees-before.Fees)
	require.Equal(t, invalid, s.PendingTxs())
}

func TestCollectTimeoutVotes_WarmKeySignedVotesAccepted(t *testing.T) {
	session, coldKeys, warmKeys := setupWarmKeySession(t, 3)

	ctx := context.Background()
	_, err := session.SendInference(ctx, defaultParams)
	require.NoError(t, err)

	group := session.group
	executorIdx := int(1 % uint64(len(group)))
	verifiers := make(map[int]TimeoutVerifier, len(group))
	for i := range group {
		if i == executorIdx {
			continue
		}
		verifiers[i] = &mockTimeoutVerifier{accept: true, signer: warmKeys[i], group: group, slotIdx: i}
	}

	votes, _, _, err := session.CollectTimeoutVotes(ctx, 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		&host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		}, verifiers, nil)
	require.NoError(t, err)

	require.NotEmpty(t, votes, "votes signed by an authorized warm key must be collected")
	for _, v := range votes {
		require.Equal(t, coldKeys[v.VoterSlot].Address(), session.StateMachine().SlotAddress(v.VoterSlot))
	}
	require.True(t, session.HasSufficientTimeoutVotes(1, votes))
}

func TestCollectTimeoutVotes_UnauthorizedWarmKeyRejected(t *testing.T) {
	session, _, _ := setupWarmKeySession(t, 3)

	ctx := context.Background()
	_, err := session.SendInference(ctx, defaultParams)
	require.NoError(t, err)

	group := session.group
	stranger := testutil.MustGenerateKey(t)
	executorIdx := int(1 % uint64(len(group)))
	verifiers := make(map[int]TimeoutVerifier, len(group))
	for i := range group {
		if i == executorIdx {
			continue
		}
		verifiers[i] = &mockTimeoutVerifier{accept: true, signer: stranger, group: group, slotIdx: i}
	}

	votes, _, _, err := session.CollectTimeoutVotes(ctx, 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		&host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		}, verifiers, nil)
	require.NoError(t, err)
	require.Empty(t, votes, "a key the resolver does not authorize must not be counted")
}

func TestCollectTimeoutVotes_WarmKeyFromCachedBindingWhenResolverFails(t *testing.T) {
	coldKeys := makeKeys(t, 3)
	warmKeys := makeKeys(t, 3)
	accept := acceptResolver(warmKeys, coldKeys)
	resolverFails := false
	resolver := state.WarmKeyResolver(func(warmAddr, coldAddr string) (bool, error) {
		if resolverFails {
			return false, context.DeadlineExceeded
		}
		return accept(warmAddr, coldAddr)
	})

	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(coldKeys)
	config := testutil.DefaultConfig(3)
	verifier := signing.NewSecp256k1Verifier()
	smOpts := []state.SMOption{state.WithWarmKeyResolver(resolver), state.WithHeaderTimes(polledSource(t))}

	clients := make([]HostClient, 3)
	for i := range coldKeys {
		sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userKey.Address(), verifier,
			testutil.MustMemoryStore(t, "escrow-1", userKey.Address(), config, group, 100000), smOpts...)
		require.NoError(t, err)
		h, err := host.NewHost(sm, warmKeys[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10), host.WithChainOracle(testTip()))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}
	userSM, err := state.NewStateMachine("escrow-1", config, group, 100000, userKey.Address(), verifier,
		testutil.MustMemoryStore(t, "escrow-1", userKey.Address(), config, group, 100000), smOpts...)
	require.NoError(t, err)
	session, err := NewSession(userSM, userKey, "escrow-1", group, clients, verifier)
	require.NoError(t, err)

	ctx := context.Background()
	for i := 0; i < 4; i++ {
		_, err = session.SendInference(ctx, defaultParams)
		require.NoError(t, err)
	}
	require.Len(t, userSM.WarmKeys(), 3, "warm bindings cached by the applied receipts")

	resolverFails = true

	executorIdx := int(1 % uint64(len(group)))
	verifiers := make(map[int]TimeoutVerifier, len(group))
	for i := range group {
		if i == executorIdx {
			continue
		}
		verifiers[i] = &mockTimeoutVerifier{accept: true, signer: warmKeys[i], group: group, slotIdx: i}
	}

	votes, _, _, err := session.CollectTimeoutVotes(ctx, 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		&host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		}, verifiers, nil)
	require.NoError(t, err)
	require.True(t, session.HasSufficientTimeoutVotes(1, votes),
		"cached warm bindings must verify without reaching the resolver")
}

// Test flow:
//  1. Arm a session, send an inference that executor slot 1 never receipts, and raise the floor past its refusal deadline.
//  2. Bind slot 4 to warm1 and have it vote with warm2, a second key its cold address also granted.
//  3. Collect the timeout votes; Apply rejects that vote and with it the whole message, so the collector must drop it.
//  4. Expect the honest quorum to be kept and Apply to time the inference out.
func TestCollectTimeoutVotes_SecondGrantedWarmKeyDoesNotDiscardHonestQuorum(t *testing.T) {
	const n = 5
	coldKeys := makeKeys(t, n)
	warm1 := makeKeys(t, n)
	warm2 := makeKeys(t, n)
	granted := make(map[string]string, 2*n)
	for i := range coldKeys {
		granted[warm1[i].Address()] = coldKeys[i].Address()
		granted[warm2[i].Address()] = coldKeys[i].Address()
	}
	resolver := state.WarmKeyResolver(func(warmAddr, coldAddr string) (bool, error) {
		return granted[warmAddr] == coldAddr, nil
	})

	group := testutil.MakeGroup(coldKeys)
	config := testutil.DefaultConfig(n)
	smOpts := []state.SMOption{state.WithWarmKeyResolver(resolver)}
	session, _, rig := armedSessionWithSM(t, group, coldKeys, config, 100000, 100, smOpts)
	userSM := session.StateMachine()

	ctx := context.Background()
	id := sendUnreceiptedAtSlotOne(t, session, rig, n)
	require.Equal(t, types.StatusPending, userSM.SnapshotState().Inferences[id].Status)
	userSM.InjectWarmKeys(map[uint32]string{4: warm1[4].Address()})

	honest := func(i int) TimeoutVerifier {
		return &delayedVerifier{
			inner: &mockTimeoutVerifier{accept: true, signer: coldKeys[i], group: group, slotIdx: i},
			delay: 50 * time.Millisecond,
		}
	}
	votes, _, _, err := session.CollectTimeoutVotes(ctx, id, types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		&host.InferencePayload{
			Prompt: testutil.TestPrompt, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		}, map[int]TimeoutVerifier{
			0: honest(0), 2: honest(2), 3: honest(3),
			4: &mockTimeoutVerifier{accept: true, signer: warm2[4], group: group, slotIdx: 4},
		}, nil)
	require.NoError(t, err)
	for _, v := range votes {
		require.NotEqual(t, uint32(4), v.VoterSlot, "the warm2 vote must not be collected")
	}
	require.True(t, session.HasSufficientTimeoutVotes(id, votes))

	// The hand-rolled session starts this inference on an empty floor, so
	// StartedAtHeight stays 0. A refusal applies only once that stamp is set.
	statetest.ArmRefusalDue(t, userSM, id)

	before := userSM.SnapshotState()
	_, applied, err := userSM.ApplyLocalBestEffort(before.LatestNonce+1, []*types.DevshardTx{timeoutTxFor(id, votes)})
	require.NoError(t, err)
	require.Len(t, applied, 1)
	require.Equal(t, types.StatusTimedOut, userSM.SnapshotState().Inferences[id].Status)
}
