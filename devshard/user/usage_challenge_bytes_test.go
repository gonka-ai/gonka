package user

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/types"
)

// Test flow:
//  1. Bind streams before or after their signed Finish and vary the competing evidence.
//  2. Check the counts supplied to the comparison and the resulting opening priority.
func TestUsageByteChallengePairsWithItsFinish(t *testing.T) {
	t.Parallel()
	const output = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES
	for _, testCase := range []struct {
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
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session, hosts, sink := newUsageChallengeSession(t, bindingVersion, bindingGroupSize)
				var observedModel string
				var observedMaximum, observedInput, observedOutput uint64
				nonce := prepareNonce(t, session)
				facts := ServedStreamFacts{
					Hashes: [][32]byte{testCase.hash}, Empty: testCase.empty, ProvesExecutorError: testCase.errorProved,
					JudgeUsage: func(record *types.InferenceRecord, input, outputTokens uint64) UsageChallengeComparison {
						observedModel, observedMaximum = record.Model, record.MaxTokens
						observedInput, observedOutput = input, outputTokens
						return UsageChallengeComparison{Reason: output}
					},
				}
				if testCase.streamFirst {
					session.BindServedStream(nonce, facts, UsageChallengeEligible)
				}
				require.Empty(t, sink.challengeEvents)
				queueUsageChallengeFinish(t, session, hosts, nonce, 1)
				composeUsageChallengeTestDiff(t, session)
				if !testCase.streamFirst {
					require.Empty(t, sink.challengeEvents)
					session.BindServedStream(nonce, facts, UsageChallengeEligible)
				}
				diff := composeUsageChallengeTestDiff(t, session)
				if testCase.want == output {
					require.Equal(t, "llama", observedModel)
					require.Equal(t, uint64(testutil.TestMaxTokens), observedMaximum)
					require.Zero(t, observedInput)
					require.Equal(t, uint64(1), observedOutput)
				}
				if testCase.want == types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED {
					require.Empty(t, diff.Txs)
					return
				}
				require.Len(t, diff.Txs, 1, "paired stream and Finish must queue one opening")
				require.Equal(t, nonce, diff.Txs[0].GetUsageChallenge().GetInferenceId())
				require.Equal(t, testCase.want, diff.Txs[0].GetUsageChallenge().GetReason())
			})
		})
	}
}

// Test flow:
//  1. Queue a signed Finish and an ML validation for a challenged stream.
//  2. Drain both and verify the opening precedes validation and releases the hold.
func TestUsageByteChallengeDefersMLUntilAfterFinish(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const reason = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES
		var observedOutput uint64
		session, hosts, sink := newUsageChallengeSession(t, bindingVersion, bindingGroupSize)
		nonce := prepareNonce(t, session)
		session.BindServedStream(nonce, ServedStreamFacts{
			Hashes: [][32]byte{storedSum},
			JudgeUsage: func(_ *types.InferenceRecord, _, output uint64) UsageChallengeComparison {
				observedOutput = output
				return UsageChallengeComparison{Reason: reason}
			},
		}, UsageChallengeEligible)
		queueUsageChallengeFinish(t, session, hosts, nonce, 1)
		validator := uint32((executorOf(t, session, nonce) + 1) % len(hosts))
		validation := &types.MsgValidation{InferenceId: nonce, EscrowId: session.escrowID, ValidatorSlot: validator, Valid: true}
		validation.ProposerSig = testutil.SignProposerTx(t, hosts[validator], validation)
		span, err := func() ([]composedDiff, error) {
			session.mu.Lock()
			defer session.mu.Unlock()
			session.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: validation}})
			return session.drainUnpinnedPendingLocked()
		}()
		require.NoError(t, err)
		require.Equal(t, uint64(1), observedOutput, "uses the candidate Finish counts before commit")
		require.Len(t, span, 2, "finish and opening before ML need two diffs")
		require.Len(t, span[0].diff.Txs, 2)
		require.NotNil(t, span[0].diff.Txs[1].GetFinishInference())
		require.Len(t, span[1].diff.Txs, 2)
		require.Equal(t, reason, span[1].diff.Txs[0].GetUsageChallenge().GetReason())
		require.NotNil(t, span[1].diff.Txs[1].GetValidation())
		require.Equal(t, 1, sink.releases)
		require.Zero(t, sink.registrations)
	})
}
