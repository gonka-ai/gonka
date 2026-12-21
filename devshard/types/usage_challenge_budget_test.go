package types

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// Test flow:
//  1. Fill the individual vote's failure list and encode a group vote with one additional failure.
//  2. Present both alternatives in the same encoded transaction to each preflight check.
//  3. Require both checks to make the same list budget decision.
func TestUsageChallengeFailureBudgetsAgree(t *testing.T) {
	t.Parallel()

	individual, err := proto.Marshal(&DevshardTx{Tx: &DevshardTx_UsageChallengeVote{
		UsageChallengeVote: &MsgUsageChallengeVote{RpcFailures: make([]*UsageChallengeRPCFailure, MaxGroupSize)},
	}})
	require.NoError(t, err)
	group, err := proto.Marshal(&DevshardTx{Tx: &DevshardTx_UsageChallengeVotes{
		UsageChallengeVotes: &MsgUsageChallengeVotes{RpcFailures: []*UsageChallengeRPCFailure{{}}},
	}})
	require.NoError(t, err)

	combined := append(individual, group...)
	var count TxCount
	countError := count.AddTx(combined)
	framingError := CheckDevshardTx(combined)
	for _, checkError := range []error{countError, framingError} {
		if checkError != nil {
			require.ErrorIs(t, checkError, ErrDecodeLimit)
		}
	}
	require.ErrorIs(t, countError, ErrDecodeLimit)
	require.Equal(t, errors.Is(framingError, ErrDecodeLimit), errors.Is(countError, ErrDecodeLimit))
}
