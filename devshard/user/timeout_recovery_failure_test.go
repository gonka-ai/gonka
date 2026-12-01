package user

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

type failedRecoverySendClient struct {
	HostClient
	*mockTimeoutVerifier
	sends    atomic.Int32
	recovery []*types.DevshardTx
}

func (c *failedRecoverySendClient) Send(ctx context.Context, req host.HostRequest, w io.Writer, receipt func(*host.HostResponse)) (*host.HostResponse, error) {
	if c.sends.Add(1) == 1 {
		return nil, errors.New("temporary recovery delivery failure")
	}
	return c.HostClient.Send(ctx, req, w, receipt)
}
func (c *failedRecoverySendClient) VerifyTimeout(ctx context.Context, id uint64, reason types.TimeoutReason, p *host.InferencePayload, diffs []types.Diff, art host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	if reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED && len(c.recovery) > 0 {
		return false, nil, 0, c.recovery, "", nil
	}
	return c.mockTimeoutVerifier.VerifyTimeout(ctx, id, reason, p, diffs, art)
}

const recoveryFailurePollInterval = 20 * time.Millisecond

func pollClosedRecordEvery(t *testing.T, interval time.Duration) {
	t.Helper()
	previous := timeoutClosePollInterval
	timeoutClosePollInterval = interval
	t.Cleanup(func() { timeoutClosePollInterval = previous })
}

func TestHandleTimeoutContinuesAfterRecoverySendFailure(t *testing.T) {
	for _, scenario := range []string{"queued_receipt", "queued_invalid_finish", "recovered_receipt"} {
		t.Run(scenario, func(t *testing.T) {
			pollClosedRecordEvery(t, recoveryFailurePollInterval)
			session, signers, _, rig := setupArmedSession(t, 3, 100000, 10)
			params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
			prepared, err := session.PrepareInference(context.Background(), params)
			require.NoError(t, err)
			rig.raise(t, session, 100_000)
			nonce := prepared.Nonce()
			executor := int(nonce % 3)
			receiptResp, confirm := stampedReceiptResponse(t, session, signers[executor], nonce)
			if scenario != "recovered_receipt" {
				session.confirmStartOnReceipt(nonce, receiptResp)
			}
			if scenario == "queued_invalid_finish" {
				require.NoError(t, session.SendPendingDiff(context.Background()))
				bad := &types.MsgFinishInference{InferenceId: nonce, ExecutorSlot: uint32(executor), EscrowId: "escrow-1", ResponseHash: []byte("short"), ServedHash: testutil.TestServedHash}
				bad.ProposerSig = testutil.SignProposerTx(t, signers[executor], bad)
				session.mu.Lock()
				session.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: bad}})
				session.mu.Unlock()
			}
			for i, client := range session.clients {
				wrapper := &failedRecoverySendClient{HostClient: client, mockTimeoutVerifier: &mockTimeoutVerifier{accept: true, signer: signers[i], group: session.group, slotIdx: i}}
				if scenario == "recovered_receipt" {
					wrapper.recovery = []*types.DevshardTx{confirm}
				}
				session.clients[i] = wrapper
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			payload := &host.InferencePayload{Prompt: params.Prompt, Model: params.Model, InputLength: params.InputLength, MaxTokens: params.MaxTokens, StartedAt: params.StartedAt}
			raised := rig.raiseOnceStarted(session, nonce, 200_000)
			result, err := session.HandleTimeout(ctx, nonce, time.Unix(1000, 0), payload)
			<-raised
			require.Error(t, err, "an applied timeout is reported as an inference error")
			require.Equal(t, "execution", result.Reason)
			require.True(t, result.Applied, "a failed recovery send must not abandon the timeout")
			require.Equal(t, types.StatusTimedOut, session.sm.SnapshotState().Inferences[nonce].Status)
			require.Zero(t, session.sm.SnapshotState().HostStats[uint32(executor)].Cost)
		})
	}
}

func TestHandleTimeoutRefusalVoteRaceContinuesAsExecution(t *testing.T) {
	pollClosedRecordEvery(t, recoveryFailurePollInterval)
	session, signers, _, rig := setupArmedSession(t, 3, 100000, 10)
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	prepared, err := session.PrepareInference(context.Background(), params)
	require.NoError(t, err)
	rig.raise(t, session, 100_000)
	nonce := prepared.Nonce()
	receiptResp, _ := stampedReceiptResponse(t, session, signers[nonce%3], nonce)
	var once sync.Once
	for i, client := range session.clients {
		session.clients[i] = &timeoutVoteClient{HostClient: client, mockTimeoutVerifier: &mockTimeoutVerifier{
			accept: true, signer: signers[i], group: session.group, slotIdx: i,
			onVerify: func() {
				once.Do(func() { session.confirmStartOnReceipt(nonce, receiptResp) })
			},
		}}
	}
	payload := &host.InferencePayload{Prompt: params.Prompt, Model: params.Model, InputLength: params.InputLength, MaxTokens: params.MaxTokens, StartedAt: params.StartedAt}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	raised := rig.raiseOnceStarted(session, nonce, 200_000)
	result, err := session.HandleTimeout(ctx, nonce, time.Unix(1000, 0), payload)
	<-raised
	require.Error(t, err)
	require.Equal(t, "execution", result.Reason)
	require.True(t, result.Applied, "a receipt racing the refusal vote must not abandon the timeout")
	require.Equal(t, types.StatusTimedOut, session.sm.SnapshotState().Inferences[nonce].Status)
}

