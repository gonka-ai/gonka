package sseclass

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContextLengthMessage_UsesBothPhrases(t *testing.T) {
	require.True(t, ContextLengthMessage("This model's maximum context length is 131072 tokens."))
	require.True(t, ContextLengthMessage("Context length exceeded."))
	require.False(t, ContextLengthMessage("boom"))
	require.False(t, ContextLengthMessage("maximum context length"))
}

func TestScan_ContextLengthIsSeparateFromOtherErrors(t *testing.T) {
	long := Scan([]byte("data: {\"error\":{\"message\":\"This model's maximum context length is 131072 tokens.\"}}\n\n"))
	require.Equal(t, Terminal, long.Kind)
	require.True(t, long.Failed)
	require.True(t, long.ContextLength)

	short := Scan([]byte("data: {\"error\":{\"code\":400,\"message\":\"context length exceeded\",\"type\":\"BadRequestError\"}}\n\n"))
	require.Equal(t, Terminal, short.Kind)
	require.True(t, short.Failed)
	require.True(t, short.ContextLength)

	other := Scan([]byte("data: {\"error\":{\"message\":\"boom\",\"type\":\"server_error\"}}\n\n"))
	require.Equal(t, Terminal, other.Kind)
	require.True(t, other.Failed)
	require.False(t, other.ContextLength)
}
