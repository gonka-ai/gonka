package host

import (
	"context"
	"errors"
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
	h     *Host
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
			UsageChallenged: true, UsageChallengeOpenedAtMs: 1000,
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
	return usageTestFixture{h: h, warm: warm, user: user, store: store}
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

func awaitUsageTestValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("usage challenge test timed out")
		var zero T
		return zero
	}
}

func TestVerifyUsageChallengeReplaysAfterClosureAndHostRecovery(t *testing.T) {
	requests := make(chan devshard.ValidateRequest, 2)
	f := newUsageTestFixture(t, 1, func(_ context.Context, req devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		requests <- req
		return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
	})
	require.Equal(t, map[uint32]bool{1: true}, f.h.SlotIDs())
	require.Equal(t, uint32(2), f.h.sm.AddressSlotCount(f.h.slotToAddr[1]))
	before := f.h.sm.ExportState()
	ctx := context.Background()
	vote, err := f.h.VerifyUsageChallenge(ctx, 1, nil, nil)
	require.NoError(t, err)
	req := awaitUsageTestValue(t, requests)
	require.Equal(t, uint64(1), req.InferenceID)
	require.Equal(t, usageTestEscrow, req.EscrowID)
	require.Equal(t, uint64(42), req.EpochID)
	require.Equal(t, uint64(20), req.OutputTokens)
	require.Equal(t, uint32(1), vote.VoterSlot)
	require.Equal(t, usageTestValid, vote.Outcome)
	address, err := f.h.sm.VerifyUsageChallengeVote(1, vote)
	require.NoError(t, err)
	require.Equal(t, f.h.slotToAddr[1], address)
	require.Equal(t, before, f.h.sm.ExportState())
	require.Empty(t, f.h.MempoolTxs())

	tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
		InferenceId: 1, Vote: vote,
	}}}
	diff := testutil.SignDiff(t, f.user, usageTestEscrow, f.h.sm.LatestNonce()+1, []*types.DevshardTx{tx})
	f.h.ApplyCatchUpDiffs([]types.Diff{diff})
	require.ErrorIs(t, f.h.sm.CanVerifyUsageChallenge(1, address, nil), types.ErrInvalidTransition)
	f.h.Close()
	recovered, err := NewHost(f.h.sm, f.warm, stub.NewInferenceEngine(), usageTestEscrow, f.h.Group(), nil, WithStorage(f.store), WithEpochID(42))
	require.NoError(t, err)
	t.Cleanup(recovered.Close)
	gap := testutil.SignDiff(t, f.user, usageTestEscrow, recovered.sm.LatestNonce()+2, nil)
	replay, err := recovered.VerifyUsageChallenge(ctx, 1, []types.Diff{gap}, nil)
	require.NoError(t, err)
	require.True(t, proto.Equal(vote, replay))
	require.Empty(t, requests)
}

func TestRecoveredUsageChallengeKeepsAddressWeightAndRejectsForeignWarmKey(t *testing.T) {
	check := usageTestVerifier(func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
	})
	f := newUsageTestFixture(t, 1, check)
	saved := f.h.sm.ExportState()
	group := f.h.Group()
	address := f.h.sm.SlotAddress(1)
	weight := f.h.sm.AddressSlotCount(address)
	require.EqualValues(t, 2, weight)
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, f.h.sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	f.h.Close()

	sm, err := state.NewStateMachine(usageTestEscrow, saved.Config, group, 10_000, f.user.Address(),
		signing.NewSecp256k1Verifier(), f.store, state.WithStateRootAndProtocolVersion("v7"))
	require.NoError(t, err)
	require.NoError(t, sm.RestoreStateWithFloor(saved, floor))

	foreign := testutil.MustGenerateKey(t)
	rejected, err := NewHost(sm, foreign, stub.NewInferenceEngine(), usageTestEscrow, group, nil)
	require.ErrorIs(t, err, types.ErrHostNotInGroup)
	require.Nil(t, rejected)
	recovered, err := NewHost(sm, f.warm, stub.NewInferenceEngine(), usageTestEscrow, group, nil,
		WithValidator(check), WithStorage(f.store), WithEpochID(42))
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
}

func TestVerifyUsageChallengeSharesWorkAfterFirstCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		finish := make(chan struct{})
		var calls atomic.Int32
		f := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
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
		first := callUsageTestHost(f.h, ctx, 1)
		awaitUsageTestValue(t, started)
		second := callUsageTestHost(f.h, context.Background(), 1)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load(), "both callers must wait for one unfinished check")
		select {
		case reply := <-second:
			t.Fatalf("second caller returned before the shared check finished: %+v", reply)
		default:
		}
		cancel()
		canceled := awaitUsageTestValue(t, first)
		require.ErrorIs(t, canceled.err, context.Canceled)
		require.Nil(t, canceled.vote)
		close(finish)
		result := awaitUsageTestValue(t, second)
		require.NoError(t, result.err)
		require.Equal(t, usageTestValid, result.vote.Outcome)
		require.EqualValues(t, 1, calls.Load())
	})
}

