package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/storage"
	"devshard/types"
)

// Test flow:
//  1. Resolve a challenge across snapshot restore and replay.
//  2. Seal the record and compare the resulting commitments.
func TestUsageChallengeResolutionAcrossSnapshotReplayAndSeal(t *testing.T) {
	for _, tt := range []struct {
		name       string
		voteCount  int
		closedByML bool
		want       types.InferenceStatus
	}{
		{"under threshold", 1, false, types.StatusFinished},
		{"over threshold", 3, false, types.StatusInvalidated},
		{"ML closed with CPU history", 3, true, types.StatusChallenged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := usageVoteDriver(t, false)
			id, rec := openUsageVote(t, d)
			votes := make([]*types.UsageChallengeVote, 0, tt.voteCount)
			for _, address := range rec.UsageChallengeQueue[:tt.voteCount] {
				votes = append(votes, signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, address), cpuViolation))
			}
			store := d.sm.inferenceStore
			for d.next() < storage.DiffPageMaxNonces {
				d.applyStore()
			}
			snapshot := usageChallengeSnapshot(t, d.sm)
			snapshotNonce := d.sm.LatestNonce()
			if tt.closedByML {
				d.applyStore(validationTx(t, d.hosts, "escrow-1", id, votes[0].VoterSlot, false))
			} else {
				d.applyStore(usageVoteTx(id, votes[0]))
			}
			require.Equal(t, uint64(storage.DiffPageMaxNonces), d.sm.LatestNonce())
			d.applyStore(usageVotesTx(id, tt.closedByML, votes...))

			replay := func(sm *StateMachine, from uint64, apply func(types.DiffRecord) ([]byte, error)) {
				t.Helper()
				require.NoError(t, storage.ReadDiffPages(store, "escrow-1", from, d.sm.LatestNonce(), func(page []types.DiffRecord) error {
					for _, record := range page {
						root, err := apply(record)
						require.NoError(t, err)
						require.Equal(t, record.StateHash, root)
					}
					return nil
				}))
				require.Equal(t, d.sm.ExportState(), sm.ExportState())
				require.Equal(t, d.sm.ExportCommittedEntries(), sm.ExportCommittedEntries())
			}
			freshStore := testutil.MustMemoryStore(t, "escrow-1", d.user.Address(), d.sm.Config(), testutil.MakeGroup(d.hosts), 1_000_000)
			fresh := newUsageChallengeReplica(t, d, freshStore)
			replay(fresh, 1, fresh.ApplyLocalPersistedRecord)
			restored := newUsageChallengeReplica(t, d, store)
			restoreUsageChallengeSnapshot(t, restored, snapshot)
			replay(restored, snapshotNonce+1, func(record types.DiffRecord) ([]byte, error) {
				return restored.ApplyDiff(record.Diff)
			})

			require.NoError(t, d.sm.SealInference(id))
			live, ok := d.sm.LookupSealedInference(id)
			require.True(t, ok)
			require.Equal(t, tt.want, live.Status)
			require.NoError(t, d.sm.RebuildSealedInferenceIndexFromRange(store, 1, d.sm.LatestNonce()))
			rebuilt, ok := d.sm.LookupSealedInference(id)
			require.True(t, ok)
			require.Equal(t, live, rebuilt)
		})
	}
}
