package user

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/transport"
	"devshard/types"
)

type failFirstVerifier struct {
	inner TimeoutVerifier
	err   error
	calls atomic.Int32
}

func (v *failFirstVerifier) VerifyTimeout(ctx context.Context, inferenceID uint64, reason types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	if v.calls.Add(1) == 1 {
		return false, nil, 0, nil, "", v.err
	}
	return v.inner.VerifyTimeout(ctx, inferenceID, reason, payload, diffs, artifacts)
}

func (v *failFirstVerifier) VerifyErrorMiss(ctx context.Context, inferenceID uint64, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return v.inner.VerifyErrorMiss(ctx, inferenceID, diffs, artifacts)
}

// Test flow:
// 1. Fail a vote on a stale connection.
// 2. Require one retry, so the round keeps its weight.
func TestAVoteThePeerNeverAnsweredIsAskedAgain(t *testing.T) {
	fixture := newTimeoutVoteFixture(t)
	verifier := &failFirstVerifier{
		inner: &slotClaimingVerifier{signer: fixture.signers[0], claimedSlot: 0, escrowID: "escrow-1"},
		err:   fmt.Errorf("write tcp: %w", net.ErrClosed),
	}

	votes := fixture.collect(t, map[int]TimeoutVerifier{0: verifier})

	require.EqualValues(t, 2, verifier.calls.Load(), "the stale connection must be retried exactly once")
	require.Len(t, votes, 1, "the retry's vote must be counted")
}

// Test flow:
// 1. Have the peer reject a vote with a status error, not a verdict.
// 2. Require no retry and no vote counted.
func TestAnAnsweredVoteIsNotAskedAgain(t *testing.T) {
	fixture := newTimeoutVoteFixture(t)
	verifier := &failFirstVerifier{
		inner: &slotClaimingVerifier{signer: fixture.signers[0], claimedSlot: 0, escrowID: "escrow-1"},
		err:   &transport.UpstreamStatusError{StatusCode: http.StatusInternalServerError, Body: "expected started, got 2"},
	}

	votes := fixture.collect(t, map[int]TimeoutVerifier{0: verifier})

	require.EqualValues(t, 1, verifier.calls.Load(), "a verdict from the peer must not be retried")
	require.Empty(t, votes)
}
