package user

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
)

type scriptedChallenge struct {
	HostClient
	calls atomic.Int32
	fn    func() (string, *types.ChallengeVote, string, error)
}

func (c *scriptedChallenge) VerifyChallenge(context.Context, uint64, types.ChallengeKind, *types.VerifyChallengeEvidence, []types.Diff, []byte) (string, *types.ChallengeVote, string, error) {
	c.calls.Add(1)
	return c.fn()
}

func installChallenge(session *Session, fn func(idx int, calls int32) (string, *types.ChallengeVote, string, error)) []*scriptedChallenge {
	out := make([]*scriptedChallenge, len(session.clients))
	for i, client := range session.clients {
		idx := i
		sc := &scriptedChallenge{HostClient: client}
		sc.fn = func() (string, *types.ChallengeVote, string, error) {
			return fn(idx, sc.calls.Load())
		}
		out[i] = sc
		session.clients[i] = sc
	}
	return out
}

func strikeVote(t *testing.T, signer *signing.Secp256k1Signer, inferenceID uint64, slot uint32, hash []byte) *types.ChallengeVote {
	t.Helper()
	vote := testutil.SignChallengeVote(t, signer, "escrow-1", inferenceID, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		types.ChallengeFault_CHALLENGE_FAULT_STRIKE, hash)
	vote.VoterSlot = slot
	return vote
}

func TestCollectChallengeVotes_EarlyExitByWeight(t *testing.T) {
	a := testutil.MustGenerateKey(t)
	b := testutil.MustGenerateKey(t)
	c := testutil.MustGenerateKey(t)
	signers := []*signing.Secp256k1Signer{c, a, c, b}
	group := []types.SlotAssignment{
		{SlotID: 0, ValidatorAddress: c.Address()},
		{SlotID: 1, ValidatorAddress: a.Address()},
		{SlotID: 2, ValidatorAddress: c.Address()},
		{SlotID: 3, ValidatorAddress: b.Address()},
	}
	config := testutil.DefaultConfig(len(group))
	config.VoteThreshold = 1
	user := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()
	clients := make([]HostClient, len(group))
	for i, signer := range signers {
		sm := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, signer, stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}
	userSM := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier)
	require.NoError(t, err)

	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, signers, params)
	require.Equal(t, 1, execIdx)

	scripts := installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == 0 {
			return "vote", strikeVote(t, c, nonce, 0, nil), "", nil
		}
		return "vote", strikeVote(t, signers[idx], nonce, uint32(idx), nil), "", nil
	})
	votes, asked, err := session.CollectChallengeVotes(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, session.ChallengeVerifiers(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, asked)
	require.Equal(t, int32(1), scripts[0].calls.Load())
	require.Equal(t, int32(0), scripts[3].calls.Load())
	require.Len(t, votes, 1)
	require.Equal(t, uint32(2), session.sm.AddressSlotCount(c.Address()))
	require.Greater(t, session.challengeStrikeWeight(votes), session.sm.VoteThreshold())
}

func TestCollectChallengeVotes_DropsBadSig(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		vote := strikeVote(t, hosts[idx], nonce, uint32(idx), nil)
		vote.Signature = []byte("forged")
		return "vote", vote, "", nil
	})
	votes, asked, err := session.CollectChallengeVotes(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, session.ChallengeVerifiers(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, asked, "a dropped signature adds no weight, so the last host cannot clear the threshold")
	require.Empty(t, votes)
}

func TestRunChallenge_StrikeSendsMsgChallenge(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		return "vote", strikeVote(t, hosts[idx], nonce, uint32(idx), nil), "", nil
	})
	before := len(session.Diffs())
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeInvalidated, outcome)
	require.Greater(t, len(session.Diffs()), before)
	var saw bool
	for _, tx := range session.Diffs()[len(session.Diffs())-1].Txs {
		if ch := tx.GetChallenge(); ch != nil && ch.InferenceId == nonce {
			saw = true
			require.NotEmpty(t, ch.Votes)
		}
		require.Nil(t, tx.GetFinishInference())
	}
	require.True(t, saw)
	rec, ok := session.sm.GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusInvalidated, rec.Status)
}

func TestRunChallenge_NoObserveMode(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, _ := startConfirmForErrorMiss(t, session, hosts, params)
	installChallenge(session, func(int, int32) (string, *types.ChallengeVote, string, error) {
		t.Fatal("soft path must not collect")
		return "", nil, "", nil
	})
	before := len(session.Diffs())
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, false)
	require.NoError(t, err)
	require.Equal(t, ChallengeNone, outcome)
	require.Equal(t, before, len(session.Diffs()))
}

