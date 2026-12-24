package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/transport"
	"devshard/user"
)

// Test flow:
//  1. Dispatch a receipted answer through its terminator and supply a separate readable tail on transport failure.
//  2. Run the attempt with the production SSE classifier and inspect the facts passed to the binder.
//  3. Assert the bound cannot silently include text outside the completed response.
func TestAttemptExcludesTheInterruptedTailAfterTheTerminator(t *testing.T) {
	t.Parallel()
	const (
		answer     = `data: {"choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n"
		terminator = "data: [DONE]\n\n"
		tail       = `data: {"choices":[{"index":0,"delta":{"content":"last"}}]}`
	)
	reply := &servedStreamResponse{transportTail: tail}
	dispatch := &fakeDispatcher{receipt: true, chunks: []string{answer, terminator}, response: reply, err: transport.ErrSSEStreamTruncated}
	fixture := newAttemptFixture(dispatch, &fakeClassifier{})
	fixture.spec.Classifier = newTestClassifier(false, nil)

	runAttempt(t.Context(), fixture.spec)

	require.Equal(t, answer+terminator, fixture.sink.String())
	require.Equal(t, user.UsageChallengeEligible, reply.decision)
	require.True(t, reply.facts.Text.Measured)
	require.False(t, reply.facts.Text.Unmeasured)
	require.Equal(t, uint64(len("hi")), reply.facts.Text.Bytes)
}
