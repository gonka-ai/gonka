package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/modalities"
)

const (
	largestBody          = filters.MaxBodyBytes
	largestBodiesThatFit = int(MediaVoteRoom) / largestBody
	mediaRaces           = 10
)

type promptPoster struct {
	due    time.Time
	finish chan struct{}

	mu         sync.Mutex
	started    bool
	failures   int
	posting    int
	mostAtOnce int
	posted     int
	asked      int
}

func newPromptPoster() *promptPoster { return &promptPoster{finish: make(chan struct{})} }

func (p *promptPoster) VoteDeadline(uint64, time.Time) time.Time { return p.due }

func (p *promptPoster) Voteable(uint64) bool { return true }

func (p *promptPoster) WithoutPrompt([]uint64) (TimeoutPoster, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked++
	return p, p.started
}

func (p *promptPoster) SettleTimeout(context.Context, TimeoutStep) (TimeoutVote, error) {
	p.mu.Lock()
	p.posting++
	p.mostAtOnce = max(p.mostAtOnce, p.posting)
	p.mu.Unlock()
	<-p.finish
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posting--
	if p.failures > 0 {
		p.failures--
		return TimeoutVote{Unjudged: true}, errors.New("no verifier answered")
	}
	p.posted++
	return TimeoutVote{Kind: TimeoutKindRefused}, nil
}

func (p *promptPoster) counts() (posting, mostAtOnce, posted, asked int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.posting, p.mostAtOnce, p.posted, p.asked
}

func votingEngine(t *testing.T, places int64) *Engine {
	t.Helper()
	deps := completeEngineDeps(t)
	settings := engineSettings(EscalationPolicy{}, config.Modes{})
	settings.Engine.MaxConcurrentTimeoutVotes = places
	deps.Config = config.NewHolder(settings)
	races, err := NewEngine(deps)
	require.NoError(t, err)
	return races
}

func (e *Engine) settleThrough(poster TimeoutPoster, mediaBytes int) *raceRegistration {
	registration := e.admit()
	registration.mediaBytes = mediaBytes
	e.deps.Timeouts = func(string, any) (TimeoutPoster, bool) { return poster, true }
	e.settle(race(unsettledAttempt()), nil, registration)
	return registration
}

// Test flow:
//  1. Settle ten races with the largest media body at once; the first two posts fail and are retried.
//  2. Finish the posts one at a time until none is left, stepping over the retry delay when only retries remain.
//  3. Assert the votes posting at once reached the room and never passed it, all ten were posted, and nothing is owed.
func TestMediaVotesPostWithinTheirRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		races, poster := votingEngine(t, 64), newPromptPoster()
		poster.failures = 2
		for range mediaRaces {
			races.settleThrough(poster, largestBody)
		}
		synctest.Wait()
		require.Equal(t, int64(mediaRaces), races.OwedTimeoutVotes())
		for range mediaRaces + 2 {
			if posting, _, _, _ := poster.counts(); posting == 0 {
				time.Sleep(refusedVoteFirstRetryDelay)
			}
			poster.finish <- struct{}{}
			synctest.Wait()
		}

		posting, mostAtOnce, posted, _ := poster.counts()
		require.Zero(t, posting)
		require.Equal(t, largestBodiesThatFit, mostAtOnce)
		require.Equal(t, mediaRaces, posted)
		require.Zero(t, races.OwedTimeoutVotes())
	})
}

// Test flow:
//  1. Settle a media race whose first post fails, and fill the room before its retry falls due.
//  2. Assert the retry does not post while the room is full, and posts once the room is free.
func TestARetryOfAMediaVoteWaitsForTheRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		races, poster := votingEngine(t, 64), newPromptPoster()
		poster.failures = 1
		races.settleThrough(poster, largestBody)
		poster.finish <- struct{}{}
		synctest.Wait()
		releaseRoom, err := races.deps.MediaVotes.Acquire(t.Context(), int(MediaVoteRoom))
		require.NoError(t, err)

		time.Sleep(refusedVoteFirstRetryDelay)
		synctest.Wait()
		postingWhileFull, _, _, _ := poster.counts()
		releaseRoom()
		close(poster.finish)
		synctest.Wait()

		_, _, posted, _ := poster.counts()
		require.Zero(t, postingWhileFull)
		require.Equal(t, 1, posted)
		require.Zero(t, races.OwedTimeoutVotes())
	})
}

