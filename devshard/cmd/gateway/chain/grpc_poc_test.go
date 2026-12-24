package chain

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	commonchain "common/chain"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type pocQueryConnection struct {
	grpc.ClientConnInterface
	records []*inferencetypes.OpenPoCChallenge
	failure error
	gate    chan struct{}
	calls   int
}

func (connection *pocQueryConnection) Invoke(ctx context.Context, _ string, _ any, reply any, _ ...grpc.CallOption) error {
	connection.calls++
	if connection.gate != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-connection.gate:
		}
	}
	reply.(*inferencetypes.QueryOpenPoCChallengesResponse).Challenges = connection.records
	return connection.failure
}

// Test flow:
//  1. Supply empty, inactive, foreign, matching, oversized and failed challenge replies through the generated client.
//  2. Check that only a generating challenge for the requested participant counts and errors propagate.
func TestParticipantUnderPoCChallengeFiltersGeneratingTargets(t *testing.T) {
	t.Parallel()
	const participant = "executor"
	inactive := &inferencetypes.OpenPoCChallenge{Challenge: &inferencetypes.PoCChallenge{Target: participant}}
	foreign := &inferencetypes.OpenPoCChallenge{Generating: true, Challenge: &inferencetypes.PoCChallenge{Target: "other"}}
	match := &inferencetypes.OpenPoCChallenge{Generating: true, Challenge: inactive.Challenge}
	for _, testCase := range []struct {
		name       string
		records    []*inferencetypes.OpenPoCChallenge
		failure    error
		wantActive bool
		wantError  bool
	}{
		{name: "empty"},
		{name: "inactive", records: []*inferencetypes.OpenPoCChallenge{inactive}},
		{name: "foreign", records: []*inferencetypes.OpenPoCChallenge{foreign}},
		{name: "later target", records: []*inferencetypes.OpenPoCChallenge{foreign, inactive, match}, wantActive: true},
		{name: "failed", failure: errors.New("unavailable"), wantError: true},
		{name: "oversized", records: make([]*inferencetypes.OpenPoCChallenge, maxPoCRecords+1), wantError: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			connection := &pocQueryConnection{records: testCase.records, failure: testCase.failure}
			reader := NewGRPCChain(commonchain.NewFromConn(connection), "test")
			active, err := reader.ParticipantUnderPoCChallenge(t.Context(), participant)
			require.Equal(t, testCase.wantError, err != nil)
			require.Equal(t, testCase.wantActive, active)
		})
	}
}

// Test flow:
//  1. Block a challenge query and start a concurrent participant check.
//  2. Release the reply and require both readers to share one query.
func TestConcurrentPoCChecksUseOneChainRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		connection := &pocQueryConnection{gate: make(chan struct{})}
		reader := NewGRPCChain(commonchain.NewFromConn(connection), "test")
		const callers = 2
		results := make(chan error, callers)
		for range callers {
			go func() {
				_, err := reader.ParticipantUnderPoCChallenge(t.Context(), "executor")
				results <- err
			}()
		}
		synctest.Wait()
		close(connection.gate)
		for range callers {
			require.NoError(t, <-results)
		}
		require.Equal(t, 1, connection.calls)
	})
}
