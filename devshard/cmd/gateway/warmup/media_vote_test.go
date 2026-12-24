package warmup

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/user"
)

type promptPoster struct {
	due    time.Time
	finish chan struct{}
	posts  int
}

func (p *promptPoster) VoteDeadline(uint64, time.Time) time.Time { return p.due }

func (p *promptPoster) Voteable(uint64) bool { return true }

func (p *promptPoster) WithoutPrompt([]uint64) (engine.TimeoutPoster, bool) { return nil, false }

func (p *promptPoster) SettleTimeout(ctx context.Context, step engine.TimeoutStep) (engine.TimeoutVote, error) {
	if p.due.After(time.Now()) {
		return engine.TimeoutVote{Deferred: true}, nil
	}
	if step.Pace != nil {
		if err := step.Pace(ctx); err != nil {
			return engine.TimeoutVote{}, err
		}
	}
	p.posts++
	<-p.finish
	return engine.TimeoutVote{Kind: engine.TimeoutKindRefused}, nil
}

func (p *promptPoster) settleThrough(ctx context.Context, voter Voter, prompt string) (voted <-chan struct{}) {
	done := make(chan struct{})
	voter.Posters = func(string, any) (engine.TimeoutPoster, bool) { return p, true }
	go func() {
		defer close(done)
		voter.Settle(ctx, "escrow-1", "model-a", user.InferenceParams{Prompt: []byte(prompt)}, 7, false)
	}()
	return done
}

func roomIsFree(votes *engine.MediaVotes) bool {
	brief, end := context.WithTimeout(context.Background(), time.Millisecond)
	defer end()
	release, err := votes.Acquire(brief, int(engine.MediaVoteRoom))
	release()
	return err == nil
}

const (
	picturePrompt = `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`
	audioPrompt   = `{"messages":[{"role":"user","content":[{"input_audio":{"data":"AAAA","format":"wav"},"type":"input_audio"}]}]}`
	textPrompt    = `{"messages":[{"role":"user","content":"what does \"image_url\":{\"url\":\"data:image/png;base64,AAAA\"} mean"}]}`
)

// Test flow:
//  1. Fill the room for media votes and settle a probe with a picture, or with audio, and a probe with text, both due.
//  2. Assert the text vote posts and the picture's vote waits.
//  3. Free the room and assert the picture's vote posts holding it, and gives it back when it ends.
func TestAProbeWithAFileVotesInsideTheRoomForMedia(t *testing.T) {
	for name, prompt := range map[string]string{"picture": picturePrompt, "audio": audioPrompt} {
		t.Run(name, func(t *testing.T) { synctest.Test(t, func(t *testing.T) { probeVotesInsideTheRoom(t, prompt) }) })
	}
}

func probeVotesInsideTheRoom(t *testing.T, filePrompt string) {
	t.Helper()
	votes := engine.NewMediaVotes()
	release, err := votes.Acquire(t.Context(), int(engine.MediaVoteRoom))
	if err != nil {
		t.Fatal(err)
	}
	picture, text := &promptPoster{finish: make(chan struct{})}, &promptPoster{finish: make(chan struct{})}
	pictureVoted := picture.settleThrough(t.Context(), Voter{MediaVotes: votes}, filePrompt)
	textVoted := text.settleThrough(t.Context(), Voter{MediaVotes: votes}, textPrompt)
	synctest.Wait()
	if picture.posts != 0 || text.posts != 1 {
		t.Fatalf("posts with a full room: picture %d, text %d, want 0 and 1", picture.posts, text.posts)
	}
	close(text.finish)
	<-textVoted

	release()
	synctest.Wait()
	if picture.posts != 1 || roomIsFree(votes) {
		t.Fatalf("picture posts = %d, room free = %t, want one post that holds room", picture.posts, roomIsFree(votes))
	}
	close(picture.finish)
	<-pictureVoted
	if !roomIsFree(votes) {
		t.Fatal("the vote ended and kept its room")
	}
}

// Test flow:
//  1. Settle a probe with a picture whose vote is due in a minute.
//  2. Assert the room is free while the vote waits, and the vote posts once it is due.
func TestAWaitingProbeVoteHoldsNoRoomForMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		votes := engine.NewMediaVotes()
		poster := &promptPoster{due: time.Now().Add(time.Minute), finish: make(chan struct{})}
		close(poster.finish)
		voted := poster.settleThrough(t.Context(), Voter{MediaVotes: votes}, picturePrompt)
		synctest.Wait()
		if poster.posts != 0 || !roomIsFree(votes) {
			t.Fatalf("posts = %d, room free = %t before the vote is due, want 0 and true", poster.posts, roomIsFree(votes))
		}

		<-voted
		if poster.posts != 1 {
			t.Fatalf("posts = %d once due, want 1", poster.posts)
		}
	})
}

// Test flow:
//  1. Settle a probe with a picture whose vote is due and whose pacer makes it wait.
//  2. Assert the room is free while the vote waits for its pace, and the vote posts once the pacer lets it go.
func TestAPacedProbeVoteHoldsNoRoomForMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		votes, paced := engine.NewMediaVotes(), make(chan struct{})
		pacer := NewVotePacer(time.Now, func(context.Context, time.Duration) error {
			<-paced
			return nil
		})
		poster := &promptPoster{finish: make(chan struct{})}
		close(poster.finish)
		voted := poster.settleThrough(t.Context(), Voter{MediaVotes: votes, Pace: pacer}, picturePrompt)
		synctest.Wait()
		if poster.posts != 0 || !roomIsFree(votes) {
			t.Errorf("posts = %d, room free = %t while the vote is paced, want 0 and true", poster.posts, roomIsFree(votes))
		}

		close(paced)
		<-voted
		if poster.posts != 1 {
			t.Fatalf("posts = %d once the pacer let go, want 1", poster.posts)
		}
	})
}
