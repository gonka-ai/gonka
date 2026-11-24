package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
	"devshard/user"
)

func TestGateway_EvidenceBoundToWinningAttempt(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	winner := tailSnap("winner-hash")
	loser := tailSnap("loser-hash")
	book.Apply(1, "escrow-1", 10, "exec-win", winner)
	book.Apply(1, "escrow-1", 11, "exec-lose", loser)
	book.NoteWinner(1, "escrow-1", 10)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("winner-hash"), got.Tail.ContentHash)
	_, ok = book.ForWinner("escrow-1", 11)
	require.False(t, ok)
}

func TestGateway_LoserEvidenceNeverAttachedToWinnerFinish(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(1, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(1, "escrow-1", 11, "exec-lose", ChatEvidenceWithViolation("lose"))
	book.NoteWinner(1, "escrow-1", 10)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Empty(t, got.Violations)
}

func TestGateway_LoserEvidencePrunedAfterWinner(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(1, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(1, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(1, "escrow-1", 10)
	_, ok := book.ForWinner("escrow-1", 11)
	require.False(t, ok)
	_, ok = book.ForWinner("escrow-1", 10)
	require.True(t, ok)
}

func TestGateway_WinnerEvidenceSurvivesRaceTeardown(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(1, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(1, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(1, "escrow-1", 10)
	_ = book.store.Discard(context.Background(), "escrow-1", 11, "exec-lose")
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
}

func TestGateway_DurableWriteFailure_NoChallengeFromPartial(t *testing.T) {
	book := newChallengeEvidenceBook(failingEvidenceStore{})
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	book.Apply(1, "escrow-1", 4, "exec-a", tailSnap("partial"))
	_, ok := book.ForWinner("escrow-1", 4)
	require.False(t, ok)
	require.Contains(t, logs.String(), "challenge_evidence_persist_failed")
}

func TestEvidenceRowUsesFullValidatorAddress(t *testing.T) {
	const suffix = "suffix01"
	addrA := "gonka-host-aaaa-" + suffix
	addrB := "gonka-host-bbbb-" + suffix
	require.Equal(t, suffix, addrA[len(addrA)-8:])
	require.Equal(t, suffix, addrB[len(addrB)-8:])

	signer := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()
	group := []types.SlotAssignment{
		{SlotID: 0, ValidatorAddress: addrA},
		{SlotID: 1, ValidatorAddress: addrB},
	}
	sm := statetest.MustStateMachine(t, "escrow-1", types.SessionConfig{VoteThreshold: 1}, group, 1000, signer.Address(), verifier)
	sess, err := user.NewSession(sm, signer, "escrow-1", group, []user.HostClient{&user.InProcessClient{}, &user.InProcessClient{}}, verifier)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	require.Equal(t, addrA, sess.HostValidatorAddress(0))
	require.Equal(t, addrB, sess.HostValidatorAddress(1))
	require.Equal(t, suffix, sess.HostLabel(0))
	require.Equal(t, sess.HostLabel(0), sess.HostLabel(1))

	redundancy := NewRedundancy(sess, NewPerfTracker(nil), 2, "llama")
	t.Cleanup(redundancy.Stop)

	race := &raceGroup{evidenceID: 9}
	snapA := tailSnap("hash-a")
	redundancy.persistAttemptEvidence(race, &inflight{
		hostIdx:  0,
		hostID:   sess.HostLabel(0),
		escrowID: "escrow-1",
		nonce:    10,
		resp:     &host.HostResponse{ChatEvidence: &snapA},
	})
	snapB := tailSnap("hash-b")
	redundancy.recordChatEvidence(race.evidenceID, &inflight{
		hostIdx:  1,
		hostID:   sess.HostLabel(1),
		escrowID: "escrow-1",
		nonce:    11,
	}, snapB)

	ctx := context.Background()
	got, ok, err := redundancy.evidence.store.Get(ctx, "escrow-1", 10, addrA)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("hash-a"), got.Tail.ContentHash)
	got, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 11, addrB)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("hash-b"), got.Tail.ContentHash)
	_, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 10, suffix)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 11, suffix)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 11, addrA)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestGateway_WinnerUnsetUntilNoted(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	_, ok := book.ForWinner("escrow-1", 10)
	require.False(t, ok)
}

func TestGateway_WinnerFromDurableRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "challenge_evidence.db")
	store, err := host.NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	book := newChallengeEvidenceBook(store)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(7, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.mu.Lock()
	book.attempts = nil
	book.mu.Unlock()
	book.NoteWinner(7, "escrow-1", 10)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
	_, ok = book.ForWinner("escrow-1", 11)
	require.False(t, ok)
	require.NoError(t, store.Close())

	reopened, err := host.NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	again := newChallengeEvidenceBook(reopened)
	got, ok = again.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
	_, ok = again.ForWinner("escrow-1", 11)
	require.False(t, ok)
}

func TestGateway_NoteWinnerDropsRace(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(7, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(7, "escrow-1", 10)
	book.mu.Lock()
	defer book.mu.Unlock()
	_, ok := book.attempts[7]
	require.False(t, ok)
}

func TestGateway_SecondWinnerLeavesTheFirst(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(7, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(7, "escrow-1", 10)
	book.NoteWinner(7, "escrow-1", 11)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
	_, ok = book.ForWinner("escrow-1", 11)
	require.False(t, ok)
}

func tailSnap(hash string) host.ChatEvidenceSnapshot {
	return host.ChatEvidenceSnapshot{Tail: &types.ChatFrameEvidence{ContentHash: []byte(hash), Sig: []byte("sig")}}
}

func ChatEvidenceWithViolation(hash string) host.ChatEvidenceSnapshot {
	return host.ChatEvidenceSnapshot{
		Tail: &types.ChatFrameEvidence{ContentHash: []byte(hash)},
		Violations: []*types.ChatFrameSpanEvidence{{
			SpanBytes: []byte("empty"),
			Cur:       &types.ChatFrameEvidence{ContentHash: []byte(hash + "-span")},
		}},
	}
}

type failingEvidenceStore struct{}

func (failingEvidenceStore) Get(context.Context, string, uint64, string) (host.ChallengeEvidence, bool, error) {
	return host.ChallengeEvidence{}, false, nil
}
func (failingEvidenceStore) Apply(context.Context, string, uint64, string, host.ChatEvidenceSnapshot) error {
	return fmt.Errorf("disk full")
}
func (failingEvidenceStore) Discard(context.Context, string, uint64, string) error { return nil }
func (failingEvidenceStore) PruneBefore(context.Context, time.Time) error          { return nil }
func (failingEvidenceStore) LiveExecutor(context.Context, string, uint64, uint64) (string, bool, error) {
	return "", false, nil
}
func (failingEvidenceStore) SetWinner(context.Context, string, uint64, uint64, string) error {
	return nil
}
func (failingEvidenceStore) RaceWinner(context.Context, string, uint64) (uint64, string, bool, error) {
	return 0, "", false, nil
}
func (failingEvidenceStore) WinnerExecutor(context.Context, string, uint64) (string, bool, error) {
	return "", false, nil
}
func (failingEvidenceStore) DiscardOthers(context.Context, string, uint64, uint64) error { return nil }
func (failingEvidenceStore) Live(context.Context, string) ([]host.ChallengeEvidence, error) {
	return nil, nil
}
