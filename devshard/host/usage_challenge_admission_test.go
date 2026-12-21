package host

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/storage"
	"devshard/types"
)

type blockedChallengeLookup struct {
	*storage.Memory
	release chan struct{}
}

func (lookup *blockedChallengeLookup) LoadUsageChallengeVote(ctx context.Context, escrow string, id uint64) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-lookup.release:
		return lookup.Memory.LoadUsageChallengeVote(ctx, escrow, id)
	}
}

// Test flow:
//  1. Hold vote lookup for a request reporting the responding verifier as a failure.
//  2. Submit a concurrent valid request without the contradictory report and release lookup.
//  3. Require the invalid request alone to fail and the valid caller to receive its signed answer.
func TestVerifyUsageChallengeRetriesAdmissionWithCallerFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inference = 1
		fixture := newUsageTestFixture(t, inference, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		checker := fixture.host
		lookup := &blockedChallengeLookup{Memory: fixture.store, release: make(chan struct{})}
		checker.store = lookup
		address := checker.sm.SlotAddress(checker.PrimarySlot())
		require.NoError(t, checker.sm.CanVerifyUsageChallenge(inference, address, nil))
		report := &types.UsageChallengeRPCFailure{Address: address, Code: types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_INVALID_ARGUMENT}
		first := make(chan error, 1)
		go func() {
			_, err := checker.VerifyUsageChallenge(t.Context(), inference, nil, []*types.UsageChallengeRPCFailure{report})
			first <- err
		}()
		synctest.Wait()
		second := callUsageTestHost(checker, t.Context(), inference)
		synctest.Wait()
		close(lookup.release)
		require.ErrorIs(t, <-first, ErrUsageChallengeInvalidFailures)
		reply := <-second
		require.NoError(t, reply.err)
		signer, err := checker.sm.VerifyUsageChallengeVote(inference, reply.vote)
		require.NoError(t, err)
		require.Equal(t, address, signer)
	})
}

