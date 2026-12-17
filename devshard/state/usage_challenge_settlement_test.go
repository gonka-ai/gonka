package state

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestUsageChallengeRefundPreservesExecutionCountersInSignedSettlement(t *testing.T) {
	d := usageVoteDriver(t, true)
	id, rec := openUsageVote(t, d)
	raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+540_000)
	snapshot := usageChallengeSnapshot(t, d.sm)
	group := d.sm.ExportState().Group

	// Both branches spend one nonce on the batch. The second vote is the
	// only difference that can carry the weight past the strict threshold.
	settle := func(second types.UsageChallengeOutcome) (*SettlementPayload, *types.EscrowState) {
		t.Helper()
		store := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), d.sm.Config(), group, 1_000_000)
		branch := *d
		branch.sm = newUsageChallengeReplica(t, d, store)
		restoreUsageChallengeSnapshot(t, branch.sm, snapshot)
		batch := usageVotesTx(id, false,
			signedUsageVote(t, &branch, id, rec, 0, cpuViolation),
			signedUsageVote(t, &branch, id, rec, 2, second))
		branch.applyStore(batch)
		resolved := branch.sm.ExportState()
		branch.applyStore(txFinalize())
		for range len(group) {
			branch.applyStore()
		}
		settled := branch.sm.ExportState()
		require.Equal(t, types.PhaseSettlement, settled.Phase)
		root, err := branch.sm.ComputeStateRoot()
		require.NoError(t, err)
		signed, err := proto.Marshal(&types.StateSignatureContent{
			EscrowId: settled.EscrowID, Nonce: settled.LatestNonce, StateRoot: root,
		})
		require.NoError(t, err)
		sigs := make(map[uint32][]byte)
		for slot, key := range branch.hosts {
			sig, err := key.Sign(signed)
			require.NoError(t, err)
			sigs[uint32(slot)] = sig
		}
		payload, err := BuildSettlement(settled.EscrowID, *settled, sigs, settled.LatestNonce)
		require.NoError(t, err)
		gotRoot, err := VerifySettlement(*payload, group, signing.NewSecp256k1Verifier(), settled.WarmKeys)
		require.NoError(t, err)
		require.Equal(t, root, gotRoot)
		return payload, resolved
	}

	paid, paidState := settle(cpuValid)
	refunded, refundedState := settle(cpuViolation)
	require.Positive(t, rec.ActualCost)
	require.Equal(t, types.StatusFinished, paidState.Inferences[id].Status)
	require.Equal(t, types.StatusInvalidated, refundedState.Inferences[id].Status)
	require.Equal(t, paidState.Balance+rec.ActualCost, refundedState.Balance)
	require.Equal(t, paid.Fees, refunded.Fees)
	require.Equal(t, paid.Nonce, refunded.Nonce)
	want := *paid.HostStats[rec.ExecutorSlot]
	want.Cost -= rec.ActualCost
	want.Invalid++
	require.Equal(t, want, *refunded.HostStats[rec.ExecutorSlot])
	for slot, stats := range paid.HostStats {
		if slot != rec.ExecutorSlot {
			require.Equal(t, stats, refunded.HostStats[slot])
		}
	}
}

func TestUsageChallengeLeavesTheFirstNegativeMLVoteOnTheV7Path(t *testing.T) {
	for _, positives := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d prior positive votes", positives), func(t *testing.T) {
			d := usageVoteDriver(t, false)
			id := startUsageChallengeInference(t, d, d.applyStore)
			d.applyStore(usageChallengeFinish(t, d, id))
			rec, live := d.sm.Inference(id)
			require.True(t, live)
			require.EqualValues(t, 2, d.sm.VoteThreshold())

			plainStore := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), d.sm.Config(), d.sm.ExportState().Group, 1_000_000)
			plain := *d
			plain.sm = newUsageChallengeReplica(t, d, plainStore)
			applied, err := d.sm.inferenceStore.GetDiffs("escrow-1", 1, d.sm.LatestNonce())
			require.NoError(t, err)
			for _, record := range applied {
				_, err := plain.sm.ApplyDiff(record.Diff)
				require.NoError(t, err)
				require.NoError(t, plainStore.AppendDiff("escrow-1", record))
			}
			plain.applyStore()
			d.applyStore(usageChallengeTx(id, streamUnbound))

			var verifiers []uint32
			for slot := range d.hosts {
				if uint32(slot) != rec.ExecutorSlot {
					verifiers = append(verifiers, uint32(slot))
				}
			}
			for i, slot := range verifiers[:positives+1] {
				tx := validationTx(t, d.hosts, "escrow-1", id, slot, i < positives)
				plain.applyStore(tx)
				d.applyStore(tx)
			}

			want := plain.sm.ExportState()
			got := d.sm.ExportState()
			dispute := got.Inferences[id]
			require.Equal(t, types.StatusChallenged, dispute.Status)
			require.EqualValues(t, positives, dispute.VotesValid)
			require.EqualValues(t, 1, dispute.VotesInvalid)
			require.Equal(t, closedML, dispute.UsageChallengeClosure)
			dispute.UsageChallenged = false
			dispute.UsageChallengeReason = 0
			dispute.UsageChallengeOpenedAtMs = 0
			dispute.UsageChallengeQueue = nil
			dispute.UsageChallengeClosure = 0
			require.Equal(t, want, got)
		})
	}
}
