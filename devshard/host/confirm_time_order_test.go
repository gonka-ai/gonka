package host

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestConfirmTimeOrder_HostProducesReceiptForLaterDatedStart(t *testing.T) {
	for _, version := range []string{"v6", "v7"} {
		for _, offset := range []time.Duration{0, 5 * time.Second} {
			t.Run(version+"/"+offset.String(), func(t *testing.T) {
				hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
				user := testutil.MustGenerateKey(t)
				hash := []byte{0xaa}
				const floorMs int64 = 1_700_000_000_000
				oracle := &fakeOracle{}
				oracle.setHeight(100)
				oracle.setHash(hash)
				oracle.setTime(time.UnixMilli(floorMs))
				h := newAckTestHostVersion(t, version, 1, hosts, user, WithChainOracle(oracle))
				h.sm.SetHeaderTimes(headertime.New())
				raiseFloorTimed(t, h, user, hosts, 100, hash, floorMs)
				for (h.sm.LatestNonce()+1)%3 != 1 {
					_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{testutil.SignDiff(t, user, "escrow-1", h.sm.LatestNonce()+1, nil)}})
					require.NoError(t, err)
				}
				nonce := h.sm.LatestNonce() + 1
				// Only the start is supplied by the fixture; HandleRequest creates and signs the receipt.
				start := &types.MsgStartInference{
					InferenceId: nonce, PromptHash: testutil.TestPromptHash[:], Model: "llama",
					InputLength: 100, MaxTokens: 64, ProtocolVersion: version,
					ObservedHeight: 100, ObservedBlockHash: hash, ObservedTimeMs: floorMs + offset.Milliseconds(),
				}
				diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{StartInference: start}}})
				resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}, Nonce: nonce, Payload: defaultPayload()})
				require.NoError(t, err)
				require.NotEmpty(t, resp.Receipt)
				confirm := h.mempool.QueuedConfirmStart(nonce)
				require.NotNil(t, confirm)
				require.Equal(t, floorMs, confirm.ObservedTimeMs)
				rec, ok := h.sm.GetInference(nonce)
				require.True(t, ok)
				require.Equal(t, start.ObservedTimeMs, rec.StartedAtTimeMs)
				require.Equal(t, offset.Milliseconds(), rec.StartedAtTimeMs-confirm.ObservedTimeMs)
				content, err := receiptMarshal.Marshal(&types.ExecutorReceiptContent{
					InferenceId: nonce, PromptHash: rec.PromptHash, Model: rec.Model,
					InputLength: rec.InputLength, MaxTokens: rec.MaxTokens, EscrowId: "escrow-1",
					ObservedHeight: confirm.ObservedHeight, ObservedBlockHash: confirm.ObservedBlockHash,
					ObservedTimeMs: confirm.ObservedTimeMs, StartedAt: rec.StartedAt, ConfirmedAt: confirm.ConfirmedAt,
				})
				require.NoError(t, err)
				address, err := signing.NewSecp256k1Verifier().RecoverAddress(content, confirm.ExecutorSig)
				require.NoError(t, err)
				require.Equal(t, hosts[1].Address(), address)
				if offset > 0 {
					require.ErrorIs(t, h.sm.VerifyExecutorReceipt(confirm), types.ErrConfirmTimeBeforeStart)
				} else {
					require.NoError(t, h.sm.VerifyExecutorReceipt(confirm))
				}
			})
		}
	}
}