func TestVerifyUsageChallengeReturnsOtherReplicaStoredVote(t *testing.T) {
	started := make(chan struct{})
	resume := make(chan struct{})
	f := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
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
	replica, err := NewHost(f.h.sm, f.warm, stub.NewInferenceEngine(), usageTestEscrow, f.h.Group(), nil,
		WithValidator(winner), WithStorage(f.store), WithEpochID(42))
	require.NoError(t, err)
	t.Cleanup(replica.Close)
	ctx := context.Background()
	losingReply := callUsageTestHost(f.h, ctx, 1)
	awaitUsageTestValue(t, started)
	stored, err := replica.VerifyUsageChallenge(ctx, 1, nil, nil)
	require.NoError(t, err)
	require.Equal(t, usageTestValid, stored.Outcome)
	close(resume)
	result := awaitUsageTestValue(t, losingReply)
	require.NoError(t, result.err)
	require.True(t, proto.Equal(stored, result.vote))
}

func TestVerifyUsageChallengeCloseCancelsAndWaitsForCheck(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	unwind := make(chan struct{})
	f := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		select {
		case <-unwind:
		case <-time.After(5 * time.Second):
		}
		return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
	})
	reply := callUsageTestHost(f.h, context.Background(), 1)
	awaitUsageTestValue(t, started)
	closed := make(chan struct{})
	go func() {
		f.h.Close()
		close(closed)
	}()
	awaitUsageTestValue(t, canceled)
	select {
	case <-closed:
		t.Error("host closed before CPU check unwound")
	default:
	}
	close(unwind)
	awaitUsageTestValue(t, closed)
	result := awaitUsageTestValue(t, reply)
	require.ErrorIs(t, result.err, context.Canceled)
	require.Nil(t, result.vote)
	data, err := f.store.LoadUsageChallengeVote(context.Background(), usageTestEscrow, 1)
	require.NoError(t, err)
	require.Nil(t, data)
}

func TestVerifyUsageChallengeCapsHeldChecks(t *testing.T) {
	started := make(chan struct{}, maxConcurrentAnswers)
	f := newUsageTestFixture(t, maxConcurrentAnswers, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return devshard.UsageChallengeResult{}, ctx.Err()
	})
	release, err := f.h.TryHold(0, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	defer release(false)
	var replies []<-chan usageTestReply
	for id := uint64(1); id < maxConcurrentAnswers; id++ {
		replies = append(replies, callUsageTestHost(f.h, context.Background(), id))
	}
	for range maxConcurrentAnswers - 1 {
		awaitUsageTestValue(t, started)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*usageChallengeReplyReserve)
	defer cancel()
	vote, err := f.h.VerifyUsageChallenge(ctx, maxConcurrentAnswers, nil, nil)
	require.ErrorIs(t, err, ErrAnswerBusy)
	require.Nil(t, vote)
	_, err = f.h.TryHold(0, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.ErrorIs(t, err, ErrAnswerBusy)
	f.h.Close()
	for _, response := range replies {
		require.ErrorIs(t, awaitUsageTestValue(t, response).err, context.Canceled)
	}
}

func TestVerifyUsageChallengeFinishesAfterSealing(t *testing.T) {
	started := make(chan struct{})
	resume := make(chan struct{})
	f := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		close(started)
		select {
		case <-ctx.Done():
			return devshard.UsageChallengeResult{}, ctx.Err()
		case <-resume:
			return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
		}
	})
	reply := callUsageTestHost(f.h, context.Background(), 1)
	awaitUsageTestValue(t, started)
	require.NoError(t, f.h.sm.SealInference(1))
	close(resume)
	result := awaitUsageTestValue(t, reply)
	require.NoError(t, result.err)
	require.Equal(t, usageTestValid, result.vote.Outcome)
	_, err := f.h.sm.VerifyUsageChallengeVote(1, result.vote)
	require.ErrorIs(t, err, types.ErrInferenceSealed)

	replay, err := f.h.VerifyUsageChallenge(context.Background(), 1, nil, nil)
	require.NoError(t, err)
	require.True(t, proto.Equal(result.vote, replay))
}

