package host

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

const (
	usageTestEscrow = "usage-challenge"
	usageTestValid  = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID
)

type usageTestVerifier func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error)

func (check usageTestVerifier) CheckUsageChallenge(ctx context.Context, req devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
	return check(ctx, req)
}

func (usageTestVerifier) Validate(context.Context, devshard.ValidateRequest) (*devshard.ValidateResult, error) {
	return nil, errors.New("unexpected ML validation")
}

type usageTestFixture struct {
	host  *Host
	warm  *signing.Secp256k1Signer
	user  *signing.Secp256k1Signer
	store *storage.Memory
}

func newUsageTestFixture(t *testing.T, count int, check usageTestVerifier, next ...*signing.Secp256k1Signer) usageTestFixture {
	t.Helper()
	cold, warm, otherWarm := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	user, executor := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(append([]*signing.Secp256k1Signer{cold, cold, executor}, next...))
	queue := []string{cold.Address()}
	for _, signer := range next {
		queue = append(queue, signer.Address())
	}
	cfg := testutil.DefaultConfig(len(group))
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: usageTestEscrow, EpochID: 42, Version: "v7", CreatorAddr: user.Address(),
		Config: cfg, Group: group, InitialBalance: 10_000,
	}))
	sm, err := state.NewStateMachine(usageTestEscrow, cfg, group, 10_000, user.Address(),
		signing.NewSecp256k1Verifier(), store, state.WithStateRootAndProtocolVersion("v7"))
	require.NoError(t, err)

	saved := sm.ExportState()
	saved.LatestNonce = uint64(count) + 1
	saved.WarmKeys[0] = otherWarm.Address()
	saved.WarmKeys[1] = warm.Address()
	saved.HostStats[2].Assigned = uint64(count)
	for id := uint64(1); id <= uint64(count); id++ {
		saved.Inferences[id] = &types.InferenceRecord{
			Status: types.StatusFinished, ExecutorSlot: 2, Model: "llama",
			PromptHash: testutil.TestPromptHash[:], ResponseHash: make([]byte, 32),
			ServedHash: make([]byte, 32), InputTokens: 10, OutputTokens: 20,
			UsageChallenged: true, UsageChallengeOpenedAtMs: 1000, UsageChallengeOpenedAtNonce: saved.LatestNonce,
			UsageChallengeQueue: queue,
		}
	}
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, &types.FloorIndexProto{
		Entries: []*types.FloorIndexEntryProto{{Nonce: saved.LatestNonce, Height: 1, Hash: []byte{1}, TimeMs: 1000}},
	})
	require.NoError(t, err)
	require.NoError(t, sm.RestoreStateWithFloor(saved, floor))
	h, err := NewHost(sm, warm, stub.NewInferenceEngine(), usageTestEscrow, group, nil,
		WithValidator(check), WithStorage(store), WithEpochID(42))
	require.NoError(t, err)
	t.Cleanup(h.Close)
	return usageTestFixture{host: h, warm: warm, user: user, store: store}
}

type usageTestReply struct {
	vote *types.UsageChallengeVote
	err  error
}

func callUsageTestHost(h *Host, ctx context.Context, id uint64) <-chan usageTestReply {
	reply := make(chan usageTestReply, 1)
	go func() {
		vote, err := h.VerifyUsageChallenge(ctx, id, nil, nil)
		reply <- usageTestReply{vote, err}
	}()
	return reply
}

