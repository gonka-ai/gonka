package user

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

func TestConfirmTimeOrder_GatewayRejectsEarlyReceiptWithoutBlockingValidReceipt(t *testing.T) {
	for _, mapPresent := range []bool{false, true} {
		name := "empty map"
		if mapPresent {
			name = "stored start time"
		}
		t.Run(name, func(t *testing.T) {
			session, hosts, _, _ := setupArmedSession(t, 3, 1_000_000, 100)
			prepared, err := session.PrepareInference(context.Background(), InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: 64})
			require.NoError(t, err)
			rec, ok := session.sm.GetInference(prepared.Nonce())
			require.True(t, ok)
			confirmMs := rec.StartedAtTimeMs - 5_000
			src := headertime.New()
			if mapPresent {
				require.NoError(t, src.Seed(rec.StartedAtHeight, rec.StartedAtBlockHash, rec.StartedAtTimeMs))
			}
			session.sm.SetHeaderTimes(src)
			// This isolates gateway validation with a signed fixture receipt; host production is covered separately.
			confirmedAt := time.Now().Unix()
			sig := testutil.SignExecutorReceipt(t, hosts[rec.ExecutorSlot], "escrow-1", prepared.Nonce(), rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens,
				testutil.ReceiptStamp{Height: rec.StartedAtHeight, Hash: rec.StartedAtBlockHash, TimeMs: confirmMs, StartedAt: rec.StartedAt, ConfirmedAt: confirmedAt})
			require.NoError(t, session.ProcessResponse(prepared.HostIdx(), &host.HostResponse{
				Nonce: prepared.Nonce(), Receipt: sig, ConfirmedAt: confirmedAt,
				ObservedHeight: rec.StartedAtHeight, ObservedBlockHash: rec.StartedAtBlockHash, ObservedTimeMs: confirmMs,
			}, prepared.Nonce()))
			require.Empty(t, pendingConfirmStarts(session))
			unchanged, ok := session.sm.GetInference(prepared.Nonce())
			require.True(t, ok)
			require.Equal(t, rec, unchanged)
			confirmMs = rec.StartedAtTimeMs
			sig = testutil.SignExecutorReceipt(t, hosts[rec.ExecutorSlot], "escrow-1", prepared.Nonce(), rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens,
				testutil.ReceiptStamp{Height: rec.StartedAtHeight, Hash: rec.StartedAtBlockHash, TimeMs: confirmMs, StartedAt: rec.StartedAt, ConfirmedAt: confirmedAt})
			require.NoError(t, session.ProcessResponse(prepared.HostIdx(), &host.HostResponse{
				Nonce: prepared.Nonce(), Receipt: sig, ConfirmedAt: confirmedAt,
				ObservedHeight: rec.StartedAtHeight, ObservedBlockHash: rec.StartedAtBlockHash, ObservedTimeMs: confirmMs,
			}, prepared.Nonce()))
			require.Len(t, pendingConfirmStarts(session), 1)
			require.NoError(t, session.SendPendingDiff(context.Background()))
			rec, ok = session.sm.GetInference(prepared.Nonce())
			require.True(t, ok)
			require.Equal(t, types.StatusStarted, rec.Status)
			require.Equal(t, confirmMs, rec.ConfirmedAtTimeMs)
			var included bool
			for _, diff := range session.Diffs() {
				for _, tx := range diff.Txs {
					if confirm := tx.GetConfirmStart(); confirm != nil && confirm.InferenceId == prepared.Nonce() {
						included = true
						require.Equal(t, sig, confirm.ExecutorSig)
					}
				}
			}
			require.True(t, included)
		})
	}
}