func TestRunChallenge_StartsImmediatelyOnDetection(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, errorMissPayload(t))
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		require.NotNil(t, findRecoveryFinish(session.PendingTxs(), nonce))
		require.True(t, session.ChallengeCollectionActive())
		return "vote", strikeVote(t, hosts[idx], nonce, uint32(idx), finishTx.GetFinishInference().ResponseHash), "", nil
	})
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeInvalidated, outcome)
	require.NotNil(t, findRecoveryFinish(session.PendingTxs(), nonce))
}

func TestRunChallenge_SealedStopsCollection(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, _ := startConfirmForErrorMiss(t, session, hosts, params)
	scripts := installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		require.NoError(t, session.sm.SealInference(nonce))
		return "vote", strikeVote(t, hosts[idx], nonce, uint32(idx), nil), "", nil
	})
	before := len(session.Diffs())
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeSealed, outcome)
	require.Equal(t, before, len(session.Diffs()))
	var calls int32
	for _, sc := range scripts {
		calls += sc.calls.Load()
	}
	require.Equal(t, int32(1), calls)
}

func TestRunChallenge_SettleBarrier(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, _ := startConfirmForErrorMiss(t, session, hosts, params)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	installChallenge(session, func(int, int32) (string, *types.ChallengeVote, string, error) {
		once.Do(func() { close(started) })
		<-release
		return "reject", nil, "none", nil
	})
	done := make(chan ChallengeOutcome, 1)
	errCh := make(chan error, 1)
	go func() {
		outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
		errCh <- err
		done <- outcome
	}()
	<-started
	require.True(t, session.ChallengeCollectionActive())
	require.Equal(t, types.PhaseActive, session.sm.Phase())
	err := session.Finalize(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "challenge collection")
	close(release)
	require.NoError(t, <-errCh)
	require.Equal(t, ChallengeNoVotes, <-done)
	require.False(t, session.ChallengeCollectionActive())
}

func TestRunChallenge_NonceCap(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, _ := startConfirmForErrorMiss(t, session, hosts, params)
	session.SetChainMaxNonce(uint32(session.sm.SnapshotState().LatestNonce))
	installChallenge(session, func(int, int32) (string, *types.ChallengeVote, string, error) {
		t.Fatal("nonce cap must not ask")
		return "", nil, "", nil
	})
	before := len(session.Diffs())
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeNonceCap, outcome)
	require.Equal(t, before, len(session.Diffs()))
}

// decidingHost grades through DecideChallenge. The Finish arrives as finish_tx,
// so the host record stays Started while the vote is signed.
type decidingHost struct {
	HostClient
	host    *host.Host
	started atomic.Bool
}

func (d *decidingHost) VerifyChallenge(_ context.Context, id uint64, kind types.ChallengeKind, ev *types.VerifyChallengeEvidence, diffs []types.Diff, finishTx []byte) (string, *types.ChallengeVote, string, error) {
	if len(diffs) > 0 {
		d.host.ApplyCatchUpDiffs(diffs)
	}
	live := d.host.SnapshotState().Inferences[id]
	if live == nil || live.Status != types.StatusStarted || len(live.ResponseHash) != 0 {
		return "reject", nil, host.ChallengeCauseNoFinish, nil
	}
	d.started.Store(true)
	cp := *live
	got, err := host.DecideChallenge(d.host.EscrowID(), id, &cp, d.host.InferenceSealed(id), kind, ev, finishFromTx(finishTx), d.host, d.host.Signer(), d.host.PrimarySlot(), nil)
	if err != nil {
		return "", nil, "", err
	}
	return got.Status, got.Vote, got.Cause, nil
}

func TestRunChallenge_DecideChallengeSignsFinishHash(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, errorMissPayload(t))
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	voters := make([]*decidingHost, len(session.clients))
	for i, client := range session.clients {
		voters[i] = &decidingHost{HostClient: client, host: client.(*InProcessClient).Host}
		session.clients[i] = voters[i]
	}
	restore := host.SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence) (types.ChallengeFault, error) {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	})
	defer restore()

	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeInvalidated, outcome)
	for i, voter := range voters {
		if i == execIdx {
			require.False(t, voter.started.Load())
			continue
		}
		require.True(t, voter.started.Load())
	}
	diff := session.Diffs()[len(session.Diffs())-1]
	var sawFinish, sawChallenge bool
	for _, tx := range diff.Txs {
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == nonce {
			sawFinish = true
			require.NotEmpty(t, fi.ResponseHash)
		}
		if ch := tx.GetChallenge(); ch != nil && ch.InferenceId == nonce {
			sawChallenge = true
			require.NotEmpty(t, ch.Votes)
		}
	}
	require.True(t, sawFinish)
	require.True(t, sawChallenge)
	rec, ok := session.sm.GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusInvalidated, rec.Status)
	assertFinishHeld(t, session, nonce)
}

