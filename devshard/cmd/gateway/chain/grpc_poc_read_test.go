package chain

import (
	"context"
	"testing"
	"testing/synctest"

	commonchain "common/chain"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type oversizedChallengeConnection struct {
	grpc.ClientConnInterface
	receiveLimit int
}

func (connection *oversizedChallengeConnection) Invoke(_ context.Context, _ string, _, _ any, options ...grpc.CallOption) error {
	for _, option := range options {
		if limit, ok := option.(grpc.MaxRecvMsgSizeCallOption); ok {
			connection.receiveLimit = limit.MaxRecvMsgSize
			return status.Error(codes.ResourceExhausted, "challenge reply exceeds receive limit")
		}
	}
	return nil
}

// Test flow:
//  1. Reject the generated challenge query at the transport's receive boundary.
//  2. Check the four MiB call limit and require the error to survive instead of clearing the participant.
func TestPoCChallengeReadBoundsTheWireReply(t *testing.T) {
	t.Parallel()
	const fourMiB = 4 << 20
	connection := &oversizedChallengeConnection{}
	reader := NewGRPCChain(commonchain.NewFromConn(connection), "test")
	active, err := reader.ParticipantUnderPoCChallenge(t.Context(), "executor")
	require.Equal(t, fourMiB, connection.receiveLimit)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.False(t, active)
}

// Test flow:
//  1. Start a participant query and join it with another participant before releasing the reply.
//  2. Release the reply or cancel one caller and check participant filtering and cancellation.
//  3. Change the records and require the next caller to make a fresh query.
func TestPoCChallengeReadCancellationAndFreshness(t *testing.T) {
	t.Parallel()
	const (
		participant = "executor"
		sharedCalls = 1
		freshCalls  = 2
	)
	for _, testCase := range []struct {
		name         string
		cancelLeader bool
		cancelWaiter bool
	}{
		{name: "join active query"},
		{name: "cancel leader", cancelLeader: true},
		{name: "cancel waiter", cancelWaiter: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				connection := &pocQueryConnection{gate: make(chan struct{}), records: []*inferencetypes.OpenPoCChallenge{
					{Generating: true, Challenge: &inferencetypes.PoCChallenge{Target: participant}},
				}}
				reader := NewGRPCChain(commonchain.NewFromConn(connection), "test")
				leader, cancelLeader := context.WithCancel(t.Context())
				defer cancelLeader()
				waiter, cancelWaiter := context.WithCancel(t.Context())
				defer cancelWaiter()
				var leaderActive, waiterActive bool
				var leaderError, waiterError error
				go func() { leaderActive, leaderError = reader.ParticipantUnderPoCChallenge(leader, participant) }()
				synctest.Wait()
				go func() { waiterActive, waiterError = reader.ParticipantUnderPoCChallenge(waiter, "other") }()
				synctest.Wait()
				if testCase.cancelLeader {
					cancelLeader()
					synctest.Wait()
					require.ErrorIs(t, leaderError, context.Canceled)
					require.False(t, leaderActive)
				} else {
					if testCase.cancelWaiter {
						cancelWaiter()
						synctest.Wait()
						require.ErrorIs(t, waiterError, context.Canceled)
					}
					close(connection.gate)
					synctest.Wait()
					require.NoError(t, leaderError)
					require.True(t, leaderActive)
				}
				if testCase.cancelLeader || testCase.cancelWaiter {
					require.ErrorIs(t, waiterError, context.Canceled)
				} else {
					require.NoError(t, waiterError)
				}
				require.False(t, waiterActive)
				require.Equal(t, sharedCalls, connection.calls)
				connection.records = nil
				connection.gate = nil
				active, err := reader.ParticipantUnderPoCChallenge(t.Context(), participant)
				require.NoError(t, err)
				require.False(t, active)
				require.Equal(t, freshCalls, connection.calls)
			})
		})
	}
}
