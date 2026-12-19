package engine

import (
	"context"
	"strings"
	"testing"
)

// Test flow:
//  1. A host sends one empty-delta event whose finish reason is a megabyte of the same letter, then [DONE].
//  2. Run the attempt with the real classifier.
//  3. Assert the stored finish reason is at most 64 bytes.
func TestRunAttemptCapsAHugeFinishReason(t *testing.T) {
	t.Parallel()
	reason := strings.Repeat("a", 1<<20)
	chunk := `data: {"choices":[{"delta":{},"finish_reason":"` + reason + `"}]}` + "\n\n"
	fixture := newAttemptFixture(
		&fakeDispatcher{receipt: true, chunks: []string{chunk, "data: [DONE]\n\n"}, response: fakeResponse{confirmed: true}},
		&fakeClassifier{},
	)
	fixture.spec.Classifier = newTestClassifier(false, nil)

	runAttempt(context.Background(), fixture.spec)
	done := doneEvent(t, fixture.drain())

	if got := len(done.Outcome.FinishReason); got > maxLoggedFinishReason {
		t.Fatalf("FinishReason length = %d, want <= %d", got, maxLoggedFinishReason)
	}
	if done.Outcome.FinishReason != strings.Repeat("a", maxLoggedFinishReason) {
		t.Fatalf("FinishReason = %q, want %d letters", done.Outcome.FinishReason, maxLoggedFinishReason)
	}
}
