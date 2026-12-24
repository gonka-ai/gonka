package inference

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"common/chain"
	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/cmd/devshardd/video"
	"devshard/transport"
)

// Test flow:
//  1. Judge a video that was not opened for each way the call to its executor ends.
//  2. Assert a silent executor or a dropped session gives an invalid vote, and a refusal it may give honestly or a cause of our own gives none.
func TestOnlyTheExecutorsFaultBecomesAVoteOnAnUnopenedVideo(t *testing.T) {
	validator := &Validator{phase: new(chain.Phase), voteFalseOnFetchFailure: true}
	notOpened := func(cause error) error { return fmt.Errorf("%w: %w", video.ErrNotOpened, cause) }
	for name, testCase := range map[string]struct {
		cause   error
		isVoted bool
	}{
		"a silent executor":      {transport.ErrPeerPayloadUnanswered, true},
		"a dropped session":      {connect.NewError(connect.CodeUnavailable, errors.New("closed")), true},
		"an error of its own":    {connect.NewError(connect.CodeInternal, errors.New("broke")), true},
		"another random value":   {connect.NewError(connect.CodePermissionDenied, errors.New("other")), false},
		"too old":                {connect.NewError(connect.CodeOutOfRange, errors.New("old")), false},
		"our connection is down": {transport.ErrPeerNotReady, false},
		"a finish not seen yet":  {connect.NewError(connect.CodeFailedPrecondition, errors.New("not finished")), false},
	} {
		t.Run(name, func(t *testing.T) {
			verdict, err := validator.judgeUnopenedVideo(context.Background(), devshardpkg.ValidateRequest{}, notOpened(testCase.cause))

			if testCase.isVoted {
				require.NoError(t, err)
				require.False(t, verdict.Valid)
				require.Equal(t, videoNotOpenedReason, verdict.Reason)
				return
			}
			require.ErrorIs(t, err, devshardpkg.ErrValidationNotComparable)
			require.Nil(t, verdict)
		})
	}
}

type unreadableChain struct{ bridge.MainnetBridge }

func (unreadableChain) GetHostInfo(string) (*bridge.HostInfo, error) {
	return nil, errors.New("our chain node is down")
}

// Test flow:
//  1. Look up the executor of a video while this host's chain query fails.
//  2. Assert it is an error before any call, so it never counts against the executor.
func TestOurOwnChainQueryIsNeverTheExecutorsFault(t *testing.T) {
	validator := &Validator{bridge: unreadableChain{}}

	step, err := validator.askExecutor(devshardpkg.ValidateRequest{})

	require.ErrorContains(t, err, "our chain node is down")
	require.Nil(t, step)
}
