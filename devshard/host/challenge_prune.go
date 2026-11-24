package host

import (
	"context"
	"log"
	"sync"
	"time"
)

// ChallengePruneInterval is how often a process drops challenge rows that
// are older than EvidenceRetention.
const ChallengePruneInterval = time.Minute

// StartRetentionPruner deletes rows older than retention until stop returns.
// stop waits for an in-flight prune and is safe to call more than once.
func StartRetentionPruner(prune func(context.Context, time.Time) error, retention func() time.Duration, interval time.Duration) func() {
	if prune == nil || retention == nil || interval <= 0 {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRetentionPrune(prune, retention)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				runRetentionPrune(prune, retention)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

func runRetentionPrune(prune func(context.Context, time.Time) error, retention func() time.Duration) {
	d := retention()
	if d <= 0 {
		return
	}
	if err := prune(context.Background(), time.Now().Add(-d)); err != nil {
		log.Printf("challenge_prune_failed: %v", err)
	}
}