// Test flow:
//  1. Collect a signed CPU answer and include ML validation with finalization at the active cap.
//  2. Reject a duplicated finalization without advancing the prefix.
//  3. Deliver and retry valid finalization and history in one batch.
//  4. Compare separate deliveries, durable replay and adjacent claims queued in a single writer batch.
func TestHostCatchUpAppliesUsageHistoryAfterFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			maximumNonce  = 8
			finishedCount = 2
			inference     = 1
		)
		fixture := newUsageTestFixture(t, finishedCount, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		checker := fixture.host
		checker.maxNonce = devshard.StaticMaxNonce(maximumNonce)
		vote, err := checker.VerifyUsageChallenge(t.Context(), inference, nil, nil)
		require.NoError(t, err)
		prefix := checker.sm.LatestNonce()
		require.Equal(t, types.MaxActiveNonce(maximumNonce, len(checker.Group())), prefix+1)
		validation := &types.MsgValidation{
			InferenceId: inference, ValidatorSlot: checker.PrimarySlot(), EscrowId: usageTestEscrow, Valid: true,
		}
		validation.ProposerSig = testutil.SignProposerTx(t, fixture.warm, validation)
		decision := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: validation}}
		finalize := &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}
		history := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{
			InferenceId: inference, Votes: []*types.UsageChallengeVote{vote}, ClosedByMl: true,
		}}}
		finalizeDiff := testutil.SignDiff(t, fixture.user, usageTestEscrow, prefix+1, []*types.DevshardTx{decision, finalize})
		historyDiff := testutil.SignDiff(t, fixture.user, usageTestEscrow, finalizeDiff.Nonce+1, []*types.DevshardTx{history})
		deliver := func(diffs ...types.Diff) error {
			checker.mu.Lock()
			defer checker.mu.Unlock()
			_, err := checker.applyDiffsLocked(t.Context(), diffs)
			return err
		}
		initial := checker.sm.ExportState()
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, checker.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		invalid := testutil.SignDiff(t, fixture.user, usageTestEscrow, prefix+1, []*types.DevshardTx{decision, finalize, finalize})
		require.ErrorIs(t, deliver(invalid, historyDiff), types.ErrAlreadyFinalizing)
		require.Equal(t, prefix, checker.sm.LatestNonce())
		require.Equal(t, types.PhaseActive, checker.sm.Phase())
		batchError := deliver(finalizeDiff, historyDiff)
		if batchError != nil {
			require.ErrorIs(t, batchError, types.ErrNonceLimitExceeded)
			require.Equal(t, prefix, checker.sm.LatestNonce())
			require.NoError(t, deliver(finalizeDiff))
			require.NoError(t, deliver(historyDiff))
		}
		record, found := checker.sm.Inference(inference)
		require.True(t, found)
		require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED, record.UsageChallengeClosure)
		require.NoError(t, batchError)
		batched := checker.sm.ExportState()
		require.NoError(t, deliver(finalizeDiff, historyDiff))
		require.Equal(t, batched, checker.sm.ExportState())
		require.NoError(t, checker.sm.RestoreStateWithFloor(initial, floor))
		metadata, err := fixture.store.GetSessionMeta(usageTestEscrow)
		require.NoError(t, err)
		splitStore := storage.NewMemory()
		require.NoError(t, splitStore.CreateSession(storage.CreateSessionParams{
			EscrowID: metadata.EscrowID, EpochID: metadata.EpochID, Version: metadata.Version,
			CreatorAddr: metadata.CreatorAddr, Config: metadata.Config, Group: metadata.Group, InitialBalance: metadata.InitialBalance,
		}))
		checker.store = splitStore
		require.NoError(t, deliver(finalizeDiff))
		require.NoError(t, deliver(historyDiff))
		require.Equal(t, batched, checker.sm.ExportState())
		records, err := splitStore.GetDiffs(usageTestEscrow, finalizeDiff.Nonce, historyDiff.Nonce)
		require.NoError(t, err)
		require.Len(t, records, 2)
		require.NoError(t, checker.sm.RestoreStateWithFloor(initial, floor))
		checker.mu.Lock()
		err = checker.applyDurablePagesLocked(t.Context(), finalizeDiff.Nonce, historyDiff.Nonce, "reconcile", "reconcile_fast_forward", historyDiff.Nonce)
		checker.mu.Unlock()
		require.NoError(t, err)
		require.Equal(t, batched, checker.sm.ExportState())
		require.NoError(t, checker.sm.RestoreStateWithFloor(initial, floor))
		wires, err := splitStore.GetDiffWires(usageTestEscrow, finalizeDiff.Nonce, historyDiff.Nonce)
		require.NoError(t, err)
		require.Len(t, wires, 2)
		release := make(chan struct{})
		synctest.Wait()
		testBeforeTakeQueue = func() { <-release }
		defer func() {
			synctest.Wait()
			testBeforeTakeQueue = nil
		}()
		claim := func(wire types.DiffWire) <-chan error {
			done := make(chan error, 1)
			go func() {
				checker.mu.Lock()
				defer checker.mu.Unlock()
				_, err := checker.applyClaimedDiffsLocked(t.Context(), []types.DiffWire{wire}, nil)
				done <- err
			}()
			synctest.Wait()
			return done
		}
		lower := claim(wires[0])
		upper := claim(wires[1])
		checker.writer.mu.Lock()
		queued := len(checker.writer.queue)
		checker.writer.mu.Unlock()
		close(release)
		require.NoError(t, <-lower)
		require.NoError(t, <-upper)
		synctest.Wait()
		require.Equal(t, 2, queued)
		require.Equal(t, batched, checker.sm.ExportState())
		require.NoError(t, checker.sm.RestoreStateWithFloor(initial, floor))
		checker.store = nil
		require.NoError(t, deliver(finalizeDiff))
		require.NoError(t, deliver(historyDiff))
		require.Equal(t, batched, checker.sm.ExportState())
	})
}

// Test flow:
//  1. Restore a finished record awaiting a challenge and hold the first request before admission.
//  2. Supply the missing signed opening only on a second concurrent request.
//  3. Require the second request to apply its opening and receive the verified answer.
func TestVerifyUsageChallengeRetriesAdmissionWithCallerOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inference = 1
		fixture := newUsageTestFixture(t, inference, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		checker := fixture.host
		saved := checker.sm.ExportState()
		record := saved.Inferences[inference]
		record.UsageChallenged = false
		record.UsageChallengeOpenedAtMs = 0
		record.UsageChallengeOpenedAtNonce = 0
		record.UsageChallengeQueue = nil
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, checker.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		require.NoError(t, checker.sm.RestoreStateWithFloor(saved, floor))
		opening := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
			InferenceId: inference, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		}}}
		diff := testutil.SignDiff(t, fixture.user, usageTestEscrow, saved.LatestNonce+1, []*types.DevshardTx{opening})
		lookup := &blockedChallengeLookup{Memory: fixture.store, release: make(chan struct{})}
		checker.store = lookup
		first := callUsageTestHost(checker, t.Context(), inference)
		synctest.Wait()
		second := make(chan usageTestReply, 1)
		go func() {
			vote, err := checker.VerifyUsageChallenge(t.Context(), inference, []types.Diff{diff}, nil)
			second <- usageTestReply{vote: vote, err: err}
		}()
		synctest.Wait()
		close(lookup.release)
		require.ErrorIs(t, (<-first).err, ErrUsageChallengeNotAdmitted)
		reply := <-second
		require.NoError(t, reply.err)
		require.Equal(t, diff.Nonce, checker.sm.LatestNonce())
		signer, err := checker.sm.VerifyUsageChallengeVote(inference, reply.vote)
		require.NoError(t, err)
		require.Equal(t, checker.sm.SlotAddress(checker.PrimarySlot()), signer)
	})
}

