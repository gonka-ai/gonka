package user

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

const (
	bindingGroupSize    = 3
	bindingVersion      = "v7"
	bindingOutputTokens = 1
)

type delayedReceiptClient struct {
	HostClient
	receipt *host.HostResponse
}

func (c delayedReceiptClient) Send(_ context.Context, _ host.HostRequest, _ io.Writer, deliver func(*host.HostResponse)) (*host.HostResponse, error) {
	if c.receipt != nil {
		deliver(c.receipt)
	}
	return &host.HostResponse{}, nil
}

// Test flow:
//  1. Prepare an inference and apply the executor's signed confirmation and Finish through a separate response.
//  2. Deliver the original receipt, a corrupt receipt or no receipt through SendOnly.
//  3. Require only the authentic receipt to authorize a dispute without queuing a duplicate confirmation.
func TestUsageChallengeAuthenticatesAReceiptDeliveredAfterFinish(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		deliver bool
		corrupt bool
	}{
		{name: "genuine receipt", deliver: true},
		{name: "no receipt"},
		{name: "invalid receipt", deliver: true, corrupt: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session, hosts, _ := newUsageChallengeSession(t, bindingVersion, bindingGroupSize)
				prepared, err := session.PrepareInference(t.Context(), InferenceParams{
					Prompt: testutil.TestPrompt, Model: "llama", InputLength: uint64(len(testutil.TestPrompt)),
					MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix(), Stream: true,
				})
				require.NoError(t, err)
				nonce, executor := prepared.Nonce(), prepared.HostIdx()
				receipt, confirmation := stampedReceiptResponse(t, session, hosts[executor], nonce)
				finish := finishTxFor(t, hosts[executor], nonce, uint32(executor), storedSum[:])
				message := finish.GetFinishInference()
				message.OutputTokens = bindingOutputTokens
				message.ProposerSig = nil
				message.ProposerSig = testutil.SignProposerTx(t, hosts[executor], message)
				require.NoError(t, session.ProcessResponse(executor, &host.HostResponse{Mempool: []*types.DevshardTx{confirmation, finish}}, nonce))
				composeUsageChallengeTestDiff(t, session)
				require.True(t, session.IsNonceCanonicalFinished(nonce))
				client := delayedReceiptClient{}
				if testCase.deliver {
					client.receipt = receipt
					if testCase.corrupt {
						receipt.Receipt = []byte("unverified")
					}
				}
				session.clients[executor] = client
				received := false
				_, err = session.SendOnly(t.Context(), prepared, io.Discard, func() { received = true })
				require.NoError(t, err)
				require.Empty(t, pendingConfirmStarts(session))
				decision := UsageChallengeNoReceipt
				if received {
					decision = UsageChallengeEligible
				}
				session.BindServedStream(nonce, ServedStreamFacts{Hashes: [][32]byte{tamperedSum}}, decision)
				require.Equal(t, testCase.deliver && !testCase.corrupt, received)
				if testCase.deliver && !testCase.corrupt {
					pending := session.PendingTxs()
					require.Len(t, pending, 1)
					require.Equal(t, nonce, pending[0].GetUsageChallenge().GetInferenceId())
				} else {
					require.Empty(t, session.PendingTxs())
				}
			})
		})
	}
}

// Test flow:
//  1. Apply a signed Finish while the original stream is still outstanding.
//  2. Advance the clock beyond retention and trigger pruning with a second nonce.
//  3. Deliver the mismatched stream twice and require only one opening and hold for the live Finish.
func TestUsageChallengeRecoversALiveFinishAfterBindingExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const executionSeconds = 120
		session, hosts, sink := newUsageChallengeSession(t, bindingVersion, bindingGroupSize)
		initial := session.sm.ExportState()
		initial.Config.ExecutionTimeout = executionSeconds
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, session.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		require.NoError(t, session.sm.RestoreStateWithFloor(initial, floor))
		require.EqualValues(t, executionSeconds, session.sm.Config().ExecutionTimeout)
		nonce := prepareNonce(t, session)
		other := prepareNonce(t, session)
		queueUsageChallengeFinish(t, session, hosts, nonce, bindingOutputTokens)
		composeUsageChallengeTestDiff(t, session)
		retention := servedBindingRetention(session.sm.Config().ExecutionTimeout)
		elapsed, cancel := context.WithTimeout(t.Context(), retention+time.Second)
		defer cancel()
		<-elapsed.Done()
		session.BindServedStream(other, ServedStreamFacts{Hashes: [][32]byte{storedSum}}, UsageChallengeEligible)
		record, live := session.sm.Inference(nonce)
		require.True(t, live)
		require.Equal(t, types.StatusFinished, record.Status)
		session.BindServedStream(nonce, ServedStreamFacts{Hashes: [][32]byte{tamperedSum}}, UsageChallengeEligible)
		session.BindServedStream(nonce, ServedStreamFacts{Hashes: [][32]byte{tamperedSum}}, UsageChallengeEligible)
		require.Equal(t, 1, sink.holds)
		pending := session.PendingTxs()
		require.Len(t, pending, 1)
		require.Equal(t, nonce, pending[0].GetUsageChallenge().GetInferenceId())
		require.Equal(t, usageUnbound, pending[0].GetUsageChallenge().GetReason())
	})
}
