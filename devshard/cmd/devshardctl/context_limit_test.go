package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGateway_PreStream400ContextError_FollowsSpeculativeProxy(t *testing.T) {
	inf := &inflight{
		errorSource:  "upstream",
		errorMessage: "This model's maximum context length is 131072 tokens. However, you requested 200000 tokens.",
		model:        "missing-model",
	}
	require.False(t, (&Redundancy{}).signedContextLength(inf))
	require.True(t, isTrustedDeterministicRejection(inf))
}

func TestGateway_PreStream400HostFault_StillEscalates(t *testing.T) {
	inf := &inflight{
		errorSource:  "upstream",
		errorCode:    "400",
		errorMessage: toolChoiceUnsupportedMessage,
	}
	require.False(t, isTrustedDeterministicRejection(inf))
	require.False(t, (&Redundancy{}).signedContextLength(inf))
}
