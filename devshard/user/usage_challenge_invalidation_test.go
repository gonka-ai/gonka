package user

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Drive invalidation through tentative and committed CPU decisions.
//  2. Verify the handler sees only the committed invalidation.
func TestUsageChallengeInvalidationHandlerSeesOnlyCommittedCPUInvalidation(t *testing.T) {
	const (
		valid     = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID
		violation = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION
	)
	for _, tt := range []struct {
		name       string
		assigned   types.UsageChallengeOutcome
		groupVotes int
		mlHistory  bool
		seal       bool
	}{
		{name: "assigned valid", assigned: valid},
		{name: "group below threshold", assigned: violation, groupVotes: 1},
		{name: "ML closure with CPU history", mlHistory: true, groupVotes: 2},
		{name: "group invalidates and seals in one diff", assigned: violation, groupVotes: 2, seal: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, hosts, _ := newUsageChallengeSession(t, "v7", 3)
			id := prepareNonce(t, s)
			queueUsageChallengeFinish(t, s, hosts, id, 1)
			composeUsageChallengeTestDiff(t, s)

			var invalidations []uint64
			s.SetUsageChallengeInvalidatedHandler(func(escrow string, nonce uint64) {
				require.Equal(t, s.escrowID, escrow)
				require.Equal(t, id, nonce)
				require.True(t, s.sm.InferenceSealed(id), "handler runs after commit")
				invalidations = append(invalidations, nonce)
			})
			s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
			open := composeUsageChallengeTestDiff(t, s)
			require.Len(t, open.Txs, 1)
			require.NotNil(t, open.Txs[0].GetUsageChallenge())
			require.Empty(t, invalidations)

			rec, live := s.sm.Inference(id)
			require.True(t, live)
			var votes []*types.UsageChallengeVote
			for _, verifier := range rec.UsageChallengeQueue {
				for slot, signer := range hosts {
					if signer.Address() != verifier {
						continue
					}
					outcome := tt.assigned
					if tt.mlHistory {
						outcome = violation
					}
					votes = append(votes, invalidationTestVote(t, s.escrowID, id, rec.ResponseHash, uint32(slot), signer, outcome))
				}
			}
			require.Len(t, votes, 2)

			if tt.mlHistory {
				slot := votes[0].VoterSlot
				vote := &types.MsgValidation{InferenceId: id, ValidatorSlot: slot, EscrowId: s.escrowID}
				vote.ProposerSig = testutil.SignProposerTx(t, hosts[slot], vote)
				s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: vote}})
			} else {
				s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{
					UsageChallengeVote: &types.MsgUsageChallengeVote{InferenceId: id, Vote: votes[0]},
				}})
			}
			require.Len(t, composeUsageChallengeTestDiff(t, s).Txs, 1)
			require.Empty(t, invalidations)
			if tt.groupVotes == 0 {
				return
			}

			if tt.seal {
				rewriteCompletionRecord(t, s, id, func(_ *types.InferenceRecord, config *types.SessionConfig) {
					config.AutoSealEveryNNonces = 1
					config.InferenceSealGraceNonces = 1
				})
			}
			batch := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{
				InferenceId: id, Votes: votes[:tt.groupVotes], ClosedByMl: tt.mlHistory,
			}}}
			s.addPendingTx(batch)
			if tt.seal {
				s.mu.Lock()
				signer := s.signer
				s.signer = invalidationTestFailingSigner{Signer: signer}
				_, _, err := s.composeDiffLockedInclude(t.Context(), nil, nil, 0, true)
				s.signer = signer
				s.mu.Unlock()
				require.ErrorIs(t, err, errInvalidationTestSign)
				require.False(t, s.sm.InferenceSealed(id))
				require.Empty(t, invalidations, "a preview that could not be signed must not invalidate")
			}
			var observed uint64
			s.SetDiffObserver(func(diff types.Diff) {
				if tt.seal {
					require.Equal(t, []uint64{id}, invalidations, "cache invalidation must run before the diff observer")
				}
				observed = diff.Nonce
			})
			diff := composeUsageChallengeTestDiff(t, s)
			require.Equal(t, []*types.DevshardTx{batch}, diff.Txs)
			require.Equal(t, diff.Nonce, observed, "the normal diff observer still receives the diff")
			if tt.seal {
				require.Equal(t, []uint64{id}, invalidations)
				require.True(t, s.sm.InferenceSealed(id))
			} else {
				require.Empty(t, invalidations)
			}
		})
	}
}

func invalidationTestVote(t *testing.T, escrow string, id uint64, hash []byte, slot uint32, signer signing.Signer, outcome types.UsageChallengeOutcome) *types.UsageChallengeVote {
	t.Helper()
	content := &types.UsageChallengeVoteContent{
		EscrowId: escrow, InferenceId: id, ResponseHash: hash, VoterSlot: slot,
		Method: types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, Outcome: outcome,
	}
	if outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION {
		content.Fault = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH
	}
	data, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	sig, err := signer.Sign(data)
	require.NoError(t, err)
	return &types.UsageChallengeVote{VoterSlot: slot, Method: content.Method, Outcome: outcome, Fault: content.Fault, Signature: sig}
}

var errInvalidationTestSign = errors.New("signing unavailable")

type invalidationTestFailingSigner struct{ signing.Signer }

func (invalidationTestFailingSigner) Sign([]byte) ([]byte, error) {
	return nil, errInvalidationTestSign
}
