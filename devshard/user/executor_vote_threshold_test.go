package user

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

// TestVoteTimeout_HalfSlotExecutorRefusalAppliesOnlyOnV7 runs a refusal from
// the vote to settlement against an executor whose address holds 8 of 16 slots
// and never answers. Every other host votes yes. On v6 their 8 slots cannot
// exceed the threshold of 8, and settlement charges the full reserved cost. On
// v7 the threshold for that executor is 4: the timeout applies on the user and
// on every host, and nothing is charged.
func TestVoteTimeout_HalfSlotExecutorRefusalAppliesOnlyOnV7(t *testing.T) {
	for _, tc := range []struct {
		version   string
		threshold uint32
		applied   bool
	}{
		{version: "v6", threshold: 8, applied: false},
		{version: "v7", threshold: 4, applied: true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			signers := make([]*signing.Secp256k1Signer, 4)
			for i := range signers {
				signers[i] = testutil.MustGenerateKey(t)
			}
			group := testutil.MakeMultiSlotGroup(signers, []int{8, 3, 3, 2})
			config := types.SessionConfig{
				RefusalTimeout:   1,
				ExecutionTimeout: 1200,
				TokenPrice:       1,
				FeePerNonce:      5,
				VoteThreshold:    uint32(len(group)) / 2,
			}
			session, _, rig := unseededArmedSession(t, group, signers, config, 100000, 100,
				[]state.SMOption{state.WithStateRootAndProtocolVersion(tc.version)})
			rig.raise(t, session, 100)
			userSM := session.StateMachine()

			const executorSlot = 3
			id := sendUnreceiptedAtSlot(t, session, rig, len(group), executorSlot)
			require.Equal(t, signers[0].Address(), group[id%uint64(len(group))].ValidatorAddress)
			require.Equal(t, types.StatusPending, userSM.SnapshotState().Inferences[id].Status)
			require.Equal(t, uint32(8), userSM.VoteThreshold())
			require.Equal(t, tc.threshold, userSM.VoteThresholdFor(id))

			rec := userSM.SnapshotState().Inferences[id]
			rig.coverTimeout(t, session, headerStampMs(t, userSM, rec.StartedAtHeight, rec.StartedAtBlockHash), time.Second)

			hosts := make([]*InProcessClient, len(session.clients))
			signerOf := make(map[string]*signing.Secp256k1Signer, len(signers))
			for _, s := range signers {
				signerOf[s.Address()] = s
			}
			for i, c := range session.clients {
				hosts[i] = c.(noReceiptClient).HostClient.(*InProcessClient)
				session.clients[i] = &timeoutVoteClient{HostClient: c, mockTimeoutVerifier: &mockTimeoutVerifier{
					accept: true, signer: signerOf[group[i].ValidatorAddress], group: group, slotIdx: i,
				}}
			}

			ctx := context.Background()
			result, _, _ := session.VoteTimeout(ctx, id, time.Now().Add(-time.Hour), nil,
				types.TimeoutReason_TIMEOUT_REASON_REFUSED)
			require.LessOrEqual(t, result.Votes, 3, "only the three other addresses are asked")
			require.Equal(t, tc.applied, result.Accepted)
			require.Equal(t, tc.applied, result.Applied)

			want := types.StatusPending
			if tc.applied {
				want = types.StatusTimedOut
			}
			require.Equal(t, want, userSM.SnapshotState().Inferences[id].Status)
			// One physical host serves all slots of an address: slots 0, 8, 11 and 14.
			require.NoError(t, session.SyncHosts(ctx))
			for _, slot := range []int{0, 8, 11, 14} {
				rec, ok := hosts[slot].Host.SnapshotState().Inferences[id]
				require.True(t, ok, "host at slot %d", slot)
				require.Equal(t, want, rec.Status, "host at slot %d", slot)
			}

			// Settlement charges a refusal that was due but never applied in
			// full. It ages records against the floor four blocks back.
			reserved := userSM.SnapshotState().Inferences[id].ReservedCost
			require.NotZero(t, reserved)
			rig.raise(t, session, rig.height.Load()+5)
			require.NoError(t, session.Finalize(ctx))
			settled, ok := userSM.LookupSealedInference(id)
			if live, isLive := userSM.SnapshotState().Inferences[id]; isLive {
				settled, ok = *live, true
			}
			require.True(t, ok)
			if tc.applied {
				require.Equal(t, types.StatusTimedOut, settled.Status)
				require.Zero(t, settled.ActualCost)
			} else {
				require.Equal(t, types.StatusFinished, settled.Status)
				require.Equal(t, reserved, settled.ActualCost)
			}
		})
	}
}

// sendUnreceiptedAtSlot is sendUnreceiptedAtSlotOne for any executor slot.
func sendUnreceiptedAtSlot(t *testing.T, session *Session, rig *floorRig, slots int, slot uint64) uint64 {
	t.Helper()
	ctx := context.Background()
	for (session.Nonce()+1)%uint64(slots) != slot {
		require.NoError(t, session.sendDiffRound(ctx, nil, false))
	}
	id := session.Nonce() + 1
	for i, c := range session.clients {
		session.clients[i] = noReceiptClient{c}
	}
	_, err := session.SendInference(ctx, InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	})
	require.NoError(t, err)
	session.mu.Lock()
	session.clearPendingTxs()
	session.mu.Unlock()
	rig.raise(t, session, 100_000)
	return id
}
