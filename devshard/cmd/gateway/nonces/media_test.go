package nonces

import (
	"testing"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/modalities"
)

// Test flow:
//  1. Record a won race of two hosts over a request with two images, a video and three audio clips, a lost race over the same request, and a won race over text.
//  2. Assert the ledger counts the request's media once, on the winner's slot, with the pixels and the token estimate of its images.
func TestOnlyTheHostWhoseAnswerWonIsCountedForTheRequestsMedia(t *testing.T) {
	t.Parallel()
	ledger := newOpenedLedger(t, newLiveEscrow(t, 3))
	request := modalities.Usage{Images: 2, Pixels: 1_000_000, ImageTokens: 1_276, ImageAreaTokens: 1_272, Videos: 1, VideoTokens: 4_000, AudioClips: 3, AudioTokens: 6_000}
	race := func(succeeded bool, winner uint64, media modalities.Usage, nonces ...uint64) {
		outcome := engine.RaceOutcome{RequestID: "request-1", EscrowID: tokenEscrowID, Media: media, Succeeded: succeeded, WinnerNonce: winner}
		for _, nonce := range nonces {
			outcome.Attempts = append(outcome.Attempts, engine.AttemptOutcome{Nonce: nonce, Terminal: engine.TerminalLost})
		}
		ledger.RecordRace(outcome)
	}

	race(true, 2, request, 1, 2)
	race(false, 0, request, 3)
	race(true, 4, modalities.Usage{}, 4)

	want := accounting.MediaTotals{ImageRequests: 1, Images: 2, ImagePixels: 1_000_000, ImageTokens: 1_276, VideoRequests: 1, Videos: 1, AudioRequests: 1, AudioClips: 3}
	counted := 0
	for _, record := range ledger.service.Book.Query(accounting.QueryFilter{}) {
		if record.Media == (accounting.MediaTotals{}) {
			continue
		}
		counted++
		if record.Media != want {
			t.Errorf("media = %+v, want %+v", record.Media, want)
		}
	}
	if counted != 1 {
		t.Fatalf("participants with media = %d, want the winner alone", counted)
	}
}