// Test flow:
//  1. Sign a vote and check the slot, state and mempool.
//  2. Close the dispute, recover the host and verify exact replay without another check.
func TestVerifyUsageChallengeReplaysAfterClosureAndHostRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan devshard.ValidateRequest, 2)
		fixture := newUsageTestFixture(t, 1, func(_ context.Context, req devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			requests <- req
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		require.Equal(t, map[uint32]bool{1: true}, fixture.host.SlotIDs())
		require.Equal(t, uint32(2), fixture.host.sm.AddressSlotCount(fixture.host.slotToAddr[1]))
		before := fixture.host.sm.ExportState()
		ctx := context.Background()
		vote, err := fixture.host.VerifyUsageChallenge(ctx, 1, nil, nil)
		require.NoError(t, err)
		req := <-requests
		require.Equal(t, uint64(1), req.InferenceID)
		require.Equal(t, usageTestEscrow, req.EscrowID)
		require.Equal(t, uint64(42), req.EpochID)
		require.Equal(t, uint64(20), req.OutputTokens)
		require.Equal(t, uint32(1), vote.VoterSlot)
		require.Equal(t, usageTestValid, vote.Outcome)
		address, err := fixture.host.sm.VerifyUsageChallengeVote(1, vote)
		require.NoError(t, err)
		require.Equal(t, fixture.host.slotToAddr[1], address)
		require.Equal(t, before, fixture.host.sm.ExportState())
		require.Empty(t, fixture.host.MempoolTxs())

		tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
			InferenceId: 1, Vote: vote,
		}}}
		diff := testutil.SignDiff(t, fixture.user, usageTestEscrow, fixture.host.sm.LatestNonce()+1, []*types.DevshardTx{tx})
		fixture.host.ApplyCatchUpDiffs([]types.Diff{diff})
		require.ErrorIs(t, fixture.host.sm.CanVerifyUsageChallenge(1, address, nil), types.ErrInvalidTransition)
		fixture.host.Close()
		recovered, err := NewHost(fixture.host.sm, fixture.warm, stub.NewInferenceEngine(), usageTestEscrow, fixture.host.Group(), nil, WithStorage(fixture.store), WithEpochID(42))
		require.NoError(t, err)
		t.Cleanup(recovered.Close)
		gap := testutil.SignDiff(t, fixture.user, usageTestEscrow, recovered.sm.LatestNonce()+2, nil)
		replay, err := recovered.VerifyUsageChallenge(ctx, 1, []types.Diff{gap}, nil)
		require.NoError(t, err)
		require.True(t, proto.Equal(vote, replay))
		require.Empty(t, requests)
	})
}

// Test flow:
//  1. Restore a multi-slot participant and try a foreign warm key.
//  2. Verify the accepted key signs for its original address weight.
func TestRecoveredUsageChallengeKeepsAddressWeightAndRejectsForeignWarmKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := usageTestVerifier(func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		fixture := newUsageTestFixture(t, 1, check)
		saved := fixture.host.sm.ExportState()
		group := fixture.host.Group()
		address := fixture.host.sm.SlotAddress(1)
		weight := fixture.host.sm.AddressSlotCount(address)
		require.EqualValues(t, 2, weight)
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, fixture.host.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		fixture.host.Close()

		sm, err := state.NewStateMachine(usageTestEscrow, saved.Config, group, 10_000, fixture.user.Address(),
			signing.NewSecp256k1Verifier(), fixture.store, state.WithStateRootAndProtocolVersion("v7"))
		require.NoError(t, err)
		require.NoError(t, sm.RestoreStateWithFloor(saved, floor))

		foreign := testutil.MustGenerateKey(t)
		rejected, err := NewHost(sm, foreign, stub.NewInferenceEngine(), usageTestEscrow, group, nil)
		require.ErrorIs(t, err, types.ErrHostNotInGroup)
		require.Nil(t, rejected)
		recovered, err := NewHost(sm, fixture.warm, stub.NewInferenceEngine(), usageTestEscrow, group, nil,
			WithValidator(check), WithStorage(fixture.store), WithEpochID(42))
		require.NoError(t, err)
		t.Cleanup(recovered.Close)
		require.Equal(t, map[uint32]bool{1: true}, recovered.SlotIDs())

		vote, err := recovered.VerifyUsageChallenge(t.Context(), 1, nil, nil)
		require.NoError(t, err)
		require.EqualValues(t, 1, vote.VoterSlot)
		gotAddress, err := sm.VerifyUsageChallengeVote(1, vote)
		require.NoError(t, err)
		require.Equal(t, address, gotAddress)
		require.Equal(t, weight, sm.AddressSlotCount(gotAddress))
	})
}

