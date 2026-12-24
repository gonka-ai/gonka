package engine

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type heldFinishResponse struct {
	fakeResponse
	releases  *atomic.Int32
	disproves bool
}

func (r heldFinishResponse) ReleaseFinish() { r.releases.Add(1) }

func (r heldFinishResponse) FinishDisproves([]byte) bool { return r.disproves }

type provingClassifier struct {
	*fakeClassifier
}

func (c provingClassifier) missProof() (MissProof, bool) {
	return MissProof{ResponsePayload: []byte(`{"events":["data: err"]}`), Complete: true}, true
}

func (c provingClassifier) releaseMissProof() {}

func runHeldFinishAttempt(t *testing.T, facts chunkFacts) (AttemptOutcome, *atomic.Int32) {
	t.Helper()
	return runHeldFinishAttemptOver(t, facts, false, false)
}

func runHeldFinishAttemptOver(t *testing.T, facts chunkFacts, carriesMedia, finishDisproves bool) (AttemptOutcome, *atomic.Int32) {
	t.Helper()
	releases := &atomic.Int32{}
	dispatch := &fakeDispatcher{receipt: true, chunks: []string{"data: chunk\n\n"}, response: heldFinishResponse{fakeResponse: fakeResponse{confirmed: true}, releases: releases, disproves: finishDisproves}}
	fixture := newAttemptFixture(dispatch, &fakeClassifier{perChunk: []chunkFacts{facts}})
	fixture.spec.Classifier = provingClassifier{fakeClassifier: fixture.classifier}
	fixture.spec.CarriesMedia = carriesMedia

	runAttempt(context.Background(), fixture.spec)

	return *doneEvent(t, fixture.drain()).Outcome, releases
}

// Test flow:
//  1. Run an attempt via `runHeldFinishAttempt` with an error chunk the classifier proves as a miss.
//  2. Assert the outcome claims a miss.
//  3. Assert its Finish has not been released yet.
func TestAnAttemptWithAMissToClaimKeepsItsFinishHeld(t *testing.T) {
	outcome, releases := runHeldFinishAttempt(t, chunkFacts{Error: true, ErrorSource: "sse", ErrorCode: "500", ErrorType: "server_error", ErrorMessage: "boom"})

	require.True(t, outcome.claimsMiss(), "the fixture must end in an error the attempt can prove")
	require.Zero(t, releases.Load(), "the Finish the miss is claimed against must stay out of every diff until the claim is posted")
}

// Test flow:
//  1. Run an attempt via `runHeldFinishAttempt` with a content chunk.
//  2. Assert the outcome does not claim a miss.
//  3. Assert its Finish was released exactly once.
func TestAnAttemptWithNoMissToClaimReleasesItsFinish(t *testing.T) {
	outcome, releases := runHeldFinishAttempt(t, contentFacts("content"))

	require.False(t, outcome.claimsMiss())
	require.Equal(t, int32(1), releases.Load(), "an answered attempt's Finish must reach the next diff")
}

// Test flow:
//  1. Answer a request with an image, and one of text alone, with a 400 about the request itself: a picture the host cannot open, an image past the host's encoder cache.
//  2. Answer the image request with a server failure too.
//  3. Repeat the server failure over an image and over text with a Finish that disproves the claim.
//  4. Assert the image request's 400 and its disproved failure claim no miss and give their Finish back, and every other answer is still claimed.
func TestAHostIsNotChargedForAPictureItCannotOpen(t *testing.T) {
	const (
		noReleases = int32(0)
		oneRelease = int32(1)
	)
	rejection := func(message string) chunkFacts {
		return chunkFacts{
			Error: true, ErrorSource: "sse", ErrorCode: "400", ErrorType: "BadRequestError", ErrorMessage: message,
			ErrorPayload: `{"error":{"code":400,"message":"` + message + `","type":"BadRequestError"}}`,
		}
	}
	failure := chunkFacts{Error: true, ErrorSource: "sse", ErrorCode: "500", ErrorType: "InternalServerError", ErrorMessage: "boom", ErrorPayload: `{"error":{"code":500,"message":"boom","type":"InternalServerError"}}`}
	for name, testCase := range map[string]struct {
		facts           chunkFacts
		carriesMedia    bool
		finishDisproves bool
		releases        int32
	}{
		"an unreadable picture":              {rejection(vllmBrokenImageMessage), true, false, oneRelease},
		"a picture past the encoder":         {rejection(vllmOversizedImageMessage), true, false, oneRelease},
		"a failure over a picture":           {failure, true, false, noReleases},
		"a disproved failure over a picture": {failure, true, true, oneRelease},
		"a disproved failure over text":      {failure, false, true, noReleases},
		"a 400 over text":                    {rejection("bad request"), false, false, noReleases},
	} {
		outcome, releases := runHeldFinishAttemptOver(t, testCase.facts, testCase.carriesMedia, testCase.finishDisproves)
		require.Equal(t, testCase.releases == noReleases, outcome.claimsMiss(), name)
		require.Equal(t, testCase.releases, releases.Load(), name)
	}
}

type releaseWatchingPoster struct {
	failingPoster
	released          *atomic.Int32
	releasedAtPosting atomic.Int32
}

func (p *releaseWatchingPoster) SettleTimeout(ctx context.Context, step TimeoutStep) (TimeoutVote, error) {
	p.releasedAtPosting.Store(p.released.Load())
	return p.failingPoster.SettleTimeout(ctx, step)
}

// Test flow:
//  1. Build a `releaseWatchingPoster` wrapping a `failingPoster`, admit a registration, and prepare an unsettled attempt whose `MissProof` releases a counter on `releaseFinish`.
//  2. Settle the race and fire the timeout so the poster posts the timeout vote.
//  3. Await the post and the registration's release.
//  4. Assert the Finish was still held while the claim was being posted, and released exactly once after.
func TestSettlingARaceReleasesTheFinishItsMissWasClaimedAgainstOnlyAfterTheClaim(t *testing.T) {
	released := &atomic.Int32{}
	poster := &releaseWatchingPoster{released: released}
	races, harness := retryEngine(t, poster)
	registration := races.admit()
	attempt := unsettledAttempt()
	attempt.Terminal = TerminalErrorStream
	attempt.MissProof = &MissProof{ResponsePayload: []byte(`{}`), releaseFinish: func() { released.Add(1) }}

	races.settle(race(attempt), nil, registration)
	harness.fire(0)
	awaitPosts(t, &poster.failingPoster, 1)
	awaitReleased(t, registration)

	require.Zero(t, poster.releasedAtPosting.Load(), "the claim must be posted while its Finish is still held")
	require.Equal(t, int32(1), released.Load(), "the held Finish is let go once its claim was posted")
}
