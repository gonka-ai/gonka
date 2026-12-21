package state

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Finish several inferences and seal one outside a diff to separate the snapshot and journal roots.
//  2. Choose a remaining inference whose two candidate roots select distinct queues.
//  3. Restore the same snapshot with and without the journal and replay the same signed opening.
//  4. Require both replicas to accept the committed post-state root.
func TestUsageChallengeReplaysSignedOpeningWithoutJournalHash(t *testing.T) {
	const (
		escrow         = "escrow-1"
		initialBalance = 1_000_000
		replayVersion  = "v7"
		hostCount      = 4
		candidateCount = 16
	)
	testKeys := make([]*signing.Secp256k1Signer, hostCount+1)
	for index := range testKeys {
		testKey, err := signing.SignerFromHex(fmt.Sprintf("%064x", index+1))
		require.NoError(t, err)
		testKeys[index] = testKey
	}
	driver := &floorDriver{t: t, user: testKeys[hostCount], hosts: testKeys[:hostCount]}
	driver.sm = newSMWithKeys(t, driver.user, driver.hosts, replayVersion, headertime.New(), 0)
	driver.raiseStored(usageChallengeFloorHeight, usageChallengeFloorHash, usageChallengeFloorTimeMs)
	var finished []uint64
	for range candidateCount + 1 {
		id := startUsageChallengeInference(t, driver, driver.applyStore)
		driver.applyStore(usageChallengeFinish(t, driver, id))
		finished = append(finished, id)
	}
	lastRoot, err := driver.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.NoError(t, driver.sm.SealInference(finished[0]))
	snapshotRoot, err := driver.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.NotEqual(t, lastRoot, snapshotRoot)
	group := testutil.MakeGroup(driver.hosts)
	var target uint64
	for _, id := range finished[1:] {
		record, found := driver.sm.Inference(id)
		require.True(t, found)
		journalQueue, err := usageChallengeQueue(lastRoot, id, group, record.ExecutorSlot)
		require.NoError(t, err)
		snapshotQueue, err := usageChallengeQueue(snapshotRoot, id, group, record.ExecutorSlot)
		require.NoError(t, err)
		if !slices.Equal(journalQueue, snapshotQueue) {
			target = id
			break
		}
	}
	require.Positive(t, target)
	snapshot := usageChallengeSnapshot(t, driver.sm)
	empty := testutil.MustMemoryStore(t, escrow, driver.user.Address(), driver.sm.Config(), group, initialBalance)
	complete := newUsageChallengeReplica(t, driver, driver.sm.inferenceStore)
	partial := newUsageChallengeReplica(t, driver, empty)
	restoreUsageChallengeSnapshot(t, complete, snapshot)
	restoreUsageChallengeSnapshot(t, partial, snapshot)
	nonce := driver.next()
	transactions := []*types.DevshardTx{usageChallengeTx(target, streamUnbound)}
	expected, err := driver.sm.ApplyLocal(nonce, transactions)
	require.NoError(t, err)
	opening := testutil.SignDiffWithRoot(t, driver.user, escrow, nonce, transactions, expected)
	for _, replica := range []*StateMachine{complete, partial} {
		actual, err := replica.ApplyDiff(opening)
		require.NoError(t, err)
		require.Equal(t, expected, actual)
	}
}

// Test flow:
//  1. Open a challenge and have the first verifier yield to the second.
//  2. Alter the queue and yield in the record returned by GetInference.
//  3. Require the next verifier, committed root and live record to remain unchanged.
func TestUsageChallengeGetInferenceIsolatesQueueAndYields(t *testing.T) {
	driver := usageVoteDriver(t, false)
	id, record := openUsageVote(t, driver)
	first, second := record.UsageChallengeQueue[0], record.UsageChallengeQueue[1]
	vote := signedUsageVote(t, driver, id, record, usageVoteSlot(t, driver, first), cpuVerifier)
	driver.applyStore(usageVoteTx(id, vote))
	require.NoError(t, driver.sm.CanVerifyUsageChallenge(id, second, nil))
	before, found := driver.sm.Inference(id)
	require.True(t, found)
	root, err := driver.sm.ComputeStateRoot()
	require.NoError(t, err)
	returned, found := driver.sm.GetInference(id)
	require.True(t, found)
	returned.UsageChallengeQueue[1] = "changed verifier"
	returned.UsageChallengeYields[0].Address = "changed yield"
	after, found := driver.sm.Inference(id)
	require.True(t, found)
	current, err := driver.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, current)
	require.Equal(t, before, after)
	require.NoError(t, driver.sm.CanVerifyUsageChallenge(id, second, nil))
}

// Test flow:
//  1. Seal a finished record and export a snapshot with the last applied root.
//  2. Reject a journal mismatch on the last diff root.
//  3. Check the failed restore did not install the snapshot.
func TestUsageChallengeRejectsAmbiguousSealedSnapshot(t *testing.T) {
	driver := usageVoteDriver(t, false)
	id, _ := openUsageVote(t, driver)
	require.NoError(t, driver.sm.SealInference(id))
	snapshot := driver.sm.ExportState()
	require.NotEmpty(t, snapshot.LastDiffRoot)
	snapshot.LastDiffRoot[0] ^= 1
	complete := newUsageChallengeReplica(t, driver, driver.sm.inferenceStore)
	require.ErrorContains(t, complete.RestoreState(snapshot), "disagree on last diff root")
	require.Zero(t, complete.LatestNonce())
}