// Test flow:
//  1. Start two callers on one pending check and cancel the first.
//  2. Release the check and verify only the second caller receives the vote.
func TestVerifyUsageChallengeSharesWorkAfterFirstCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		finish := make(chan struct{})
		var calls atomic.Int32
		fixture := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-ctx.Done():
				return devshard.UsageChallengeResult{}, ctx.Err()
			case <-finish:
				return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		first := callUsageTestHost(fixture.host, ctx, 1)
		<-started
		second := callUsageTestHost(fixture.host, context.Background(), 1)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load(), "both callers must wait for one unfinished check")
		select {
		case reply := <-second:
			t.Fatalf("second caller returned before the shared check finished: %+v", reply)
		default:
		}
		cancel()
		canceled := <-first
		require.ErrorIs(t, canceled.err, context.Canceled)
		require.Nil(t, canceled.vote)
		close(finish)
		result := <-second
		require.NoError(t, result.err)
		require.Equal(t, usageTestValid, result.vote.Outcome)
		require.EqualValues(t, 1, calls.Load())
	})
}

// Test flow:
//  1. Hold a check while a replica stores its answer.
//  2. Release the check and compare its reply with the stored vote.
func TestVerifyUsageChallengeReturnsOtherReplicaStoredVote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		resume := make(chan struct{})
		fixture := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			close(started)
			select {
			case <-ctx.Done():
				return devshard.UsageChallengeResult{}, ctx.Err()
			case <-resume:
				return devshard.UsageChallengeResult{
					Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
					Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM,
				}, nil
			}
		})
		winner := usageTestVerifier(func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		replica, err := NewHost(fixture.host.sm, fixture.warm, stub.NewInferenceEngine(), usageTestEscrow, fixture.host.Group(), nil,
			WithValidator(winner), WithStorage(fixture.store), WithEpochID(42))
		require.NoError(t, err)
		t.Cleanup(replica.Close)
		ctx := context.Background()
		losingReply := callUsageTestHost(fixture.host, ctx, 1)
		<-started
		stored, err := replica.VerifyUsageChallenge(ctx, 1, nil, nil)
		require.NoError(t, err)
		require.Equal(t, usageTestValid, stored.Outcome)
		close(resume)
		result := <-losingReply
		require.NoError(t, result.err)
		require.True(t, proto.Equal(stored, result.vote))
	})
}

// Test flow:
//  1. Close the host with a check in progress.
//  2. Verify cancellation drains the check without persisting an answer.
func TestVerifyUsageChallengeCloseCancelsAndWaitsForCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		canceled := make(chan struct{})
		unwind := make(chan struct{})
		fixture := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			<-unwind
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		reply := callUsageTestHost(fixture.host, context.Background(), 1)
		<-started
		closed := make(chan struct{})
		go func() {
			fixture.host.Close()
			close(closed)
		}()
		<-canceled
		select {
		case <-closed:
			t.Error("host closed before CPU check unwound")
		default:
		}
		close(unwind)
		<-closed
		result := <-reply
		require.ErrorIs(t, result.err, context.Canceled)
		require.Nil(t, result.vote)
		data, err := fixture.store.LoadUsageChallengeVote(context.Background(), usageTestEscrow, 1)
		require.NoError(t, err)
		require.Nil(t, data)
	})
}

// Test flow:
//  1. Fill the host's outstanding check capacity.
//  2. Verify busy responses and cancel the pending checks.
func TestVerifyUsageChallengeCapsHeldChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, maxConcurrentAnswers)
		fixture := newUsageTestFixture(t, maxConcurrentAnswers, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			started <- struct{}{}
			<-ctx.Done()
			return devshard.UsageChallengeResult{}, ctx.Err()
		})
		release, err := fixture.host.TryHold(0, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		require.NoError(t, err)
		defer release(false)
		var replies []<-chan usageTestReply
		for id := uint64(1); id < maxConcurrentAnswers; id++ {
			replies = append(replies, callUsageTestHost(fixture.host, context.Background(), id))
		}
		for range maxConcurrentAnswers - 1 {
			<-started
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*usageChallengeReplyReserve)
		defer cancel()
		vote, err := fixture.host.VerifyUsageChallenge(ctx, maxConcurrentAnswers, nil, nil)
		require.ErrorIs(t, err, ErrAnswerBusy)
		require.Nil(t, vote)
		_, err = fixture.host.TryHold(0, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
		require.ErrorIs(t, err, ErrAnswerBusy)
		fixture.host.Close()
		for _, response := range replies {
			require.ErrorIs(t, (<-response).err, context.Canceled)
		}
	})
}