// Test flow:
//  1. Give the engine two posting places and settle ten media races, so media fills its own places and its room.
//  2. Settle a text race, a media race whose nonce was started and a media race whose vote is not due yet.
//  3. Assert the text vote and the execution vote post at once, and the waiting vote asks again about its prompt.
func TestFullMediaVotesHoldNoOtherVote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		races, media := votingEngine(t, 2), newPromptPoster()
		for range mediaRaces {
			races.settleThrough(media, largestBody)
		}
		text, executed, waiting := newPromptPoster(), newPromptPoster(), newPromptPoster()
		executed.started = true
		waiting.due = time.Now().Add(time.Hour)

		races.settleThrough(text, 0)
		races.settleThrough(executed, largestBody)
		synctest.Wait()
		textPosting, _, _, _ := text.counts()
		executedPosting, _, _, _ := executed.counts()
		require.Equal(t, 1, textPosting, "text votes posting")
		require.Equal(t, 1, executedPosting, "execution votes posting")
		close(text.finish)
		close(executed.finish)

		races.settleThrough(waiting, largestBody)
		_, _, _, askedBefore := waiting.counts()
		time.Sleep(PromptRecheckDelay)
		synctest.Wait()
		_, _, _, askedAfter := waiting.counts()
		require.Greater(t, askedAfter, askedBefore, "a recheck waits for no media vote")

		waiting.mu.Lock()
		waiting.started = true
		waiting.mu.Unlock()
		close(waiting.finish)
		close(media.finish)
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Zero(t, races.OwedTimeoutVotes())
	})
}

// Test flow:
//  1. Fill the room for media, give the engine one posting place, and let a text vote hold that place past the moment a waiting media vote falls due.
//  2. Free the place, so the late recheck runs, and settle another text race.
//  3. Assert the text vote posts and the media vote does not: a late recheck moves its vote to the media queue.
func TestALateRecheckDoesNotPostFromTheOrdinaryQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		races, media, holder, text := votingEngine(t, 1), newPromptPoster(), newPromptPoster(), newPromptPoster()
		releaseRoom, err := races.deps.MediaVotes.Acquire(t.Context(), largestBody*largestBodiesThatFit)
		require.NoError(t, err)
		media.due = time.Now().Add(PromptRecheckDelay + time.Second)
		races.settleThrough(media, largestBody)
		races.settleThrough(holder, 0)
		time.Sleep(2 * PromptRecheckDelay)
		close(holder.finish)
		synctest.Wait()

		races.settleThrough(text, 0)
		synctest.Wait()
		textPosting, _, _, _ := text.counts()
		mediaPosting, _, _, _ := media.counts()
		require.Equal(t, 1, textPosting)
		require.Zero(t, mediaPosting)

		close(text.finish)
		close(media.finish)
		releaseRoom()
		synctest.Wait()
		_, _, posted, _ := media.counts()
		require.Equal(t, 1, posted)
	})
}

// Test flow:
//  1. Settle a media race whose body is larger than the whole room.
//  2. Assert its vote still posts, alone.
func TestABodyLargerThanTheRoomStillPosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		races, poster := votingEngine(t, 0), newPromptPoster()
		close(poster.finish)

		races.settleThrough(poster, 2*int(MediaVoteRoom))
		synctest.Wait()

		_, _, posted, _ := poster.counts()
		require.Equal(t, 1, posted)
	})
}

type roomPoster struct {
	*promptPoster
	room     *MediaVotes
	heldRoom bool
}

func (p *roomPoster) SettleTimeout(ctx context.Context, step TimeoutStep) (TimeoutVote, error) {
	p.heldRoom = !p.room.room.TryAcquire(MediaVoteRoom)
	return p.promptPoster.SettleTimeout(ctx, step)
}

// Test flow:
//  1. Run a race whose request carries an image against a host that never acknowledges it.
//  2. Assert its refusal vote held room for the request's body while it posted.
func TestARaceWithMediaVotesInsideTheRoom(t *testing.T) {
	sim := newSimulator(t, settledPolicy(), 1, qwenModel)
	sim.host(10, 0, "host-0", &hostScript{err: errors.New("connection reset")})
	poster := &roomPoster{promptPoster: newPromptPoster(), room: sim.engine.deps.MediaVotes}
	close(poster.finish)
	sim.engine.deps.Timeouts = func(string, any) (TimeoutPoster, bool) { return poster, true }
	request := sim.profile()
	request.Media, request.InputBytes = modalities.Usage{Images: 1}, largestBody

	_, err := sim.engine.Run(context.Background(), request, sim.client)
	require.Error(t, err)
	sim.settleAll()

	require.True(t, poster.heldRoom)
}