func TestVerifyUsageChallengeRetryAndReplyReserve(t *testing.T) {
	for _, expires := range []bool{false, true} {
		name := "succeeds on retry"
		if expires {
			name = "cutoff signs verifier failure"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			f := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
				if calls.Add(1) == 1 {
					return devshard.UsageChallengeResult{}, errors.New("temporary verifier failure")
				}
				return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
			})
			base := time.Now()
			var elapsed atomic.Int64
			f.h.answerNow = func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
			waits := make(chan time.Duration, 2)
			tick := make(chan time.Time, 1)
			f.h.answerAfter = func(duration time.Duration) <-chan time.Time {
				waits <- duration
				return tick
			}
			deadline := base.Add(2*validationCooldown + usageChallengeReplyReserve)
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			reply := callUsageTestHost(f.h, ctx, 1)
			require.Equal(t, validationCooldown, awaitUsageTestValue(t, waits))
			advance := validationCooldown
			if expires {
				advance = 2 * validationCooldown
			}
			elapsed.Store(int64(advance))
			tick <- base.Add(advance)
			result := awaitUsageTestValue(t, reply)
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
	}

	t.Run("cutoff signs completed violation", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		f := newUsageTestFixture(t, 1, func(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			close(started)
			select {
			case <-ctx.Done():
				return devshard.UsageChallengeResult{}, ctx.Err()
			case <-release:
				return devshard.UsageChallengeResult{
					Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
					Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
				}, nil
			}
		})
		base := time.Now()
		cutoff := base.Add(2 * validationCooldown)
		var elapsed atomic.Int64
		f.h.answerNow = func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
		ctx, cancel := context.WithDeadline(t.Context(), cutoff.Add(usageChallengeReplyReserve))
		defer cancel()
		reply := callUsageTestHost(f.h, ctx, 1)
		awaitUsageTestValue(t, started)
		elapsed.Store(int64(cutoff.Sub(base) + time.Nanosecond))
		close(release)
		result := awaitUsageTestValue(t, reply)
		require.NoError(t, ctx.Err())
		require.NoError(t, result.err)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, result.vote.Outcome)
		require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, result.vote.Fault)
		address, err := f.h.sm.VerifyUsageChallengeVote(1, result.vote)
		require.NoError(t, err)
		require.Equal(t, f.h.sm.SlotAddress(1), address)
	})
}

func TestVerifyUsageChallengeRejectsCatchUpFailureAndSignsInsufficientTime(t *testing.T) {
	var calls atomic.Int32
	next := testutil.MustGenerateKey(t)
	f := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		calls.Add(1)
		return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
	}, next)
	gap := testutil.SignDiff(t, f.user, usageTestEscrow, f.h.sm.LatestNonce()+2, nil)
	vote, err := f.h.VerifyUsageChallenge(context.Background(), 1, []types.Diff{gap}, nil)
	require.ErrorIs(t, err, ErrUsageChallengeCatchUp)
	require.Nil(t, vote)
	require.ErrorIs(t, f.h.sm.CanVerifyUsageChallenge(1, next.Address(), nil), types.ErrInvalidTransition)
	ctx, cancel := context.WithTimeout(context.Background(), usageChallengeReplyReserve/2)
	defer cancel()
	vote, err = f.h.VerifyUsageChallenge(ctx, 1, nil, nil)
	require.NoError(t, err)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, vote.Outcome)
	require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, vote.Reason)
	address, err := f.h.sm.VerifyUsageChallengeVote(1, vote)
	require.NoError(t, err)
	require.Equal(t, f.h.sm.SlotAddress(1), address)
	data, err := f.store.LoadUsageChallengeVote(t.Context(), usageTestEscrow, 1)
	require.NoError(t, err)
	stored := new(types.UsageChallengeVote)
	require.NoError(t, proto.Unmarshal(data, stored))
	require.True(t, proto.Equal(vote, stored))
	tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
		InferenceId: 1, Vote: vote,
	}}}
	diff := testutil.SignDiff(t, f.user, usageTestEscrow, f.h.sm.LatestNonce()+1, []*types.DevshardTx{tx})
	f.h.ApplyCatchUpDiffs([]types.Diff{diff})
	require.NoError(t, f.h.sm.CanVerifyUsageChallenge(1, next.Address(), nil))
	require.Zero(t, calls.Load())
}

func TestVerifyUsageChallengeExpiredContextDoesNotSign(t *testing.T) {
	var calls atomic.Int32
	f := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		calls.Add(1)
		return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
	})
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	vote, err := f.h.VerifyUsageChallenge(ctx, 1, nil, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, vote)
	require.Zero(t, calls.Load())
	data, err := f.store.LoadUsageChallengeVote(t.Context(), usageTestEscrow, 1)
	require.NoError(t, err)
	require.Nil(t, data)
}

func TestVerifyUsageChallengeAdmitsAfterApplyingOpening(t *testing.T) {
	var calls atomic.Int32
	f := newUsageTestFixture(t, 1, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
		calls.Add(1)
		return devshard.UsageChallengeResult{Outcome: usageTestValid}, nil
	})
	saved := f.h.sm.ExportState()
	saved.Inferences[1].UsageChallenged = false
	saved.Inferences[1].UsageChallengeOpenedAtMs = 0
	saved.Inferences[1].UsageChallengeQueue = nil
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, f.h.sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	require.NoError(t, f.h.sm.RestoreStateWithFloor(saved, floor))

	ctx := context.Background()
	vote, err := f.h.VerifyUsageChallenge(ctx, 1, nil, nil)
	require.ErrorIs(t, err, ErrUsageChallengeNotAdmitted)
	require.Nil(t, vote)
	require.Zero(t, calls.Load())

	tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
		InferenceId: 1, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
	}}}
	diff := testutil.SignDiff(t, f.user, usageTestEscrow, saved.LatestNonce+1, []*types.DevshardTx{tx})
	vote, err = f.h.VerifyUsageChallenge(ctx, 1, []types.Diff{diff}, nil)
	require.NoError(t, err)
	require.Equal(t, usageTestValid, vote.Outcome)
	require.EqualValues(t, 1, calls.Load())
}