// Test flow:
//  1. Seal the record during an admitted check.
//  2. Verify the answer completes and replays after sealing.
func TestVerifyUsageChallengeFinishesAfterSealing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		resume := make(chan struct{})
		fixture := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			close(started)
			select {
			case <-ctx.Done():
				return devshard.UsageChallengeResult{}, ctx.Err()
			case <-resume:
				return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
			}
		})
		reply := callUsageTestHost(fixture.host, context.Background(), 1)
		<-started
		require.NoError(t, fixture.host.sm.SealInference(1))
		close(resume)
		result := <-reply
		require.NoError(t, result.err)
		require.Equal(t, usageTestValid, result.vote.Outcome)
		_, err := fixture.host.sm.VerifyUsageChallengeVote(1, result.vote)
		require.ErrorIs(t, err, types.ErrInferenceSealed)

		replay, err := fixture.host.VerifyUsageChallenge(context.Background(), 1, nil, nil)
		require.NoError(t, err)
		require.True(t, proto.Equal(result.vote, replay))
	})
}

// Test flow:
//  1. Retry a verifier failure with different amounts of time left.
//  2. Check the retry count and verify the host signs during the reply reserve.
func TestVerifyUsageChallengeRetryAndReplyReserve(t *testing.T) {
	for _, expires := range []bool{false, true} {
		name := "succeeds on retry"
		if expires {
			name = "cutoff signs verifier failure"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				fixture := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
					if calls.Add(1) == 1 {
						return devshard.UsageChallengeResult{}, errors.New("temporary verifier failure")
					}
					return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
				})
				start := time.Now()
				cutoff := start.Add(2 * validationCooldown)
				if expires {
					cutoff = start.Add(validationCooldown)
				}
				ctx, cancel := context.WithDeadline(context.Background(), cutoff.Add(usageChallengeReplyReserve))
				defer cancel()
				result := <-callUsageTestHost(fixture.host, ctx, 1)
				require.Equal(t, validationCooldown, time.Since(start))
				require.NoError(t, result.err)
				if expires {
					require.EqualValues(t, 1, calls.Load())
					require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, result.vote.Outcome)
					require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, result.vote.Reason)
				} else {
					require.EqualValues(t, 2, calls.Load())
					require.Equal(t, usageTestValid, result.vote.Outcome)
				}
			})
		})
	}

	t.Run("cutoff signs completed violation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fixture := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
				<-ctx.Done()
				return devshard.UsageChallengeResult{
					Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
					Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
				}, nil
			})
			cutoff := time.Now().Add(2 * validationCooldown)
			ctx, cancel := context.WithDeadline(t.Context(), cutoff.Add(usageChallengeReplyReserve))
			defer cancel()
			result := <-callUsageTestHost(fixture.host, ctx, 1)
			require.Equal(t, cutoff, time.Now())
			require.NoError(t, ctx.Err())
			require.NoError(t, result.err)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, result.vote.Outcome)
			require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, result.vote.Fault)
			address, err := fixture.host.sm.VerifyUsageChallengeVote(1, result.vote)
			require.NoError(t, err)
			require.Equal(t, fixture.host.sm.SlotAddress(1), address)
		})
	})
}

