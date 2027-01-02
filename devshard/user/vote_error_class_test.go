package user

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/transport"
)

// Test flow:
// 1. Feed the error shapes production returns to `classifyVoteError`.
// 2. Require each to name its own class.
func TestClassifyVoteError_NamesWhatTheVerifierAnsweredWith(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		err   error
		class string
	}{
		{
			name:  "host build does not serve the escrow's protocol version",
			err:   &transport.UpstreamStatusError{Path: "/sessions/1/verify-timeout", StatusCode: http.StatusNotFound, Body: `version "v3" not found`},
			class: VoteErrorVersionUnsupported,
		},
		{
			name:  "escrow already bound to a different binary tag",
			err:   &transport.UpstreamStatusError{Path: "/sessions/1/verify-timeout", StatusCode: http.StatusConflict, Body: "session version conflict: stored v3, host v4"},
			class: VoteErrorVersionUnsupported,
		},
		{
			name:  "verifier no longer holds the escrow",
			err:   &transport.UpstreamStatusError{StatusCode: http.StatusInternalServerError, Body: "escrow not found"},
			class: VoteErrorEscrowMissing,
		},
		{
			name:  "verifier never saw the inference confirmed",
			err:   &transport.UpstreamStatusError{StatusCode: http.StatusInternalServerError, Body: `{"message":"inference 508: expected started, got 0"}`},
			class: VoteErrorInferenceMissing,
		},
		{
			name:  "nothing came back at all",
			err:   errors.New("dial tcp: connection refused"),
			class: VoteErrorUnreachable,
		},
		{
			name:  "queue wait never got a slot",
			err:   fmt.Errorf("%w: %w", errVerifierQueueExpired, context.DeadlineExceeded),
			class: VoteErrorQueueExpired,
		},
		{
			name:  "sent VerifyTimeout then hit the RPC deadline",
			err:   context.DeadlineExceeded,
			class: VoteErrorRPCTimeout,
		},
		{
			name:  "RPC deadline wrapped after send",
			err:   fmt.Errorf("verify-timeout: %w", context.DeadlineExceeded),
			class: VoteErrorRPCTimeout,
		},
		{
			name:  "abandoned before the RPC left the gateway",
			err:   fmt.Errorf("%w: %w", errVoteNotSent, context.DeadlineExceeded),
			class: VoteErrorUnreachable,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.class, classifyVoteError(testCase.err))
		})
	}
}

// Test flow:
// 1. Wrap the deadline error three ways: queue expiry, vote never sent, and bare.
// 2. Require classifyVoteError to tell the three apart.
func TestClassifyVoteError_QueueExpired(t *testing.T) {
	require.Equal(t, VoteErrorQueueExpired,
		classifyVoteError(fmt.Errorf("%w: %w", errVerifierQueueExpired, context.DeadlineExceeded)))
	require.Equal(t, VoteErrorUnreachable,
		classifyVoteError(fmt.Errorf("%w: %w", errVoteNotSent, context.DeadlineExceeded)))
	require.Equal(t, VoteErrorRPCTimeout, classifyVoteError(context.DeadlineExceeded))
}

func TestClassifyVoteError_LooksThroughWrapping(t *testing.T) {
	wrapped := fmt.Errorf("collect timeout votes: %w",
		&transport.UpstreamStatusError{StatusCode: http.StatusNotFound, Body: `version "v3" not found`})

	require.Equal(t, VoteErrorVersionUnsupported, classifyVoteError(wrapped))
}

// Test flow:
// 1. Count failures of several classes.
// 2. Require the most frequent to stand for the round.
func TestDominantVoteError_ReportsTheClassThatFailedMost(t *testing.T) {
	require.Equal(t, VoteErrorVersionUnsupported, dominantVoteError(map[string]int{
		VoteErrorVersionUnsupported: 5,
		VoteErrorUnreachable:        2,
	}))
	require.Empty(t, dominantVoteError(map[string]int{}), "a round with no errors names none")
}

// Test flow:
// 1. Tie three classes at the same count.
// 2. Require the same reason on every run despite map order, and the alphabetically first class.
func TestDominantVoteError_BreaksTiesTheSameWayEveryTime(t *testing.T) {
	tied := map[string]int{VoteErrorVersionUnsupported: 3, VoteErrorUnreachable: 3, VoteErrorEscrowMissing: 3}

	first := dominantVoteError(tied)
	for i := 0; i < 50; i++ {
		require.Equal(t, first, dominantVoteError(tied))
	}
	require.Equal(t, VoteErrorEscrowMissing, first, "alphabetical, so the choice is readable")
}