func queueChallengeFinish(t *testing.T, session *Session, hosts []*signing.Secp256k1Signer, nonce uint64, execIdx int) *types.DevshardTx {
	t.Helper()
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, errorMissPayload(t))
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()
	return finishTx
}

func challengeVote(t *testing.T, signer *signing.Secp256k1Signer, inferenceID uint64, slot uint32, fault types.ChallengeFault, hash []byte) *types.ChallengeVote {
	t.Helper()
	vote := testutil.SignChallengeVote(t, signer, "escrow-1", inferenceID, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, fault, hash)
	vote.VoterSlot = slot
	return vote
}

func strikeHeld(session *Session, id uint64) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	_, ok := session.strikeWithholdIDs[id]
	return ok
}

func assertFinishAdmitted(t *testing.T, session *Session, nonce uint64) {
	t.Helper()
	require.False(t, strikeHeld(session, nonce))
	session.mu.Lock()
	candidates, held := session.splitPendingForComposeLocked(nil)
	session.mu.Unlock()
	require.NotNil(t, findRecoveryFinish(candidates, nonce))
	require.Nil(t, findRecoveryFinish(held, nonce))
}

func assertFinishComposes(t *testing.T, session *Session, nonce uint64) {
	t.Helper()
	assertFinishAdmitted(t, session, nonce)
	before := len(session.Diffs())
	require.NoError(t, session.SendPendingDiff(context.Background()))
	require.Greater(t, len(session.Diffs()), before)
	require.Nil(t, findRecoveryFinish(session.PendingTxs(), nonce))
	var saw bool
	for _, tx := range session.Diffs()[len(session.Diffs())-1].Txs {
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == nonce {
			saw = true
		}
	}
	require.True(t, saw)
}

func assertFinishHeld(t *testing.T, session *Session, nonce uint64) {
	t.Helper()
	require.True(t, strikeHeld(session, nonce))
	require.NotNil(t, findRecoveryFinish(session.PendingTxs(), nonce))
	session.mu.Lock()
	candidates, held := session.splitPendingForComposeLocked(nil)
	session.mu.Unlock()
	require.Nil(t, findRecoveryFinish(candidates, nonce))
	require.NotNil(t, findRecoveryFinish(held, nonce))
	before := session.Diffs()[len(session.Diffs())-1].Nonce
	require.NoError(t, session.SendPendingDiff(context.Background()))
	diffs := session.Diffs()
	require.Greater(t, diffs[len(diffs)-1].Nonce, before)
	require.NotNil(t, findRecoveryFinish(session.PendingTxs(), nonce))
	for _, tx := range diffs[len(diffs)-1].Txs {
		require.Nil(t, tx.GetFinishInference())
	}
}

func TestRunChallenge_BelowThresholdComposesFinish(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	finishTx := queueChallengeFinish(t, session, hosts, nonce, execIdx)
	hash := finishTx.GetFinishInference().ResponseHash
	var strikes atomic.Int32
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		if strikes.Add(1) == 1 {
			return "vote", challengeVote(t, hosts[idx], nonce, uint32(idx), types.ChallengeFault_CHALLENGE_FAULT_STRIKE, hash), "", nil
		}
		return "vote", challengeVote(t, hosts[idx], nonce, uint32(idx), types.ChallengeFault_CHALLENGE_FAULT_NONE, hash), "", nil
	})
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeIncomplete, outcome)
	assertFinishComposes(t, session, nonce)
}

func TestRunChallenge_NoVotesComposesFinish(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	queueChallengeFinish(t, session, hosts, nonce, execIdx)
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		return "reject", nil, "none", nil
	})
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeNoVotes, outcome)
	assertFinishComposes(t, session, nonce)
}

func TestRunChallenge_AllNoneComposesFinish(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	finishTx := queueChallengeFinish(t, session, hosts, nonce, execIdx)
	hash := finishTx.GetFinishInference().ResponseHash
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		return "vote", challengeVote(t, hosts[idx], nonce, uint32(idx), types.ChallengeFault_CHALLENGE_FAULT_NONE, hash), "", nil
	})
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeNone, outcome)
	assertFinishComposes(t, session, nonce)
}

type failingCompletionStore struct{}

