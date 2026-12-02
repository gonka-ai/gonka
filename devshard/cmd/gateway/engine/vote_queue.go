package engine

import (
	"context"
	"time"
)

// VoteQueue holds votes owed outside a race on the race queue's timer until each is due; it never limits how many post at once.
type VoteQueue struct {
	queue *settleQueue
}

func NewVoteQueue(now func() time.Time) *VoteQueue {
	return &VoteQueue{queue: newSettleQueue(now)}
}

// Add holds post until deadline passes or wake is done, and returns before post runs; deadline is read again when the timer fires, and post may Add the vote again.
func (q *VoteQueue) Add(deadline func() time.Time, wake context.Context, post func()) {
	q.queue.Add(settleTask{deadline: deadline, wake: wake, post: post}, unlimitedPosts)
}