// Test flow:
//  1. Hold lookup for a request with a gap and join it with an up-to-date caller.
//  2. Require only the first caller to fail and verify the second caller's signed reply.
func TestVerifyUsageChallengeRetriesAfterJoinedCatchUpGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inference = 1
		fixture := newUsageTestFixture(t, inference, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		checker := fixture.host
		lookup := &blockedChallengeLookup{Memory: fixture.store, release: make(chan struct{})}
		checker.store = lookup
		gap := testutil.SignDiff(t, fixture.user, usageTestEscrow, checker.sm.LatestNonce()+2, nil)
		first := make(chan error, 1)
		go func() {
			_, err := checker.VerifyUsageChallenge(t.Context(), inference, []types.Diff{gap}, nil)
			first <- err
		}()
		synctest.Wait()
		second := callUsageTestHost(checker, t.Context(), inference)
		synctest.Wait()
		close(lookup.release)
		require.ErrorIs(t, <-first, ErrUsageChallengeCatchUp)
		reply := <-second
		require.NoError(t, reply.err)
		address, err := checker.sm.VerifyUsageChallengeVote(inference, reply.vote)
		require.NoError(t, err)
		require.Equal(t, checker.sm.SlotAddress(checker.PrimarySlot()), address)
	})
}

// Test flow:
//  1. Put a completed CPU violation and its executor cost at the last eligible active nonce.
//  2. Deliver a group verdict and check the executor debit and user refund.
func TestHostUsageChallengeRefundAtActiveCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			inference = 1
			cost      = 30
		)
		fixture := newUsageTestFixture(t, inference, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{
				Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
				Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM,
			}, nil
		})
		checker := fixture.host
		vote, err := checker.VerifyUsageChallenge(t.Context(), inference, nil, nil)
		require.NoError(t, err)
		initial := checker.sm.ExportState()
		record := initial.Inferences[inference]
		record.ActualCost = cost
		record.UsageChallengeGroupAdmittedAtMs = record.UsageChallengeOpenedAtMs
		initial.HostStats[record.ExecutorSlot].Cost = cost
		initial.Balance -= cost
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, checker.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		require.NoError(t, checker.sm.RestoreStateWithFloor(initial, floor))
		capNonce := initial.LatestNonce + 1
		checker.maxNonce = devshard.StaticMaxNonce(capNonce + types.FinalizeNonceReserve(len(checker.Group())))
		batch := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{
			InferenceId: inference, Votes: []*types.UsageChallengeVote{vote},
		}}}
		diff := testutil.SignDiff(t, fixture.user, usageTestEscrow, capNonce, []*types.DevshardTx{batch})
		checker.ApplyCatchUpDiffs([]types.Diff{diff})
		final := checker.sm.ExportState()
		require.Equal(t, capNonce, final.LatestNonce)
		require.Equal(t, types.StatusInvalidated, final.Inferences[inference].Status)
		require.Zero(t, final.HostStats[record.ExecutorSlot].Cost)
		require.Equal(t, initial.Balance+cost-initial.Config.FeePerNonce, final.Balance)
	})
}

// Test flow:
//  1. Merge a legal last active nonce and a separate vote just beyond the cap.
//  2. Require the legal waiter alone to succeed and verify the stored prefix.
func TestHostActiveCapIsolatesAdjacentWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maximumNonce, finishedCount, inference = 8, 2, 1
		fixture := newUsageTestFixture(t, finishedCount, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		checker := fixture.host
		checker.maxNonce = devshard.StaticMaxNonce(maximumNonce)
		vote, err := checker.VerifyUsageChallenge(t.Context(), inference, nil, nil)
		require.NoError(t, err)
		active := types.MaxActiveNonce(maximumNonce, len(checker.Group()))
		require.Equal(t, checker.sm.LatestNonce()+1, active)
		first := testutil.SignDiff(t, fixture.user, usageTestEscrow, active, nil)
		transaction := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{InferenceId: inference, Vote: vote}}}
		second := testutil.SignDiff(t, fixture.user, usageTestEscrow, active+1, []*types.DevshardTx{transaction})
		lower := &diffWaiter{ctx: t.Context(), diffs: []types.Diff{first}}
		upper := &diffWaiter{ctx: t.Context(), diffs: []types.Diff{second}}
		checker.writeDiffBatch([]*diffWaiter{lower, upper})
		require.NoError(t, lower.err)
		require.ErrorIs(t, upper.err, types.ErrNonceLimitExceeded)
		require.Equal(t, active, checker.sm.LatestNonce())
		rows, err := fixture.store.GetDiffs(usageTestEscrow, active, active+1)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, active, rows[0].Nonce)
	})
}
