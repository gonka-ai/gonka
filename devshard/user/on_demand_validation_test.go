package user

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

type mempoolClient struct{ *InProcessClient }

func (c mempoolClient) GetMempool(context.Context) ([]*types.DevshardTx, error) {
	return c.Host.MempoolTxs(), nil
}

func (c mempoolClient) RequestValidation(_ context.Context, inferenceID uint64, diffs []types.Diff) (host.OnDemandAnswer, error) {
	if len(diffs) > 0 {
		c.Host.ApplyCatchUpDiffs(diffs)
	}
	return c.Host.RequestValidation(inferenceID), nil
}

func newOnDemandSession(t *testing.T, answers int) (*Session, []*signing.Secp256k1Signer) {
	t.Helper()
	session, hosts, _ := setupSession(t, 3, 1_000_000, 10)
	for i, client := range session.clients {
		session.clients[i] = mempoolClient{client.(*InProcessClient)}
	}
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	for range answers {
		_, err := session.SendInference(t.Context(), params)
		require.NoError(t, err)
	}
	require.NoError(t, session.DrainUnpinnedPending(t.Context()))
	return session, hosts
}

func signedValidation(t *testing.T, signer *signing.Secp256k1Signer, id uint64, slot uint32, valid bool, escrowID string) *types.DevshardTx {
	t.Helper()
	msg := &types.MsgValidation{InferenceId: id, ValidatorSlot: slot, Valid: valid, EscrowId: escrowID}
	msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
	return &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
}

func signedVote(t *testing.T, signer *signing.Secp256k1Signer, id uint64, slot uint32) *types.DevshardTx {
	t.Helper()
	msg := &types.MsgValidationVote{InferenceId: id, VoterSlot: slot, VoteValid: false, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
	return &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: msg}}
}

func hostAt(session *Session, index int) *host.Host {
	return session.clients[index].(mempoolClient).Host
}

// Test flow:
//  1. Finish two answers and collect verdicts for the first while no host has one.
//  2. Expect every host counted as reached and the nonce unmoved, so waiting for a validation costs nothing.
//  3. Put one host's "invalid" for each answer into its mempool and collect for the first again.
//  4. Expect one more nonce, the vote opened for the answer asked about, and nothing sequenced for the other one.
func TestCollectVerdictsSpendsANonceOnlyForAVerdict(t *testing.T) {
	session, hosts := newOnDemandSession(t, 2)
	before := session.Nonce()
	asked := map[uint64]struct{}{1: {}}

	answered, err := session.CollectVerdicts(t.Context(), asked)
	require.NoError(t, err)
	require.Len(t, answered, 3)
	require.Equal(t, before, session.Nonce())

	for _, id := range []uint64{1, 2} {
		hostAt(session, 0).AddTx(signedValidation(t, hosts[0], id, 0, false, "escrow-1"))
	}
	_, err = session.CollectVerdicts(t.Context(), asked)
	require.NoError(t, err)
	require.Equal(t, before+1, session.Nonce())
	challenged, _ := session.sm.GetInference(1)
	untouched, _ := session.sm.GetInference(2)
	require.Equal(t, types.StatusChallenged, challenged.Status)
	require.Equal(t, types.StatusFinished, untouched.Status)
}

