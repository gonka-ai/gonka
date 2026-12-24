package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/user"
)

type projectionClient struct {
	recordingClient
	asked bool
}

func (c *projectionClient) BindFoldedReply(string, func([]byte)) bool {
	c.asked = true
	return false
}

// Test flow:
//  1. Suppress the attempt that offers a message alongside a different delta.
//  2. Check that the client gets no bytes and the attempt never asks for the winner's fold.
//  3. Check that the bound bytes count the message the stream would emit.
func TestSuppressedAttemptMeasuresItsOwnStream(t *testing.T) {
	t.Parallel()
	const chunk = `data: {"choices":[{"index":0,"message":{"content":"hello"},"delta":{"content":"x"}}]}` + "\n\n"
	desk := newCrownDesk(t, streamSuppressed)
	client := &projectionClient{}
	reply := &servedStreamResponse{}
	dispatch := &fakeDispatcher{receipt: true, chunks: []string{chunk}, response: reply}
	fixture := newAttemptFixture(dispatch, &fakeClassifier{})
	writer := newWinnerWriter(fixture.spec.Nonce.Nonce(), clientStream{client: client}, desk.requests, nil, testPrefix())
	sink := &attemptSink{winner: writer}
	fixture.spec.Sink = sink
	fixture.spec.Classifier = contentGate{streamClassifier: newTestClassifier(false, nil), sink: sink}
	runAttempt(t.Context(), fixture.spec)
	require.Equal(t, 1, reply.bindings)
	require.Equal(t, user.UsageChallengeEligible, reply.decision)
	require.Empty(t, client.forwarded())
	require.False(t, client.asked)
	require.Equal(t, ServedText{Measured: true, Bytes: 5}, reply.facts.Text)
}
