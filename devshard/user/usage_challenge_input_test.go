package user

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Bind a stream whose comparison depends on the signed input count and queue a matching Finish at or just above the input bound.
//  2. Queue a signed validation for the same inference and drain the pending transactions.
//  3. Assert equality keeps validation with Finish and only an excess inserts a challenge before validation.
func TestSignedInputClaimControlsValidationDeferral(t *testing.T) {
	t.Parallel()
	const (
		inputBound  = 4
		inputExcess = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES
	)
	for _, testCase := range []struct {
		name       string
		inputClaim uint64
		wantHeld   bool
	}{
		{name: "equality", inputClaim: inputBound},
		{name: "one above", inputClaim: inputBound + 1, wantHeld: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session, hosts, _ := newUsageChallengeSession(t, bindingVersion, bindingGroupSize)
				nonce := prepareNonce(t, session)
				session.BindServedStream(nonce, ServedStreamFacts{
					Hashes: [][32]byte{storedSum},
					JudgeUsage: func(_ *types.InferenceRecord, input, _ uint64) UsageChallengeComparison {
						if input > inputBound {
							return UsageChallengeComparison{Reason: inputExcess, ClaimedTokens: input, TokenBound: inputBound}
						}
						return UsageChallengeComparison{}
					},
				}, UsageChallengeEligible)
				executor := executorOf(t, session, nonce)
				queueSignedInputFinish(t, session, hosts, nonce, testCase.inputClaim)
				validator := uint32((executor + 1) % len(hosts))
				vote := &types.MsgValidation{InferenceId: nonce, EscrowId: session.escrowID, ValidatorSlot: validator, Valid: true}
				vote.ProposerSig = testutil.SignProposerTx(t, hosts[validator], vote)

				span, err := func() ([]composedDiff, error) {
					session.mu.Lock()
					defer session.mu.Unlock()
					session.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: vote}})
					return session.drainUnpinnedPendingLocked()
				}()

				require.NoError(t, err)
				require.NotEmpty(t, span)
				first := span[0].diff.Txs
				require.NotEmpty(t, first)
				require.NotNil(t, first[0].GetConfirmStart())
				if !testCase.wantHeld {
					require.Len(t, span, 1)
					require.Len(t, first, 3)
					require.Equal(t, testCase.inputClaim, first[1].GetFinishInference().GetInputTokens())
					require.Equal(t, nonce, first[2].GetValidation().GetInferenceId())
					return
				}
				require.Len(t, span, 2)
				require.Len(t, first, 2)
				require.Equal(t, testCase.inputClaim, first[1].GetFinishInference().GetInputTokens())
				second := span[1].diff.Txs
				require.Len(t, second, 2)
				require.Equal(t, inputExcess, second[0].GetUsageChallenge().GetReason())
				require.Equal(t, nonce, second[1].GetValidation().GetInferenceId())
			})
		})
	}
}

// Test flow:
//  1. Apply a signed Finish with a nonzero input count before its stream arrives.
//  2. Advance simulated time beyond binding retention and trigger pruning with another nonce.
//  3. Bind a matching stream and check that the live record supplies the signed input to the comparison.
func TestLateStreamComparesTheSignedInputFromTheLiveRecord(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const inputClaim = 5
		session, hosts, _ := newUsageChallengeSession(t, bindingVersion, bindingGroupSize)
		nonce := prepareNonce(t, session)
		other := prepareNonce(t, session)
		queueSignedInputFinish(t, session, hosts, nonce, inputClaim)
		composeUsageChallengeTestDiff(t, session)
		retention := servedBindingRetention(session.sm.Config().ExecutionTimeout)
		elapsed, cancel := context.WithTimeout(t.Context(), retention+time.Second)
		defer cancel()
		<-elapsed.Done()
		session.BindServedStream(other, ServedStreamFacts{Hashes: [][32]byte{storedSum}}, UsageChallengeEligible)
		require.NotContains(t, session.appliedFinishHashes, nonce)
		var observedInput uint64
		session.BindServedStream(nonce, ServedStreamFacts{
			Hashes: [][32]byte{storedSum},
			JudgeUsage: func(_ *types.InferenceRecord, input, _ uint64) UsageChallengeComparison {
				observedInput = input
				return UsageChallengeComparison{}
			},
		}, UsageChallengeEligible)
		require.Equal(t, uint64(inputClaim), observedInput)
	})
}

func queueSignedInputFinish(t *testing.T, session *Session, hosts []*signing.Secp256k1Signer, nonce, inputClaim uint64) {
	t.Helper()
	executor := executorOf(t, session, nonce)
	receipt, _ := stampedReceiptResponse(t, session, hosts[executor], nonce)
	require.True(t, session.confirmStartOnReceipt(nonce, receipt))
	transaction := finishTxFor(t, hosts[executor], nonce, uint32(executor), storedSum[:])
	finish := transaction.GetFinishInference()
	finish.InputTokens = inputClaim
	finish.OutputTokens = bindingOutputTokens
	finish.ProposerSig = nil
	finish.ProposerSig = testutil.SignProposerTx(t, hosts[executor], finish)
	require.NoError(t, session.ProcessResponse(executor, &host.HostResponse{Mempool: []*types.DevshardTx{transaction}}, nonce))
}