func (failingCompletionStore) SaveInferenceCompletion(string, InferenceCompletion) error {
	return nil
}
func (failingCompletionStore) ListInferenceCompletions(string) ([]InferenceCompletion, error) {
	return nil, fmt.Errorf("completion store down")
}
func (failingCompletionStore) DeleteInferenceCompletion(string, uint64) error { return nil }

func TestRunChallenge_ComposeFailureComposesFinish(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	finishTx := queueChallengeFinish(t, session, hosts, nonce, execIdx)
	hash := finishTx.GetFinishInference().ResponseHash
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		session.SetInferenceCompletionStore(failingCompletionStore{})
		return "vote", challengeVote(t, hosts[idx], nonce, uint32(idx), types.ChallengeFault_CHALLENGE_FAULT_STRIKE, hash), "", nil
	})
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.ErrorIs(t, err, ErrInferenceCompletionPending)
	require.Equal(t, ChallengeFailed, outcome)
	rec, ok := session.sm.GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, rec.Status)
	session.SetInferenceCompletionStore(nil)
	assertFinishComposes(t, session, nonce)
}

func TestRunChallenge_SealAfterHoldAdmitsFinish(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	queueChallengeFinish(t, session, hosts, nonce, execIdx)
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		require.NoError(t, session.sm.SealInference(nonce))
		return "reject", nil, "sealed", nil
	})
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeSealed, outcome)
	assertFinishAdmitted(t, session, nonce)
}

func TestRunChallenge_NonceCapAfterHoldComposesFinish(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	queueChallengeFinish(t, session, hosts, nonce, execIdx)
	installChallenge(session, func(idx int, _ int32) (string, *types.ChallengeVote, string, error) {
		if idx == execIdx {
			t.Fatal("executor was asked")
		}
		session.SetChainMaxNonce(uint32(session.sm.SnapshotState().LatestNonce))
		return "reject", nil, "nonce_cap", nil
	})
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.NoError(t, err)
	require.Equal(t, ChallengeNonceCap, outcome)
	session.SetChainMaxNonce(0)
	assertFinishComposes(t, session, nonce)
}

type idRecordingChallenge struct {
	HostClient
	asked chan uint64
	wait  <-chan struct{}
}

func (c *idRecordingChallenge) VerifyChallenge(_ context.Context, inferenceID uint64, _ types.ChallengeKind, _ *types.VerifyChallengeEvidence, _ []types.Diff, _ []byte) (string, *types.ChallengeVote, string, error) {
	c.asked <- inferenceID
	<-c.wait
	return "reject", nil, "none", nil
}

