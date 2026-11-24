package main

import (
	"context"
	"log"
	"sync"

	"devshard/host"
)

// challengeEvidenceBook persists one race's attempt rows and keeps only the
// winner after the race decides.
type challengeEvidenceBook struct {
	store host.ChallengeEvidenceStore

	mu       sync.Mutex
	attempts map[uint64][]evidenceAttempt // race id -> attempts
	failed   map[evidenceAttempt]struct{}
}

type evidenceAttempt struct {
	escrow   string
	id       uint64
	executor string
}

func newChallengeEvidenceBook(store host.ChallengeEvidenceStore) *challengeEvidenceBook {
	if store == nil {
		store = host.NewMemoryChallengeEvidenceStore()
	}
	return &challengeEvidenceBook{
		store:    store,
		attempts: make(map[uint64][]evidenceAttempt),
		failed:   make(map[evidenceAttempt]struct{}),
	}
}

func (b *challengeEvidenceBook) Apply(race uint64, escrow string, inferenceID uint64, executor string, snap host.ChatEvidenceSnapshot) {
	if b == nil || b.store == nil || executor == "" {
		return
	}
	b.mu.Lock()
	list := b.attempts[race]
	seen := false
	for _, a := range list {
		if a.escrow == escrow && a.id == inferenceID && a.executor == executor {
			seen = true
			break
		}
	}
	if !seen {
		b.attempts[race] = append(list, evidenceAttempt{escrow, inferenceID, executor})
	}
	b.mu.Unlock()
	snap.RaceID = race
	if err := b.store.Apply(context.Background(), escrow, inferenceID, executor, snap); err != nil {
		b.mu.Lock()
		b.failed[evidenceAttempt{escrow, inferenceID, executor}] = struct{}{}
		b.mu.Unlock()
		log.Printf("challenge_evidence_persist_failed escrow=%s inference=%d executor=%s err=%v", escrow, inferenceID, executor, err)
		_ = b.store.Discard(context.Background(), escrow, inferenceID, executor)
	}
}

func (b *challengeEvidenceBook) NoteWinner(race uint64, escrow string, inferenceID uint64) {
	if b == nil || b.store == nil || race == 0 {
		return
	}
	ctx := context.Background()
	executor, ok, err := b.store.LiveExecutor(ctx, escrow, inferenceID, race)
	if err != nil {
		log.Printf("challenge_evidence_winner_failed escrow=%s inference=%d: %v", escrow, inferenceID, err)
		return
	}
	if !ok || executor == "" {
		return
	}
	if err := b.store.SetWinner(ctx, escrow, race, inferenceID, executor); err != nil {
		log.Printf("challenge_evidence_winner_failed escrow=%s inference=%d: %v", escrow, inferenceID, err)
		return
	}
	kept, _, won, err := b.store.RaceWinner(ctx, escrow, race)
	if err != nil {
		log.Printf("challenge_evidence_winner_failed escrow=%s inference=%d: %v", escrow, inferenceID, err)
		return
	}
	if !won || kept != inferenceID {
		return
	}
	if err := b.store.DiscardOthers(ctx, escrow, race, inferenceID); err != nil {
		log.Printf("challenge_evidence_discard_failed escrow=%s inference=%d: %v", escrow, inferenceID, err)
		return
	}
	b.mu.Lock()
	delete(b.attempts, race)
	b.mu.Unlock()
}

// ForWinner returns the winning attempt. ok is false when no winner is stored,
// the row was discarded, or its durable write failed.
func (b *challengeEvidenceBook) ForWinner(escrow string, inferenceID uint64) (host.ChallengeEvidence, bool) {
	if b == nil || b.store == nil {
		return host.ChallengeEvidence{}, false
	}
	executor, ok, err := b.store.WinnerExecutor(context.Background(), escrow, inferenceID)
	if err != nil || !ok || executor == "" || b.persistFailed(escrow, inferenceID, executor) {
		return host.ChallengeEvidence{}, false
	}
	ev, ok, err := b.store.Get(context.Background(), escrow, inferenceID, executor)
	if err != nil || !ok {
		return host.ChallengeEvidence{}, false
	}
	return ev, true
}

func (b *challengeEvidenceBook) persistFailed(escrow string, inferenceID uint64, executor string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.failed[evidenceAttempt{escrow, inferenceID, executor}]
	return ok
}

// TailForWinner loads the winning attempt. ok is false when the row is missing,
// discarded, or a durable write failed.
func (b *challengeEvidenceBook) TailForWinner(escrow string, inferenceID uint64) (host.ChallengeEvidence, bool) {
	return b.ForWinner(escrow, inferenceID)
}
