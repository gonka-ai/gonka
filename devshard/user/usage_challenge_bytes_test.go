package user

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/types"
)

func TestUsageByteChallengePairsWithItsFinish(t *testing.T) {
	const output = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES
	for _, tt := range []struct {
		name        string
		streamFirst bool
		hash        [32]byte
		empty       bool
		errorProved bool
		want        types.UsageChallengeReason
	}{
		{name: "stream first", streamFirst: true, hash: storedSum, want: output},
		{name: "Finish first", hash: storedSum, want: output},
		{name: "unbound has priority", hash: tamperedSum, want: usageUnbound},
		{name: "empty has priority", hash: tamperedSum, empty: true, want: usageEmpty},
		{name: "executor error proved", hash: storedSum, errorProved: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
			id := prepareNonce(t, s)
			facts := ServedStreamFacts{
				Hashes: [][32]byte{tt.hash}, Empty: tt.empty, ProvesExecutorError: tt.errorProved,
				JudgeUsage: func(rec *types.InferenceRecord, input, outputTokens uint64) UsageChallengeComparison {
					require.Equal(t, "llama", rec.Model)
					require.Equal(t, uint64(testutil.TestMaxTokens), rec.MaxTokens)
					require.Zero(t, input)
					require.Equal(t, uint64(1), outputTokens)
					return UsageChallengeComparison{Reason: output}
				},
			}
			if tt.streamFirst {
				s.BindServedStream(id, facts, UsageChallengeEligible)
			}
			require.Empty(t, sink.challengeEvents)
			queueUsageChallengeFinish(t, s, hosts, id, 1)
			composeUsageChallengeTestDiff(t, s)
			if !tt.streamFirst {
				require.Empty(t, sink.challengeEvents)
				s.BindServedStream(id, facts, UsageChallengeEligible)
			}
			diff := composeUsageChallengeTestDiff(t, s)
			if tt.want == 0 {
				require.Empty(t, diff.Txs)
				return
			}
			require.Len(t, diff.Txs, 1, "paired stream and Finish must queue one opening")
			require.Equal(t, id, diff.Txs[0].GetUsageChallenge().GetInferenceId())
			require.Equal(t, tt.want, diff.Txs[0].GetUsageChallenge().GetReason())
		})
	}
}

func TestUsageByteChallengeDefersMLUntilAfterFinish(t *testing.T) {
	const reason = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES
	s, hosts, sink := newUsageChallengeSession(t, "v7", 3)
	id := prepareNonce(t, s)
	s.BindServedStream(id, ServedStreamFacts{
		Hashes: [][32]byte{storedSum},
		JudgeUsage: func(_ *types.InferenceRecord, _, output uint64) UsageChallengeComparison {
			require.Equal(t, uint64(1), output, "uses the candidate Finish counts before commit")
			return UsageChallengeComparison{Reason: reason}
		},
	}, UsageChallengeEligible)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	validator := uint32((executorOf(t, s, id) + 1) % len(hosts))
	v := &types.MsgValidation{InferenceId: id, EscrowId: s.escrowID, ValidatorSlot: validator, Valid: true}
	v.ProposerSig = testutil.SignProposerTx(t, hosts[validator], v)
	s.mu.Lock()
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: v}})
	span, err := s.drainUnpinnedPendingLocked()
	s.mu.Unlock()
	require.NoError(t, err)
	require.Len(t, span, 2, "finish and opening before ML need two diffs")
	require.Len(t, span[0].diff.Txs, 2)
	require.NotNil(t, span[0].diff.Txs[1].GetFinishInference())
	require.Len(t, span[1].diff.Txs, 2)
	require.Equal(t, reason, span[1].diff.Txs[0].GetUsageChallenge().GetReason())
	require.NotNil(t, span[1].diff.Txs[1].GetValidation())
	require.Equal(t, 1, sink.releases)
	require.Zero(t, sink.registrations)
}
