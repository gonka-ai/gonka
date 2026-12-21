package host

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/internal/testutil"
	"devshard/stub"
	"devshard/types"
)

// Test flow:
//  1. Have the first verifier sign and persist a vote for an open dispute.
//  2. Bind a different group participant to the same store before its turn.
//  3. Require the second participant to refuse the request without serving the first participant's vote.
func TestVerifyUsageChallengeRejectsAnotherParticipantsStoredVote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inferenceID = 1
		secondTestSigner := testutil.MustGenerateKey(t)
		check := usageTestVerifier(func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		fixture := newUsageTestFixture(t, inferenceID, check, secondTestSigner)
		first := fixture.host
		stored, err := first.VerifyUsageChallenge(t.Context(), inferenceID, nil, nil)
		require.NoError(t, err)
		address, err := first.sm.VerifyUsageChallengeVote(inferenceID, stored)
		require.NoError(t, err)
		require.NotEqual(t, secondTestSigner.Address(), address)
		require.Error(t, first.sm.CanVerifyUsageChallenge(inferenceID, secondTestSigner.Address(), nil))

		second, err := NewHost(first.sm, secondTestSigner, stub.NewInferenceEngine(), usageTestEscrow, first.Group(), nil,
			WithValidator(check), WithStorage(fixture.store), WithEpochID(first.EpochID()))
		require.NoError(t, err)
		t.Cleanup(second.Close)
		reply, err := second.VerifyUsageChallenge(t.Context(), inferenceID, nil, nil)
		require.Nil(t, reply)
		require.Error(t, err)
	})
}

// Test flow:
//  1. Store a vote naming the local slot with an invalid signature.
//  2. Require verification to reject the stored bytes without serving a vote.
func TestVerifyUsageChallengeRejectsInvalidStoredSignature(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inference = 1
		fixture := newUsageTestFixture(t, inference, nil)
		invalid := &types.UsageChallengeVote{
			VoterSlot: fixture.host.PrimarySlot(),
			Method:    types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU,
			Outcome:   usageTestValid,
			Signature: []byte("invalid"),
		}
		data, err := proto.Marshal(invalid)
		require.NoError(t, err)
		_, err = fixture.store.StoreUsageChallengeVote(t.Context(), usageTestEscrow, inference, fixture.host.EpochID(), data)
		require.NoError(t, err)
		vote, err := fixture.host.VerifyUsageChallenge(t.Context(), inference, nil, nil)
		require.Nil(t, vote)
		require.ErrorIs(t, err, types.ErrInvalidVoteSig)
	})
}

// Test flow:
//  1. Pause the local checker after it reads an empty vote slot.
//  2. Insert a validly signed foreign answer through the raw storage writer.
//  3. Require the local checker to reject the winning bytes when its own write loses.
func TestVerifyUsageChallengeRejectsForeignConcurrentWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inference = 1
		other := testutil.MustGenerateKey(t)
		started := make(chan struct{})
		release := make(chan struct{})
		fixture := newUsageTestFixture(t, inference, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			close(started)
			select {
			case <-release:
				return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
			case <-ctx.Done():
				return devshard.UsageChallengeResult{}, ctx.Err()
			}
		}, other)
		foreign, err := NewHost(fixture.host.sm, other, stub.NewInferenceEngine(), usageTestEscrow, fixture.host.Group(), nil)
		require.NoError(t, err)
		t.Cleanup(foreign.Close)
		record, found := fixture.host.sm.Inference(inference)
		require.True(t, found)
		request := devshard.ValidateRequest{EscrowID: usageTestEscrow, InferenceID: inference, ResponseHash: record.ResponseHash}
		vote, err := foreign.signUsageChallengeVote(t.Context(), request, foreign.PrimarySlot(), devshard.UsageChallengeResult{Outcome: usageTestValid})
		require.NoError(t, err)
		address, err := fixture.host.sm.VerifyUsageChallengeVote(inference, vote)
		require.NoError(t, err)
		require.Equal(t, other.Address(), address)
		data, err := proto.Marshal(vote)
		require.NoError(t, err)
		reply := callUsageTestHost(fixture.host, t.Context(), inference)
		<-started
		winner, err := fixture.store.StoreUsageChallengeVote(t.Context(), usageTestEscrow, inference, fixture.host.EpochID(), data)
		close(release)
		require.NoError(t, err)
		require.Equal(t, data, winner)
		result := <-reply
		require.Nil(t, result.vote)
		require.ErrorIs(t, result.err, types.ErrInvalidVoteSig)
	})
}

// Test flow:
//  1. Bind the store on one inference and admit a second participant on another inference.
//  2. Require the second participant to refuse the shared store even though the vote slot is empty.
func TestVerifyUsageChallengeRejectsForeignStoreBeforeFirstVote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const firstInference, secondInference = 1, 2
		other := testutil.MustGenerateKey(t)
		check := usageTestVerifier(func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		fixture := newUsageTestFixture(t, secondInference, check, other)
		first := fixture.host
		_, err := first.VerifyUsageChallenge(t.Context(), firstInference, nil, nil)
		require.NoError(t, err)
		second, err := NewHost(first.sm, other, stub.NewInferenceEngine(), usageTestEscrow, first.Group(), nil,
			WithValidator(check), WithStorage(fixture.store), WithEpochID(first.EpochID()))
		require.NoError(t, err)
		t.Cleanup(second.Close)
		asOf := first.sm.LatestNonce() + 1
		floor, found := first.sm.HeightSyncFloorPointAsOf(asOf)
		require.True(t, found)
		failures := []*types.UsageChallengeRPCFailure{{
			Address: first.sm.SlotAddress(first.PrimarySlot()), FloorAsOfNonce: asOf, FloorTimeMs: floor.TimeMs,
			Code: types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED,
		}}
		require.NoError(t, first.sm.CanVerifyUsageChallenge(secondInference, other.Address(), failures))
		reply, err := second.VerifyUsageChallenge(t.Context(), secondInference, nil, failures)
		require.ErrorContains(t, err, "usage challenge store belongs to another participant")
		require.Nil(t, reply)
		stored, err := fixture.store.LoadUsageChallengeVote(t.Context(), usageTestEscrow, secondInference)
		require.NoError(t, err)
		require.Nil(t, stored)
	})
}
