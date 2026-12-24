package engine

import (
	"context"
	"slices"

	"golang.org/x/sync/semaphore"

	"devshard/cmd/gateway/filters"
)

// The media bytes of a request without media, and how many bytes of request bodies with media may be in posted refusal votes at once. See ../docs/race.md, "What a posting vote holds".
const (
	NoMediaBytes = 0

	MediaVoteRoom int64 = 3 * filters.MaxBodyBytes
)

// MediaVotes bounds the refusal votes that carry a picture, a video or audio while they post, for every path that posts one.
type MediaVotes struct {
	room *semaphore.Weighted
}

// NewMediaVotes gives an empty room of MediaVoteRoom bytes, for the races and the shadow probes to share.
func NewMediaVotes() *MediaVotes {
	return &MediaVotes{room: semaphore.NewWeighted(MediaVoteRoom)}
}

// Acquire waits for room for one body, in the order the votes came, and fails only with the context.
func (v *MediaVotes) Acquire(ctx context.Context, bodyBytes int) (release func(), err error) {
	weight := min(int64(bodyBytes), MediaVoteRoom)
	if err := v.room.Acquire(ctx, weight); err != nil {
		return func() {}, err
	}
	return func() { v.room.Release(weight) }, nil
}

func (r Request) mediaBytes() int {
	if r.Media.IsEmpty() {
		return NoMediaBytes
	}
	return int(r.InputBytes)
}

func (g groupVoter) postsMedia() bool {
	return g.mediaBytes != NoMediaBytes && slices.ContainsFunc(g.steps, func(step TimeoutStep) bool {
		return step.Post && step.Kind == SettleByVote
	})
}

func (e *Engine) holdMediaRoom(group groupVoter) (release func()) {
	if !group.postsMedia() {
		return func() {}
	}
	release, _ = e.deps.MediaVotes.Acquire(context.Background(), group.mediaBytes)
	return release
}

func (e *Engine) addVote(task settleTask, postsMedia bool) {
	queue := e.settles
	if postsMedia {
		queue = e.mediaSettles
	}
	queue.Add(task, int(e.deps.Config.Load().Engine.MaxConcurrentTimeoutVotes))
}