// Test flow:
//  1. Report a temporary render failure and advance through the cooldown.
//  2. Recover or expire at the cutoff and verify the host signs and replays the final result.
func TestVerifyUsageChallengeSignsTheRenderFailureAfterRetry(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		reason      types.UsageChallengeInconclusiveReason
		retryFailed bool
	}{
		{name: "busy recovers", reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY},
		{name: "backend failure recovers", reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED},
		{name: "busy expires", reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY, retryFailed: true},
		{name: "unavailable expires", reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_UNAVAILABLE, retryFailed: true},
		{name: "ambiguous refusal expires", reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS, retryFailed: true},
		{name: "backend failure expires", reason: types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, retryFailed: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const verifier = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER
				base := time.Now()
				cutoff := base.Add(2 * validationCooldown)
				var elapsed atomic.Int64
				var calls atomic.Int32
				fixture := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
					deadline, ok := ctx.Deadline()
					if !ok || !deadline.Equal(cutoff) {
						return devshard.UsageChallengeResult{}, errors.New("verifier lost its delivery reserve")
					}
					if calls.Add(1) == 1 {
						return devshard.UsageChallengeResult{Outcome: verifier, Reason: testCase.reason}, errors.New("temporary render failure")
					}
					if testCase.retryFailed {
						elapsed.Store(int64(2 * validationCooldown))
						return devshard.UsageChallengeResult{}, context.DeadlineExceeded
					}
					return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
				})
				fixture.host.answerNow = func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
				waits := make(chan time.Duration, 2)
				tick := make(chan time.Time, 1)
				fixture.host.answerAfter = func(duration time.Duration) <-chan time.Time {
					waits <- duration
					return tick
				}
				ctx, cancel := context.WithDeadline(context.Background(), cutoff.Add(usageChallengeReplyReserve))
				defer cancel()
				reply := callUsageTestHost(fixture.host, ctx, 1)
				require.Equal(t, validationCooldown, <-waits)
				elapsed.Store(int64(validationCooldown))
				tick <- base.Add(validationCooldown)
				result := <-reply
				require.NoError(t, result.err)
				require.EqualValues(t, 2, calls.Load())
				if testCase.retryFailed {
					require.Equal(t, verifier, result.vote.Outcome)
					require.Equal(t, testCase.reason, result.vote.Reason, "signed vote must retain the render failure at the cutoff")
				} else {
					require.Equal(t, usageTestValid, result.vote.Outcome)
					require.Zero(t, result.vote.Reason)
				}
				_, err := fixture.host.sm.VerifyUsageChallengeVote(1, result.vote)
				require.NoError(t, err)
				replay, err := fixture.host.VerifyUsageChallenge(ctx, 1, nil, nil)
				require.NoError(t, err)
				require.True(t, proto.Equal(result.vote, replay))
				require.EqualValues(t, 2, calls.Load())
			})
		})
	}
}

// Test flow:
//  1. Observe an executor outage, then obtain the payload but find the ML node busy.
//  2. Let the following attempt reach the cutoff with a wrapped deadline error.
//  3. Check that the signed and stored vote reports the render failure.
func TestVerifyUsageChallengeRenderFailureSupersedesAvailabilityRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inferenceID = 1
		const verifier = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER
		const busy = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY
		cutoff := time.Now().Add(3 * validationCooldown)
		var calls atomic.Int32
		f := newUsageTestFixture(t, inferenceID, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			deadline, ok := ctx.Deadline()
			if !ok || !deadline.Equal(cutoff) {
				return devshard.UsageChallengeResult{}, errors.New("verifier lost its delivery reserve")
			}
			switch calls.Add(1) {
			case 1:
				return devshard.UsageChallengeResult{}, &devshard.UsageChallengeRetryError{
					Cause: errors.New("executor unavailable"),
					CutoffResult: devshard.UsageChallengeResult{
						Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
						Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
					},
				}
			case 2:
				return devshard.UsageChallengeResult{Outcome: verifier, Reason: busy}, errors.New("ML node busy")
			default:
				<-ctx.Done()
				return devshard.UsageChallengeResult{}, fmt.Errorf("render retry interrupted: %w", ctx.Err())
			}
		})
		ctx, cancel := context.WithDeadline(t.Context(), cutoff.Add(usageChallengeReplyReserve))
		defer cancel()
		result := <-callUsageTestHost(f.host, ctx, inferenceID)
		require.Equal(t, cutoff, time.Now())
		require.NoError(t, ctx.Err())
		require.NoError(t, result.err)
		require.EqualValues(t, 3, calls.Load())
		require.Equal(t, verifier, result.vote.Outcome)
		require.Equal(t, busy, result.vote.Reason)
		require.Zero(t, result.vote.Fault)
		_, err := f.host.sm.VerifyUsageChallengeVote(inferenceID, result.vote)
		require.NoError(t, err)
		replay, err := f.host.VerifyUsageChallenge(ctx, inferenceID, nil, nil)
		require.NoError(t, err)
		require.True(t, proto.Equal(result.vote, replay))
		require.EqualValues(t, 3, calls.Load())
	})
}