// Test flow:
//  1. Per row, put a verdict into a host's mempool that apply refuses, or accepts without counting it.
//  2. Collect verdicts ten times.
//  3. Expect no nonce and no fee spent, and the answer still as it was.
func TestCollectVerdictsSpendsNothingOnAVerdictThatDoesNotCount(t *testing.T) {
	rows := map[string]func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx{
		"signed by another host": func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx {
			return signedValidation(t, hosts[0], 1, 2, true, "escrow-1")
		},
		"slot outside the group": func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx {
			return signedValidation(t, hosts[0], 1, 9, true, "escrow-1")
		},
		"another escrow": func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx {
			return signedValidation(t, hosts[0], 1, 0, true, "escrow-2")
		},
		"vote without an open vote": func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx {
			return signedVote(t, hosts[0], 1, 0)
		},
	}
	for name, verdict := range rows {
		t.Run(name, func(t *testing.T) {
			session, hosts := newOnDemandSession(t, 1)
			hostAt(session, 0).AddTx(verdict(t, hosts))
			record, _ := session.sm.GetInference(1)
			nonce, fees := session.Nonce(), session.sm.SnapshotStateNoInferences().Fees
			for range 10 {
				_, err := session.CollectVerdicts(t.Context(), map[uint64]struct{}{1: {}})
				require.NoError(t, err)
			}
			after, _ := session.sm.GetInference(1)
			require.Equal(t, nonce, session.Nonce())
			require.Equal(t, fees, session.sm.SnapshotStateNoInferences().Fees)
			require.Equal(t, record, after)
		})
	}
}

// Test flow:
//  1. Let host 0 answer the catch-up with a validation it forged in the name of host 2, which queues the forged copy.
//  2. Put the real one of host 2 into its own mempool and collect verdicts.
//  3. Expect the vote opened by the real one for one nonce, so a member of the group cannot keep another host's verdict out.
func TestCollectVerdictsReplacesAForgedCopy(t *testing.T) {
	session, hosts := newOnDemandSession(t, 1)
	session.mu.Lock()
	session.addPendingTx(signedValidation(t, hosts[0], 1, 2, true, "escrow-1"))
	session.mu.Unlock()
	hostAt(session, 2).AddTx(signedValidation(t, hosts[2], 1, 2, false, "escrow-1"))
	before := session.Nonce()

	_, err := session.CollectVerdicts(t.Context(), map[uint64]struct{}{1: {}})
	require.NoError(t, err)
	record, _ := session.sm.GetInference(1)
	require.Equal(t, before+1, session.Nonce())
	require.Equal(t, types.StatusChallenged, record.Status)
}

type silentMempoolClient struct{ mempoolClient }

func (c silentMempoolClient) GetMempool(ctx context.Context) ([]*types.DevshardTx, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Test flow:
//  1. On a fake clock let one host never reply to the mempool read, while another one has a verdict.
//  2. Collect verdicts and expect the pass over after the limit of one call, the verdict sequenced, and the silent host not counted as reached.
func TestCollectVerdictsLimitsAMempoolRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, hosts := newOnDemandSession(t, 1)
		session.clients[2] = silentMempoolClient{session.clients[2].(mempoolClient)}
		hostAt(session, 0).AddTx(signedValidation(t, hosts[0], 1, 0, false, "escrow-1"))
		started := time.Now()

		answered, err := session.CollectVerdicts(t.Context(), map[uint64]struct{}{1: {}})
		require.NoError(t, err)
		require.Equal(t, verdictCallTimeout, time.Since(started))
		require.Equal(t, map[string]bool{hosts[0].Address(): true, hosts[1].Address(): true}, answered)
		record, _ := session.sm.GetInference(1)
		require.Equal(t, types.StatusChallenged, record.Status)
	})
}

// Test flow:
//  1. Finish six answers and ask two hosts for a validation of each at once, while verdicts are collected.
//  2. Expect every call answered by the host without an error; the race detector reports an unsafe session.
func TestRequestValidationFromManyGoroutines(t *testing.T) {
	const answers = 6
	session, _ := newOnDemandSession(t, answers)
	followed := make(map[uint64]struct{})
	for id := range uint64(answers) {
		followed[id+1] = struct{}{}
	}
	var calls errgroup.Group
	for id := range followed {
		for hostIdx := range 2 {
			calls.Go(func() error {
				_, err := session.RequestValidation(t.Context(), hostIdx, id)
				return err
			})
		}
	}
	calls.Go(func() error {
		_, err := session.CollectVerdicts(t.Context(), followed)
		return err
	})
	require.NoError(t, calls.Wait())
}