func TestRunChallenge_OverlappingIDsAskAndBlockFinalize(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonceA, execA := startConfirmForErrorMiss(t, session, hosts, params)
	nonceB, execB := startConfirmForErrorMiss(t, session, hosts, params)
	queueChallengeFinish(t, session, hosts, nonceA, execA)
	queueChallengeFinish(t, session, hosts, nonceB, execB)

	asked := make(chan uint64, 8)
	release := make(chan struct{})
	for i, client := range session.clients {
		session.clients[i] = &idRecordingChallenge{HostClient: client, asked: asked, wait: release}
	}
	start := func(id uint64) (<-chan ChallengeOutcome, <-chan error) {
		done := make(chan ChallengeOutcome, 1)
		errCh := make(chan error, 1)
		go func() {
			outcome, err := session.RunChallenge(context.Background(), id, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
			errCh <- err
			done <- outcome
		}()
		return done, errCh
	}
	doneA, errA := start(nonceA)
	doneB, errB := start(nonceB)
	saw := map[uint64]bool{}
	for len(saw) < 2 {
		saw[<-asked] = true
	}
	require.True(t, session.ChallengeCollectionActive())
	err := session.Finalize(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "challenge collection")

	dup, dupErr := session.RunChallenge(context.Background(), nonceA, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.Equal(t, ChallengeFailed, dup)
	require.ErrorContains(t, dupErr, "already in progress")
	require.True(t, strikeHeld(session, nonceA))
	require.True(t, strikeHeld(session, nonceB))

	close(release)
	require.NoError(t, <-errA)
	require.Equal(t, ChallengeNoVotes, <-doneA)
	require.NoError(t, <-errB)
	require.Equal(t, ChallengeNoVotes, <-doneB)
	require.False(t, session.ChallengeCollectionActive())
	require.False(t, strikeHeld(session, nonceA))
	require.False(t, strikeHeld(session, nonceB))
}

func TestRunChallenge_FinalizeFlagRefusesWithoutHold(t *testing.T) {
	session, hosts, _ := setupChallengeSession(t, 3, 100000, 10, types.DevshardStateRootAndProtocolVersion)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	queueChallengeFinish(t, session, hosts, nonce, execIdx)
	installChallenge(session, func(int, int32) (string, *types.ChallengeVote, string, error) {
		t.Fatal("finalize in progress must not ask")
		return "", nil, "", nil
	})
	session.finalizeInFlight.Store(true)
	outcome, err := session.RunChallenge(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, true)
	require.Equal(t, ChallengeFailed, outcome)
	require.ErrorContains(t, err, "finalize already in progress")
	require.False(t, strikeHeld(session, nonce))
	require.NotNil(t, findRecoveryFinish(session.PendingTxs(), nonce))
}

var (
	_ ChallengeVerifier = (*transport.HTTPClient)(nil)
	_ ChallengeVerifier = (*transport.RPCClient)(nil)
	_ ChallengeVerifier = (*lazyHostClient)(nil)
)

func TestCollectChallengeVotes_ProductionClientsBindAskedHost(t *testing.T) {
	session, hosts := setupChallengeSessionThreshold(t, 4, 0)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	require.Equal(t, 1, execIdx)
	finishTx := queueChallengeFinish(t, session, hosts, nonce, execIdx)
	hash := finishTx.GetFinishInference().ResponseHash

	var mu sync.Mutex
	got := make([]transport.VerifyChallengeRequest, 0, 3)
	servers := make([]*httptest.Server, len(hosts))
	cfg := transport.DefaultClientConfig()
	cfg.AllowRetiredHTTPSession = true
	for i := range hosts {
		idx := i
		servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req transport.VerifyChallengeRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			got = append(got, req)
			mu.Unlock()
			resp := transport.VerifyChallengeResponse{Status: "reject", RejectCause: "executor"}
			switch idx {
			case 0:
				vote := challengeVote(t, hosts[idx], nonce, uint32(idx), types.ChallengeFault_CHALLENGE_FAULT_STRIKE, hash)
				vote.Signature = []byte("forged")
				resp = transport.VerifyChallengeResponse{Status: "vote", Vote: vote}
			case 2:
				resp = transport.VerifyChallengeResponse{Status: "vote", Vote: challengeVote(t, hosts[3], nonce, 3, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, hash)}
			case 3:
				resp = transport.VerifyChallengeResponse{Status: "vote", Vote: challengeVote(t, hosts[3], nonce, 3, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, hash)}
			}
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(resp))
		}))
		inner := transport.NewHTTPClient(servers[i].URL, "escrow-1", hosts[i], cfg)
		session.clients[i] = newLazyHostClient(transport.ReadyLazy[HostClient](inner, nil))
	}
	t.Cleanup(func() {
		for _, srv := range servers {
			srv.Close()
		}
	})
	session.mu.Lock()
	for i := range session.clients {
		session.hostSyncNonce[i] = 0
	}
	require.NotEmpty(t, session.diffs)
	session.mu.Unlock()

	require.Len(t, session.ChallengeVerifiers(), len(hosts))
	votes, asked, err := session.CollectChallengeVotes(context.Background(), nonce, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, session.ChallengeVerifiers(), nil, MarshalFinishTx([]*types.DevshardTx{finishTx}, nonce))
	require.NoError(t, err)
	require.Equal(t, 3, asked)
	require.Len(t, votes, 1)
	require.Equal(t, uint32(3), votes[0].VoterSlot)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, got, 3)
	for _, req := range got {
		require.NotEmpty(t, req.Diffs)
		require.NotEmpty(t, req.FinishTx)
		for _, dj := range req.Diffs {
			diff, err := transport.DiffFromJSON(dj)
			require.NoError(t, err)
			require.Nil(t, findRecoveryFinish(diff.Txs, nonce))
		}
	}
}

func setupChallengeSessionThreshold(t *testing.T, numHosts int, threshold uint32) (*Session, []*signing.Secp256k1Signer) {
	t.Helper()
	hostKeys := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hostKeys {
		hostKeys[i] = testutil.MustGenerateKey(t)
	}
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostKeys)
	config := testutil.DefaultConfig(numHosts)
	config.VoteThreshold = threshold
	verifier := signing.NewSecp256k1Verifier()
	opt := state.WithStateRootAndProtocolVersion(types.DevshardStateRootAndProtocolVersion)
	clients := make([]HostClient, numHosts)
	for i := range hostKeys {
		sm := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, userKey.Address(), verifier, opt)
		h, err := host.NewHost(sm, hostKeys[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}
	userSM := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, userKey.Address(), verifier, opt)
	session, err := NewSession(userSM, userKey, "escrow-1", group, clients, verifier)
	require.NoError(t, err)
	return session, hostKeys
}