func TestVoteTimeoutTightBudgetKeepsRacingEvidenceAheadOfTimeout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		reason        types.TimeoutReason
		wantStatus    types.InferenceStatus
		deferEvidence bool
	}{
		{name: "receipt", reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, wantStatus: types.StatusStarted},
		{name: "finish", reason: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, wantStatus: types.StatusFinished},
		{name: "finish_exceeds_budget", reason: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, wantStatus: types.StatusStarted, deferEvidence: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			session, signers, _, rig := setupArmedSession(t, 3, 100000, 10)
			prepared, err := session.PrepareInference(ctx, boundsParams())
			require.NoError(t, err)
			rig.raise(t, session, 100_000)
			nonce := prepared.Nonce()
			executor := int(nonce % 3)
			receipt, evidence := stampedReceiptResponse(t, session, signers[executor], nonce)
			if tc.reason == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
				session.confirmStartOnReceipt(nonce, receipt)
				require.NoError(t, session.SendPendingDiff(ctx))
				rig.raise(t, session, 200_000)
				evidence = finishTxFor(t, signers[executor], nonce, uint32(executor), testutil.TestResponseHash)
				height, hash, ok := session.sm.HeightSyncFloorAsOf(session.Nonce() + 1)
				require.True(t, ok)
				finish := evidence.GetFinishInference()
				finish.ObservedHeight, finish.ObservedBlockHash = height, hash
				finish.ProposerSig = nil
				finish.ProposerSig = testutil.SignProposerTx(t, signers[executor], finish)
			}

			var votes []*types.TimeoutVote
			for i := range signers {
				if i != executor {
					votes = append(votes, &types.TimeoutVote{VoterSlot: uint32(i), Accept: true, Signature: make([]byte, 65)})
				}
			}
			timeoutBytes := proto.Size(timeoutInferenceTx(nonce, tc.reason, votes))
			evidenceBytes := proto.Size(evidence)
			old := maxDiffTxBytes
			t.Cleanup(func() { maxDiffTxBytes = old })
			maxDiffTxBytes = max(timeoutBytes, evidenceBytes)
			if tc.deferEvidence {
				require.Greater(t, evidenceBytes, timeoutBytes)
				maxDiffTxBytes = timeoutBytes
			}

			var once sync.Once
			var responseErr error
			for i, client := range session.clients {
				session.clients[i] = &timeoutVoteClient{HostClient: client, mockTimeoutVerifier: &mockTimeoutVerifier{
					accept: true, signer: signers[i], group: session.group, slotIdx: i,
					onVerify: func() {
						once.Do(func() {
							if tc.reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED {
								session.confirmStartOnReceipt(nonce, receipt)
								return
							}
							responseErr = session.ProcessResponse(executor, &host.HostResponse{Mempool: []*types.DevshardTx{evidence}}, nonce)
						})
					},
				}}
			}
			before := session.Nonce()

			result, needsWait, err := session.VoteTimeout(ctx, nonce, time.Unix(1000, 0), nil, tc.reason)

			require.NoError(t, responseErr)
			require.False(t, result.Applied)
			rec, ok := session.sm.Inference(nonce)
			require.True(t, ok)
			require.Equal(t, tc.wantStatus, rec.Status)
			if tc.deferEvidence {
				require.ErrorIs(t, err, ErrTimeoutNotApplied)
				require.False(t, needsWait)
				require.Equal(t, before, session.Nonce())
				pending := session.PendingTxs()
				require.Len(t, pending, 2)
				require.Same(t, evidence, pending[0])
				require.True(t, HasMsgTimeout(pending, nonce))

				maxDiffTxBytes = evidenceBytes
				require.NoError(t, session.SendPendingDiff(ctx))
				rec, ok = session.sm.Inference(nonce)
				require.True(t, ok)
				require.Equal(t, types.StatusFinished, rec.Status)
				require.Equal(t, before+1, session.Nonce())
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED, needsWait)
			require.Equal(t, "skipped", result.Outcome)
			require.Equal(t, before+1, session.Nonce())
		})
	}
}