// Test flow:
//  1. Fail catch-up and then admit a request with too little time to check.
//  2. Verify only the latter produces a stored signed answer.
func TestVerifyUsageChallengeRejectsCatchUpFailureAndSignsInsufficientTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		next := testutil.MustGenerateKey(t)
		fixture := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			calls.Add(1)
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		}, next)
		gap := testutil.SignDiff(t, fixture.user, usageTestEscrow, fixture.host.sm.LatestNonce()+2, nil)
		vote, err := fixture.host.VerifyUsageChallenge(context.Background(), 1, []types.Diff{gap}, nil)
		require.ErrorIs(t, err, ErrUsageChallengeCatchUp)
		require.Nil(t, vote)
		require.ErrorIs(t, fixture.host.sm.CanVerifyUsageChallenge(1, next.Address(), nil), types.ErrInvalidTransition)
		ctx, cancel := context.WithTimeout(context.Background(), usageChallengeReplyReserve/2)
		defer cancel()
		vote, err = fixture.host.VerifyUsageChallenge(ctx, 1, nil, nil)
		require.NoError(t, err)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, vote.Outcome)
		require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, vote.Reason)
		address, err := fixture.host.sm.VerifyUsageChallengeVote(1, vote)
		require.NoError(t, err)
		require.Equal(t, fixture.host.sm.SlotAddress(1), address)
		data, err := fixture.store.LoadUsageChallengeVote(t.Context(), usageTestEscrow, 1)
		require.NoError(t, err)
		stored := new(types.UsageChallengeVote)
		require.NoError(t, proto.Unmarshal(data, stored))
		require.True(t, proto.Equal(vote, stored))
		tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
			InferenceId: 1, Vote: vote,
		}}}
		diff := testutil.SignDiff(t, fixture.user, usageTestEscrow, fixture.host.sm.LatestNonce()+1, []*types.DevshardTx{tx})
		fixture.host.ApplyCatchUpDiffs([]types.Diff{diff})
		require.NoError(t, fixture.host.sm.CanVerifyUsageChallenge(1, next.Address(), nil))
		require.Zero(t, calls.Load())
	})
}

// Test flow:
//  1. Pass an expired context to verification.
//  2. Check that no work runs and no vote is stored.
func TestVerifyUsageChallengeExpiredContextDoesNotSign(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		fixture := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			calls.Add(1)
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		vote, err := fixture.host.VerifyUsageChallenge(ctx, 1, nil, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, vote)
		require.Zero(t, calls.Load())
		data, err := fixture.store.LoadUsageChallengeVote(t.Context(), usageTestEscrow, 1)
		require.NoError(t, err)
		require.Nil(t, data)
	})
}

// Test flow:
//  1. Try verification before applying the opening.
//  2. Apply the opening and confirm the host runs one check.
func TestVerifyUsageChallengeAdmitsAfterApplyingOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		fixture := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			calls.Add(1)
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		})
		saved := fixture.host.sm.ExportState()
		saved.Inferences[1].UsageChallenged = false
		saved.Inferences[1].UsageChallengeOpenedAtMs = 0
		saved.Inferences[1].UsageChallengeOpenedAtNonce = 0
		saved.Inferences[1].UsageChallengeQueue = nil
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, fixture.host.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		require.NoError(t, fixture.host.sm.RestoreStateWithFloor(saved, floor))

		ctx := context.Background()
		vote, err := fixture.host.VerifyUsageChallenge(ctx, 1, nil, nil)
		require.ErrorIs(t, err, ErrUsageChallengeNotAdmitted)
		require.Nil(t, vote)
		require.Zero(t, calls.Load())

		tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
			InferenceId: 1, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		}}}
		diff := testutil.SignDiff(t, fixture.user, usageTestEscrow, saved.LatestNonce+1, []*types.DevshardTx{tx})
		vote, err = fixture.host.VerifyUsageChallenge(ctx, 1, []types.Diff{diff}, nil)
		require.NoError(t, err)
		require.Equal(t, usageTestValid, vote.Outcome)
		require.EqualValues(t, 1, calls.Load())
	})
}
