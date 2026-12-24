package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"common/chain"
	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
)

// --- stubs ---

type stubStaleLeaseStore struct {
	acquireFn      func(ctx context.Context, escrowId string, owner storage.LeaseOwner, ttl time.Duration) (uint64, uint64, error)
	setResultFn    func(ctx context.Context, escrowId string, inferenceId, epochId uint64, status storage.LeaseStatus, owner storage.LeaseOwner) error
	ownsFn         func(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) (bool, error)
	releaseFn      func(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) error
	setResultCalls []string
	releaseCalls   []string
}

func (s *stubStaleLeaseStore) AcquireOneStale(ctx context.Context, escrowId string, owner storage.LeaseOwner, ttl time.Duration) (uint64, uint64, error) {
	return s.acquireFn(ctx, escrowId, owner, ttl)
}

func (s *stubStaleLeaseStore) AcquireOneStaleAmong(context.Context, string, uint64, []uint64, storage.LeaseOwner, time.Duration) (uint64, uint64, error) {
	return 0, 0, nil
}

func (s *stubStaleLeaseStore) SetResult(ctx context.Context, escrowId string, inferenceId, epochId uint64, status storage.LeaseStatus, owner storage.LeaseOwner) error {
	s.setResultCalls = append(s.setResultCalls, fmt.Sprintf("%s/%d/%d/%s", escrowId, inferenceId, epochId, status))
	if s.setResultFn != nil {
		return s.setResultFn(ctx, escrowId, inferenceId, epochId, status, owner)
	}
	return nil
}

func (s *stubStaleLeaseStore) OwnsPendingLease(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) (bool, error) {
	if s.ownsFn != nil {
		return s.ownsFn(ctx, escrowId, inferenceId, epochId, owner)
	}
	return true, nil
}

func (s *stubStaleLeaseStore) Release(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) error {
	s.releaseCalls = append(s.releaseCalls, fmt.Sprintf("%s/%d/%d/%s", escrowId, inferenceId, epochId, owner.Address))
	if s.releaseFn != nil {
		return s.releaseFn(ctx, escrowId, inferenceId, epochId, owner)
	}
	return nil
}

type stubSessionManager struct {
	ids       []string
	snap      hostSnap
	snapFn    func() (hostSnap, bool)
	snapCalls int
}

func (s *stubSessionManager) ActiveEscrowIDs() []string { return s.ids }
func (s *stubSessionManager) hostSnapshot(_ string) (hostSnap, bool) {
	s.snapCalls++
	if s.snapFn != nil {
		return s.snapFn()
	}
	if s.snap == nil {
		return nil, false
	}
	return s.snap, true
}

type stubHostSnap struct {
	state types.EscrowState
	group []types.SlotAssignment
}

func (s *stubHostSnap) SnapshotState() types.EscrowState { return s.state }
func (s *stubHostSnap) Group() []types.SlotAssignment    { return s.group }

type stubEngine struct {
	validateFn func(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error)
	calls      int
}

func (s *stubEngine) Validate(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	s.calls++
	if s.validateFn != nil {
		return s.validateFn(ctx, req)
	}
	return &devshardpkg.ValidateResult{Valid: true}, nil
}

func inferenceSnap(id uint64, status types.InferenceStatus) *stubHostSnap {
	return &stubHostSnap{
		state: types.EscrowState{
			Inferences: map[uint64]*types.InferenceRecord{
				id: {
					Status:       status,
					ExecutorSlot: 2,
					Model:        "llama-3",
					PromptHash:   []byte("ph"),
					ResponseHash: []byte("rh"),
					InputTokens:  100,
					OutputTokens: 50,
				},
			},
		},
		group: []types.SlotAssignment{
			{SlotID: 2, ValidatorAddress: "executor-addr"},
		},
	}
}

func retryOwner(addr string) storage.LeaseOwner {
	return storage.LeaseOwner{Address: addr, InstanceID: addr, Hostname: "host-" + addr}
}

func newTestValidationRetryLoop(leases *stubStaleLeaseStore, snap hostSnap, inner *stubEngine) *ValidationRetryLoop {
	return &ValidationRetryLoop{
		leases:   leases,
		inner:    inner,
		manager:  &stubSessionManager{snap: snap},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
		interval: DefaultValidationRetryInterval,
	}
}

// --- lookupValidateTarget tests ---

func TestLookupValidateTarget_InferenceNotFound(t *testing.T) {
	h := &stubHostSnap{
		state: types.EscrowState{Inferences: map[uint64]*types.InferenceRecord{}},
	}
	_, status, found := lookupValidateTarget(h, "escrow-1", 99, 0)
	assert.False(t, found)
	assert.Equal(t, types.InferenceStatus(0), status)
}

func TestLookupValidateTarget_ReportsStatus(t *testing.T) {
	h := inferenceSnap(10, types.StatusPending)
	req, status, found := lookupValidateTarget(h, "escrow-1", 10, 5)
	require.True(t, found)
	assert.Equal(t, types.StatusPending, status)
	assert.Equal(t, uint64(10), req.InferenceID)
	assert.Equal(t, uint64(5), req.EpochID)
}

func TestLookupValidateTarget_HappyPath(t *testing.T) {
	h := inferenceSnap(7, types.StatusFinished)
	req, status, found := lookupValidateTarget(h, "escrow-1", 7, 3)
	require.True(t, found)
	assert.Equal(t, types.StatusFinished, status)
	assert.Equal(t, uint64(7), req.InferenceID)
	assert.Equal(t, "escrow-1", req.EscrowID)
	assert.Equal(t, "llama-3", req.Model)
	assert.Equal(t, []byte("ph"), req.PromptHash)
	assert.Equal(t, []byte("rh"), req.ResponseHash)
	assert.Equal(t, uint64(100), req.InputTokens)
	assert.Equal(t, uint64(50), req.OutputTokens)
	assert.Equal(t, "executor-addr", req.ExecutorAddress)
}

// --- retryStaleValidationsForEscrow tests ---

func TestRetryStaleValidationsForEscrow_NoStaleLeases(t *testing.T) {
	calls := 0
	leases := &stubStaleLeaseStore{
		acquireFn: func(_ context.Context, _ string, _ storage.LeaseOwner, _ time.Duration) (uint64, uint64, error) {
			calls++
			return 0, 0, nil // no stale leases
		},
	}
	rl := &ValidationRetryLoop{
		leases:   leases,
		manager:  &stubSessionManager{snap: inferenceSnap(1, types.StatusFinished)},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
		interval: DefaultValidationRetryInterval,
	}
	rl.retryStaleValidationsForEscrow(context.Background(), "escrow-1")
	assert.Equal(t, 1, calls, "should call AcquireOneStale once and stop")
}

func TestRetryStaleValidationsForEscrow_AcquireError_Stops(t *testing.T) {
	calls := 0
	leases := &stubStaleLeaseStore{
		acquireFn: func(_ context.Context, _ string, _ storage.LeaseOwner, _ time.Duration) (uint64, uint64, error) {
			calls++
			return 0, 0, errors.New("db error")
		},
	}
	rl := &ValidationRetryLoop{
		leases:   leases,
		manager:  &stubSessionManager{snap: inferenceSnap(1, types.StatusFinished)},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}
	rl.retryStaleValidationsForEscrow(context.Background(), "escrow-1")
	assert.Equal(t, 1, calls, "should stop after first error")
}

func TestRetryStaleValidationsForEscrow_LeaseFromPreviousEpochIsSkipped(t *testing.T) {
	callCount := 0
	leases := &stubStaleLeaseStore{
		acquireFn: func(_ context.Context, _ string, _ storage.LeaseOwner, _ time.Duration) (uint64, uint64, error) {
			callCount++
			if callCount == 1 {
				return 1, 10, nil
			}
			return 0, 0, nil
		},
	}
	phase := new(chain.Phase)
	phase.SetEpoch(12)
	rl := &ValidationRetryLoop{
		leases:   leases,
		manager:  &stubSessionManager{snap: inferenceSnap(1, types.StatusFinished)},
		phase:    phase,
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}

	rl.retryStaleValidationsForEscrow(context.Background(), "escrow-1")

	assert.Equal(t, 2, callCount)
	require.Len(t, leases.setResultCalls, 1)
	assert.Equal(t, "escrow-1/1/10/skipped", leases.setResultCalls[0])
}

// The phase reaches lease epoch+1 at poc_start while escrows of the lease
// epoch still serve until set_new_validators, so their stale leases are
// still validated there.
func TestRetryStaleValidationsForEscrow_LeaseAtPhaseEpochPlusOneIsValidated(t *testing.T) {
	callCount := 0
	leases := &stubStaleLeaseStore{
		acquireFn: func(_ context.Context, _ string, _ storage.LeaseOwner, _ time.Duration) (uint64, uint64, error) {
			callCount++
			if callCount == 1 {
				return 7, 10, nil
			}
			return 0, 0, nil
		},
	}
	inner := &stubEngine{
		validateFn: func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
			return nil, errors.New("local ml 503")
		},
	}
	rl := newTestValidationRetryLoop(leases, inferenceSnap(7, types.StatusFinished), inner)
	phase := new(chain.Phase)
	phase.SetEpoch(11)
	rl.phase = phase

	rl.retryStaleValidationsForEscrow(context.Background(), "escrow-1")

	assert.Equal(t, 1, inner.calls, "lease of epoch 10 must be validated at phase 11")
	assert.NotContains(t, leases.setResultCalls, "escrow-1/7/10/skipped")
}

func TestRetryStaleValidationsForEscrow_SessionNotLoaded_DoesNotClaim(t *testing.T) {
	calls := 0
	leases := &stubStaleLeaseStore{
		acquireFn: func(_ context.Context, _ string, _ storage.LeaseOwner, _ time.Duration) (uint64, uint64, error) {
			calls++
			return 1, 3, nil
		},
	}
	rl := &ValidationRetryLoop{
		leases:   leases,
		manager:  &stubSessionManager{},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}
	rl.retryStaleValidationsForEscrow(context.Background(), "escrow-1")
	assert.Equal(t, 0, calls, "must not AcquireOneStale when the session is not loaded")
	require.Empty(t, leases.releaseCalls)
	require.Empty(t, leases.setResultCalls)
}

func TestRetryStaleValidation_SessionNotLoaded_Releases(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	rl := newTestValidationRetryLoop(leases, nil, &stubEngine{})

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 7, 3)
	require.ErrorContains(t, err, "not loaded")
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls)
	require.Empty(t, leases.setResultCalls, "must not mark skipped; that row would be permanently unacquirable")
}

func TestRetryStaleValidationsForEscrow_SessionUnloadsAfterClaim_Releases(t *testing.T) {
	callCount := 0
	leases := &stubStaleLeaseStore{
		acquireFn: func(_ context.Context, _ string, _ storage.LeaseOwner, _ time.Duration) (uint64, uint64, error) {
			callCount++
			if callCount == 1 {
				return 7, 3, nil
			}
			return 0, 0, nil
		},
	}
	mgr := &stubSessionManager{}
	mgr.snapFn = func() (hostSnap, bool) {
		// First hostSnapshot is the pre-claim check; after AcquireOneStale the
		// session is gone (settlement / epoch eviction).
		if mgr.snapCalls == 1 {
			return inferenceSnap(7, types.StatusFinished), true
		}
		return nil, false
	}
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    &stubEngine{},
		manager:  mgr,
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}
	rl.retryStaleValidationsForEscrow(context.Background(), "escrow-1")

	assert.Equal(t, 1, callCount, "loop must stop after the session unloads")
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls)
	require.Empty(t, leases.setResultCalls)
}

func TestRetryStaleValidationsForEscrow_ChallengedReleasesAndContinues(t *testing.T) {
	callCount := 0
	leases := &stubStaleLeaseStore{
		acquireFn: func(_ context.Context, _ string, _ storage.LeaseOwner, _ time.Duration) (uint64, uint64, error) {
			callCount++
			if callCount == 1 {
				return 7, 3, nil
			}
			return 0, 0, nil
		},
	}
	inner := &stubEngine{}
	rl := newTestValidationRetryLoop(leases, inferenceSnap(7, types.StatusChallenged), inner)
	rl.retryStaleValidationsForEscrow(context.Background(), "escrow-1")

	assert.Equal(t, 2, callCount)
	assert.Equal(t, 0, inner.calls, "retry loop must not validate challenged inferences")
	require.Empty(t, leases.setResultCalls, "challenged must not be marked skipped")
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls)
}

func TestRetryStaleValidation_Challenged_ReleasesWithoutSubmit(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	inner := &stubEngine{}
	rl := newTestValidationRetryLoop(leases, inferenceSnap(7, types.StatusChallenged), inner)

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 7, 3)
	require.NoError(t, err)
	assert.Equal(t, 0, inner.calls)
	require.Empty(t, leases.setResultCalls)
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls)
}

func TestRetryStaleValidation_TerminalOrAbsent_Skipped(t *testing.T) {
	tests := []struct {
		name string
		snap hostSnap
	}{
		{name: "absent", snap: &stubHostSnap{state: types.EscrowState{Inferences: map[uint64]*types.InferenceRecord{}}}},
		{name: "pending", snap: inferenceSnap(7, types.StatusPending)},
		{name: "validated", snap: inferenceSnap(7, types.StatusValidated)},
		{name: "invalidated", snap: inferenceSnap(7, types.StatusInvalidated)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leases := &stubStaleLeaseStore{}
			inner := &stubEngine{}
			rl := newTestValidationRetryLoop(leases, tt.snap, inner)
			err := rl.retryStaleValidation(context.Background(), "escrow-1", 7, 3)
			require.NoError(t, err)
			assert.Equal(t, 0, inner.calls)
			require.Empty(t, leases.releaseCalls)
			require.Equal(t, []string{"escrow-1/7/3/skipped"}, leases.setResultCalls)
		})
	}
}

func TestRetryStaleValidation_ValidateError_Releases(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	inner := &stubEngine{
		validateFn: func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
			return nil, errors.New("local ml 503")
		},
	}
	rl := newTestValidationRetryLoop(leases, inferenceSnap(7, types.StatusFinished), inner)

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 7, 3)
	require.Error(t, err)
	assert.Equal(t, 1, inner.calls)
	require.Empty(t, leases.setResultCalls)
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls)
}

func TestRetryStaleValidation_Canceled_Releases(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	inner := &stubEngine{
		validateFn: func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
			return nil, context.Canceled
		},
	}
	rl := newTestValidationRetryLoop(leases, inferenceSnap(7, types.StatusFinished), inner)

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 7, 3)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, inner.calls)
	require.Empty(t, leases.setResultCalls)
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls,
		"canceled Validate must free the row so a sibling can re-acquire")
}

func TestRetryStaleValidation_Canceled_SessionNotLoaded_Releases(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	rl := newTestValidationRetryLoop(leases, nil, &stubEngine{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := rl.retryStaleValidation(ctx, "escrow-1", 7, 3)
	require.ErrorContains(t, err, "not loaded")
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls,
		"shutdown with no session must free a claimed row")
	require.Empty(t, leases.setResultCalls)
}

// Test flow:
//  1. Let a lease of another owner run out on a fake clock, and fail the first retry.
//  2. Assert the row is free, let the hot path take it and run out too, and retry again.
//  3. Assert the second retry publishes a valid vote and the lease is no longer pending.
func TestRetryStaleValidationsForEscrow_TransientErrorReleaseThenHotPathReacquireSubmits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFinishedRetryHost(t)
		leases := storage.NewMemory()
		ctx := context.Background()
		require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))

		validateCalls := 0
		inner := &stubEngine{
			validateFn: func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
				validateCalls++
				if validateCalls == 1 {
					return nil, errors.New("local ml 503")
				}
				return &devshardpkg.ValidateResult{Valid: true}, nil
			},
		}
		rl := &ValidationRetryLoop{
			leases:   leases,
			inner:    inner,
			manager:  &stubSessionManager{snap: h},
			owner:    retryOwner("addr"),
			leaseTTL: 50 * time.Millisecond,
		}

		time.Sleep(60 * time.Millisecond)
		rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

		assert.Equal(t, 1, inner.calls)
		require.False(t, ownsMemoryLease(ctx, t, leases, "escrow-1", 1, 3, "addr"),
			"release deletes the stale row; retry must not immediately reacquire it")

		won, err := leases.Acquire(ctx, "escrow-1", 1, 3, retryOwner("hot-path"))
		require.NoError(t, err)
		require.True(t, won, "hot path should be able to recreate the released lease")

		time.Sleep(60 * time.Millisecond)
		rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

		assert.Equal(t, 2, inner.calls)
		owned, err := leases.OwnsPendingLease(ctx, "escrow-1", 1, 3, retryOwner("addr"))
		require.NoError(t, err)
		require.False(t, owned, "submitted lease must no longer be pending")

		var found bool
		for _, tx := range h.HostMempool().Txs() {
			if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
				found = true
				assert.True(t, v.Valid)
			}
		}
		require.True(t, found, "second retry should publish MsgValidation")
	})
}

// Test flow:
//  1. Let a lease run out on a fake clock and retry it, which puts a vote into the host's mempool.
//  2. Let the submitted lease run out too and retry again.
//  3. Assert the inference was validated once and its vote is still there.
func TestRetryStaleValidationsForEscrow_StaleSubmittedWithLocalMempoolDoesNotRevalidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFinishedRetryHost(t)
		leases := storage.NewMemory()
		ctx := context.Background()
		require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))

		inner := &stubEngine{}
		rl := &ValidationRetryLoop{
			leases:   leases,
			inner:    inner,
			manager:  &stubSessionManager{snap: h},
			owner:    retryOwner("addr"),
			leaseTTL: 50 * time.Millisecond,
		}

		time.Sleep(60 * time.Millisecond)
		rl.retryStaleValidationsForEscrow(ctx, "escrow-1")
		require.Equal(t, 1, inner.calls)
		require.True(t, hasValidationTx(h.MempoolTxs(), 1))

		time.Sleep(60 * time.Millisecond)
		rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

		require.Equal(t, 1, inner.calls, "local mempool already has the submitted validation")
		require.True(t, hasValidationTx(h.MempoolTxs(), 1))
	})
}

// Test flow:
//  1. Apply a diff with this host's vote, and let its submitted lease run out on a fake clock.
//  2. Assert a retry neither validates nor publishes again.
func TestRetryStaleValidationsForEscrow_StaleSubmittedAlreadyAppliedDoesNotRepublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, hosts, user := newFinishedRetryHostWithSigners(t)
		ctx := context.Background()
		validatorSlot := h.PrimarySlot()
		validationMsg := &types.MsgValidation{
			InferenceId:   1,
			ValidatorSlot: validatorSlot,
			Valid:         true,
			EscrowId:      "escrow-1",
		}
		validationMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], validationMsg)
		validationDiff := testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{
			{Tx: &types.DevshardTx_Validation{Validation: validationMsg}},
		})
		_, err := h.HandleRequest(ctx, host.HostRequest{Diffs: []types.Diff{validationDiff}})
		require.NoError(t, err)
		require.True(t, h.SnapshotState().Inferences[1].ValidatedBy.IsSet(validatorSlot))

		leases := storage.NewMemory()
		require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))
		require.NoError(t, leases.SetResult(ctx, "escrow-1", 1, 3, storage.LeaseStatusSubmitted, retryOwner("old-owner")))
		inner := &stubEngine{}
		rl := &ValidationRetryLoop{
			leases:   leases,
			inner:    inner,
			manager:  &stubSessionManager{snap: h},
			owner:    retryOwner("addr"),
			leaseTTL: 50 * time.Millisecond,
		}

		time.Sleep(60 * time.Millisecond)
		rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

		require.Equal(t, 0, inner.calls, "durably applied validation must not be revalidated")
		require.False(t, hasValidationTx(h.MempoolTxs(), 1))
	})
}

func TestRetryStaleValidation_OwnershipLostAfterValidate_DoesNotSubmit(t *testing.T) {
	h := newFinishedRetryHost(t)
	leases := &stubStaleLeaseStore{
		ownsFn: func(_ context.Context, _ string, _, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return false, nil
		},
	}
	inner := &stubEngine{}
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    inner,
		manager:  &stubSessionManager{snap: h},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 1, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, inner.calls)
	require.Empty(t, leases.releaseCalls, "lost ownership means this instance no longer owns a row to release")
	require.Empty(t, leases.setResultCalls, "lost ownership must not be marked submitted")
	for _, tx := range h.HostMempool().Txs() {
		require.Nil(t, tx.GetValidation(), "must not publish MsgValidation after ownership is lost")
	}
}

func TestRetryStaleValidation_SetResultLeaseNotOwnedAfterSubmit_IsBenign(t *testing.T) {
	h := newFinishedRetryHost(t)
	leases := &stubStaleLeaseStore{
		setResultFn: func(_ context.Context, _ string, _, _ uint64, _ storage.LeaseStatus, _ storage.LeaseOwner) error {
			return storage.ErrLeaseNotOwned
		},
	}
	inner := &stubEngine{}
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    inner,
		manager:  &stubSessionManager{snap: h},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 1, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, inner.calls)
	require.Empty(t, leases.releaseCalls)
	require.Equal(t, []string{"escrow-1/1/3/submitted"}, leases.setResultCalls)

	var found bool
	for _, tx := range h.HostMempool().Txs() {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			found = true
			assert.True(t, v.Valid)
		}
	}
	require.True(t, found, "mempool submit should remain successful when SetResult loses ownership")
}

func TestRetryStaleValidation_OwnsPendingLeaseErrorAfterValidate_Releases(t *testing.T) {
	h := newFinishedRetryHost(t)
	leases := &stubStaleLeaseStore{
		ownsFn: func(_ context.Context, _ string, _, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return false, errors.New("database unavailable")
		},
	}
	inner := &stubEngine{}
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    inner,
		manager:  &stubSessionManager{snap: h},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 1, 3)
	require.ErrorContains(t, err, "owns pending lease")
	assert.Equal(t, 1, inner.calls)
	require.Equal(t, []string{"escrow-1/1/3/addr"}, leases.releaseCalls)
	require.Empty(t, leases.setResultCalls)
	for _, tx := range h.HostMempool().Txs() {
		require.Nil(t, tx.GetValidation(), "must not publish MsgValidation when ownership check errors")
	}
}

func acquireMemoryLease(ctx context.Context, store *storage.Memory, escrowID string, inferenceID, epochID uint64, addr string) error {
	won, err := store.Acquire(ctx, escrowID, inferenceID, epochID, retryOwner(addr))
	if err != nil {
		return err
	}
	if !won {
		return fmt.Errorf("memory lease was not acquired")
	}
	return nil
}

func ownsMemoryLease(ctx context.Context, t *testing.T, store *storage.Memory, escrowID string, inferenceID, epochID uint64, addr string) bool {
	t.Helper()
	owned, err := store.OwnsPendingLease(ctx, escrowID, inferenceID, epochID, retryOwner(addr))
	require.NoError(t, err)
	return owned
}

func TestRetryStaleValidation_TTLExceededAfterValidate_Releases(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	inner := &stubEngine{}
	rl := newTestValidationRetryLoop(leases, inferenceSnap(7, types.StatusFinished), inner)
	rl.leaseTTL = 0

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 7, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, inner.calls)
	require.Empty(t, leases.setResultCalls)
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls)
}

func TestRetryStaleValidation_MempoolSubmitError_Releases(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	inner := &stubEngine{}
	// stubHostSnap is not *host.Host, so submit fails after a successful validate.
	rl := newTestValidationRetryLoop(leases, inferenceSnap(7, types.StatusFinished), inner)

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 7, 3)
	require.ErrorContains(t, err, "submit to mempool")
	assert.Equal(t, 1, inner.calls)
	require.Empty(t, leases.setResultCalls)
	require.Equal(t, []string{"escrow-1/7/3/addr"}, leases.releaseCalls)
}

func TestRetryStaleValidation_Finished_SubmitsInline(t *testing.T) {
	h := newFinishedRetryHost(t)
	leases := &stubStaleLeaseStore{}
	inner := &stubEngine{}
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    inner,
		manager:  &stubSessionManager{snap: h},
		owner:    retryOwner("addr"),
		leaseTTL: DefaultValidationLeaseTTL,
	}

	err := rl.retryStaleValidation(context.Background(), "escrow-1", 1, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, inner.calls)
	require.Empty(t, leases.releaseCalls)
	require.Equal(t, []string{"escrow-1/1/3/submitted"}, leases.setResultCalls)

	var found bool
	for _, tx := range h.HostMempool().Txs() {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			found = true
			assert.True(t, v.Valid)
			assert.Equal(t, uint32(0), v.ValidatorSlot)
			assert.NotEmpty(t, v.ProposerSig)
		}
		assert.Nil(t, tx.GetValidationVote(), "retry loop must not publish MsgValidationVote")
	}
	require.True(t, found, "MsgValidation should be in mempool")
}

func TestRetryStaleValidation_ReclaimedValidationAppearsInMempoolEndpoint(t *testing.T) {
	h := newFinishedRetryHost(t)
	leases := storage.NewMemory()
	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))

	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    &stubEngine{},
		manager:  &stubSessionManager{snap: h},
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

	txs := mempoolEndpointTxs(t, h)

	var found bool
	for _, tx := range txs {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			found = true
			require.True(t, v.Valid)
			require.NotEmpty(t, v.ProposerSig)
		}
	}
	require.True(t, found, "reclaimed retry validation must be visible through /mempool")
}

func TestRetryStaleValidation_TerminalInferenceDoesNotAppearInMempoolEndpoint(t *testing.T) {
	h, hosts, user := newFinishedRetryHostWithSigners(t)
	validationMsg := &types.MsgValidation{
		InferenceId:   1,
		ValidatorSlot: 0,
		Valid:         false,
		EscrowId:      "escrow-1",
	}
	validationMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], validationMsg)
	voteMsg := &types.MsgValidationVote{
		InferenceId: 1,
		VoterSlot:   1,
		VoteValid:   false,
		EscrowId:    "escrow-1",
	}
	voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], voteMsg)
	validationDiff := testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{
		{Tx: &types.DevshardTx_Validation{Validation: validationMsg}},
		{Tx: &types.DevshardTx_ValidationVote{ValidationVote: voteMsg}},
	})
	_, err := h.HandleRequest(context.Background(), host.HostRequest{Diffs: []types.Diff{validationDiff}})
	require.NoError(t, err)
	require.Equal(t, types.StatusInvalidated, h.SnapshotState().Inferences[1].Status)

	leases := storage.NewMemory()
	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    &stubEngine{},
		manager:  &stubSessionManager{snap: h},
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

	owned, err := leases.OwnsPendingLease(ctx, "escrow-1", 1, 3, retryOwner("addr"))
	require.NoError(t, err)
	require.False(t, owned, "terminal retry must mark the stale lease skipped")
	for _, tx := range mempoolEndpointTxs(t, h) {
		require.Nil(t, tx.GetValidation(), "terminal retry must not publish obsolete MsgValidation")
	}
}

func TestRetryStaleValidation_ChallengedInferenceDoesNotAppearInMempoolEndpoint(t *testing.T) {
	h, hosts, user := newFinishedRetryHostWithSigners(t)
	validationMsg := &types.MsgValidation{
		InferenceId:   1,
		ValidatorSlot: 0,
		Valid:         false,
		EscrowId:      "escrow-1",
	}
	validationMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], validationMsg)
	challengeDiff := testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{
		{Tx: &types.DevshardTx_Validation{Validation: validationMsg}},
	})
	_, err := h.HandleRequest(context.Background(), host.HostRequest{Diffs: []types.Diff{challengeDiff}})
	require.NoError(t, err)
	require.Equal(t, types.StatusChallenged, h.SnapshotState().Inferences[1].Status)

	leases := storage.NewMemory()
	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))
	inner := &stubEngine{}
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    inner,
		manager:  &stubSessionManager{snap: h},
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

	require.Equal(t, 0, inner.calls, "retry loop must leave challenged validation to the hot path")
	owned, err := leases.OwnsPendingLease(ctx, "escrow-1", 1, 3, retryOwner("addr"))
	require.NoError(t, err)
	require.False(t, owned, "challenged retry must release the reclaimed lease")
	for _, tx := range mempoolEndpointTxs(t, h) {
		require.Nil(t, tx.GetValidation(), "challenged retry must not publish MsgValidation")
	}
}

func TestRetryStaleValidation_MempoolValidationAppliesThroughPeerEndpoint(t *testing.T) {
	producer, consumer, hosts, user := newFinishedRetryHostPair(t)
	leases := storage.NewMemory()
	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))
	rl := &ValidationRetryLoop{
		leases:   leases,
		inner:    &stubEngine{},
		manager:  &stubSessionManager{snap: producer},
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, "escrow-1")

	var validationTx *types.DevshardTx
	for _, tx := range mempoolEndpointTxs(t, producer) {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			validationTx = tx
			break
		}
	}
	require.NotNil(t, validationTx, "producer /mempool must expose reclaimed validation")

	validationDiff := testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{validationTx})
	dj, err := transport.DiffToJSON(validationDiff)
	require.NoError(t, err)
	body, err := json.Marshal(transport.InferenceRequest{Diffs: []transport.DiffJSON{dj}})
	require.NoError(t, err)

	e := echo.New()
	verifier := signing.NewSecp256k1Verifier()
	store := storage.NewMemory()
	srv, err := transport.NewServer(consumer, store, verifier, user.Address())
	require.NoError(t, err)
	e.POST("/sessions/:id/chat/completions", srv.AuthMiddleware(srv.HandleInference))
	rec := signedPOST(t, e, user, "/sessions/escrow-1/chat/completions", "escrow-1", body)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	consumerRec := consumer.SnapshotState().Inferences[1]
	require.Equal(t, types.StatusFinished, consumerRec.Status, "single valid vote records participation but does not exceed threshold")
	require.True(t, consumerRec.ValidatedBy.IsSet(hosts[0].SlotID), "peer endpoint must apply validator participation")
	require.Equal(t, uint32(1), consumerRec.VotesValid)
}

func TestRetryStaleValidation_LazyRecoveredManagerMempoolEndpoint(t *testing.T) {
	const escrowID = "1"
	store, hosts, user, group := newStoredFinishedRetrySession(t, escrowID)
	mgr := newRetryHostManager(t, store, hosts[0], user, group, escrowID)
	t.Cleanup(func() { require.NoError(t, mgr.Close()) })

	e := echo.New()
	mgr.Register(e.Group(""))
	require.Empty(t, mgr.ActiveEscrowIDs(), "precondition: manager starts with no live sessions")

	_ = managerMempoolEndpointTxs(t, e, escrowID)
	require.Equal(t, []string{escrowID}, mgr.ActiveEscrowIDs())

	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, store, escrowID, 1, 7, "old-owner"))
	rl := &ValidationRetryLoop{
		leases:   store,
		inner:    &stubEngine{},
		manager:  mgr,
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, escrowID)

	txs := managerMempoolEndpointTxs(t, e, escrowID)

	var found bool
	for _, tx := range txs {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			found = true
			require.True(t, v.Valid)
			require.NotEmpty(t, v.ProposerSig)
		}
	}
	require.True(t, found, "lazy manager /mempool must expose retry-produced MsgValidation")
}

func TestRetryStaleValidation_RestartedManagerReclaimsPendingLease(t *testing.T) {
	const escrowID = "1"
	store, hosts, user, group := newStoredFinishedRetrySession(t, escrowID)
	first := newRetryHostManager(t, store, hosts[0], user, group, escrowID)
	e1 := echo.New()
	first.Register(e1.Group(""))
	_ = managerMempoolEndpointTxs(t, e1, escrowID)

	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, store, escrowID, 1, 7, "old-owner"))
	require.NoError(t, first.Close())

	restarted := newRetryHostManager(t, store, hosts[0], user, group, escrowID)
	t.Cleanup(func() { require.NoError(t, restarted.Close()) })
	e2 := echo.New()
	restarted.Register(e2.Group(""))
	_ = managerMempoolEndpointTxs(t, e2, escrowID)
	require.Equal(t, []string{escrowID}, restarted.ActiveEscrowIDs())

	rl := &ValidationRetryLoop{
		leases:   store,
		inner:    &stubEngine{},
		manager:  restarted,
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, escrowID)

	var found bool
	for _, tx := range managerMempoolEndpointTxs(t, e2, escrowID) {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			found = true
			require.True(t, v.Valid)
			require.NotEmpty(t, v.ProposerSig)
		}
	}
	require.True(t, found, "restarted manager must reclaim stale pending lease and expose MsgValidation")
}

func TestRetryStaleValidation_ObsoleteLeaseAfterLazyRecoveryStaysOutOfMempool(t *testing.T) {
	const escrowID = "1"
	store, hosts, user, group := newStoredFinishedRetrySession(t, escrowID)
	appendTerminalInvalidationDiffToStore(t, store, escrowID, hosts, user)

	mgr := newRetryHostManager(t, store, hosts[0], user, group, escrowID)
	t.Cleanup(func() { require.NoError(t, mgr.Close()) })
	e := echo.New()
	mgr.Register(e.Group(""))
	require.Empty(t, mgr.ActiveEscrowIDs(), "precondition: manager starts with no live sessions")

	_ = managerMempoolEndpointTxs(t, e, escrowID)
	require.Equal(t, []string{escrowID}, mgr.ActiveEscrowIDs())

	require.False(t, hasValidationTx(managerMempoolEndpointTxs(t, e, escrowID), 1),
		"lazy recovery must not synthesize a validation mempool tx for terminal persisted state")
	h, ok := mgr.hostSnapshot(escrowID)
	require.True(t, ok)
	require.Equal(t, types.StatusInvalidated, h.SnapshotState().Inferences[1].Status)

	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, store, escrowID, 1, 7, "old-owner"))
	inner := &stubEngine{}
	rl := &ValidationRetryLoop{
		leases:   store,
		inner:    inner,
		manager:  mgr,
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, escrowID)

	require.Equal(t, 0, inner.calls, "retry must observe recovered terminal state before validation")
	owned, err := store.OwnsPendingLease(ctx, escrowID, 1, 7, retryOwner("addr"))
	require.NoError(t, err)
	require.False(t, owned, "obsolete stale lease must be moved out of pending")
	for _, tx := range managerMempoolEndpointTxs(t, e, escrowID) {
		require.Nil(t, tx.GetValidation(), "obsolete retry must not publish MsgValidation through manager route")
	}
}

func TestRetryStaleValidation_SubmittedMempoolLossRepublishesAfterManagerRestart(t *testing.T) {
	const escrowID = "1"
	store, hosts, user, group := newStoredFinishedRetrySession(t, escrowID)
	first := newRetryHostManager(t, store, hosts[0], user, group, escrowID)
	e1 := echo.New()
	first.Register(e1.Group(""))
	_ = managerMempoolEndpointTxs(t, e1, escrowID)

	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, store, escrowID, 1, 7, "old-owner"))
	rl := &ValidationRetryLoop{
		leases:   store,
		inner:    &stubEngine{},
		manager:  first,
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}

	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, escrowID)
	require.True(t, hasValidationTx(managerMempoolEndpointTxs(t, e1, escrowID), 1),
		"precondition: retry produced a local mempool validation before restart")
	require.NoError(t, first.Close())

	restarted := newRetryHostManager(t, store, hosts[0], user, group, escrowID)
	t.Cleanup(func() { require.NoError(t, restarted.Close()) })
	e2 := echo.New()
	restarted.Register(e2.Group(""))

	require.False(t, hasValidationTx(managerMempoolEndpointTxs(t, e2, escrowID), 1),
		"retry-produced mempool tx must not be durable unless applied as a diff")
	h, ok := restarted.hostSnapshot(escrowID)
	require.True(t, ok)
	rec := h.SnapshotState().Inferences[1]
	require.Equal(t, types.StatusFinished, rec.Status)
	require.False(t, rec.ValidatedBy.IsSet(group[0].SlotID))

	rl = &ValidationRetryLoop{
		leases:   store,
		inner:    &stubEngine{},
		manager:  restarted,
		owner:    retryOwner("addr"),
		leaseTTL: 50 * time.Millisecond,
	}
	time.Sleep(60 * time.Millisecond)
	rl.retryStaleValidationsForEscrow(ctx, escrowID)

	require.True(t, hasValidationTx(managerMempoolEndpointTxs(t, e2, escrowID), 1),
		"stale submitted lease must be retryable when the previous mempool tx was lost before diff apply")
}

func mempoolEndpointTxs(t *testing.T, h *host.Host) []*types.DevshardTx {
	t.Helper()
	store := storage.NewMemory()
	verifier := signing.NewSecp256k1Verifier()
	srv, err := transport.NewServer(h, store, verifier, "")
	require.NoError(t, err)

	e := echo.New()
	e.GET("/sessions/:id/mempool", srv.HandleGetMempool)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sessions/escrow-1/mempool", nil)
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	return decodeMempoolResponse(t, rec)
}

func managerMempoolEndpointTxs(t *testing.T, e *echo.Echo, escrowID string) []*types.DevshardTx {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sessions/"+escrowID+"/mempool", nil)
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	return decodeMempoolResponse(t, rec)
}

func decodeMempoolResponse(t *testing.T, rec *httptest.ResponseRecorder) []*types.DevshardTx {
	t.Helper()
	var body struct {
		Txs [][]byte `json:"txs"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	txs, err := transport.DevshardTxsFromBytes(body.Txs)
	require.NoError(t, err)
	return txs
}

func TestRetryStaleValidation_SiblingReleaseDoesNotDropStolenLease(t *testing.T) {
	h := newFinishedRetryHost(t)
	leases := storage.NewMemory()
	ctx := context.Background()
	require.NoError(t, acquireMemoryLease(ctx, leases, "escrow-1", 1, 3, "old-owner"))

	proc1Entered := make(chan struct{})
	proc2Entered := make(chan struct{})
	releaseProc1 := make(chan struct{})
	releaseProc2 := make(chan struct{})
	inner1 := &stubEngine{validateFn: func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		close(proc1Entered)
		<-releaseProc1
		return &devshardpkg.ValidateResult{Valid: true}, nil
	}}
	inner2 := &stubEngine{validateFn: func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		close(proc2Entered)
		<-releaseProc2
		return &devshardpkg.ValidateResult{Valid: true}, nil
	}}
	owner1 := storage.LeaseOwner{Address: "gonka1", InstanceID: "proc-1", Hostname: "versiond"}
	owner2 := storage.LeaseOwner{Address: "gonka1", InstanceID: "proc-2", Hostname: "versiond2"}
	ttl := 40 * time.Millisecond
	snap := &stubSessionManager{snap: h}
	rl1 := &ValidationRetryLoop{leases: leases, inner: inner1, manager: snap, owner: owner1, leaseTTL: ttl}
	rl2 := &ValidationRetryLoop{leases: leases, inner: inner2, manager: snap, owner: owner2, leaseTTL: ttl}

	time.Sleep(ttl + 15*time.Millisecond)
	done1 := make(chan struct{})
	go func() {
		rl1.retryStaleValidationsForEscrow(ctx, "escrow-1")
		close(done1)
	}()
	select {
	case <-proc1Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first process did not claim the stale lease")
	}

	time.Sleep(ttl + 15*time.Millisecond)
	done2 := make(chan struct{})
	go func() {
		rl2.retryStaleValidationsForEscrow(ctx, "escrow-1")
		close(done2)
	}()
	select {
	case <-proc2Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("second process did not reclaim the lease")
	}

	close(releaseProc1)
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("first process did not finish after the TTL")
	}
	owned, err := leases.OwnsPendingLease(ctx, "escrow-1", 1, 3, owner2)
	require.NoError(t, err)
	require.True(t, owned, "the slow process must not delete the row the sibling reclaimed")

	close(releaseProc2)
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("second process did not finish")
	}
	var validations int
	for _, tx := range h.MempoolTxs() {
		if v := tx.GetValidation(); v != nil && v.InferenceId == 1 {
			validations++
		}
	}
	require.Equal(t, 1, validations)
	require.Equal(t, 1, inner2.calls)
}

func hasValidationTx(txs []*types.DevshardTx, inferenceID uint64) bool {
	for _, tx := range txs {
		if v := tx.GetValidation(); v != nil && v.InferenceId == inferenceID {
			return true
		}
	}
	return false
}

func newRetryHostManager(t *testing.T, store storage.Storage, signer *signing.Secp256k1Signer, user *signing.Secp256k1Signer, group []types.SlotAssignment, escrowID string) *HostManager {
	t.Helper()
	addresses := make([]string, len(group))
	for i, slot := range group {
		addresses[i] = slot.ValidatorAddress
	}
	return NewHostManager(store, signer, stub.NewInferenceEngine(), nil, nil, testutil.RuntimeTestVersion, &mockBridge{
		escrow: &bridge.EscrowInfo{
			EscrowID:       escrowID,
			EpochID:        7,
			Amount:         100000,
			CreatorAddress: user.Address(),
			Slots:          addresses,
			TokenPrice:     1,
		},
	}, nil, nil)
}

func newStoredFinishedRetrySession(t *testing.T, escrowID string) (*storage.Memory, []*signing.Secp256k1Signer, *signing.Secp256k1Signer, []types.SlotAssignment) {
	t.Helper()
	hosts, user, group, diffs := newFinishedRetryFixtureForEscrow(t, escrowID)
	store := storage.NewMemory()
	config := retrySessionConfig()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       escrowID,
		EpochID:        7,
		Version:        testutil.RuntimeTestVersion,
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine(escrowID, config, group, 100000, user.Address(), verifier, store, state.WithVersion(testutil.RuntimeTestVersion))
	require.NoError(t, err)
	for _, diff := range diffs {
		root, err := sm.ApplyLocal(diff.Nonce, diff.Txs)
		require.NoError(t, err)
		signed := testutil.SignDiffWithRoot(t, user, escrowID, diff.Nonce, diff.Txs, root)
		require.NoError(t, store.AppendDiff(escrowID, types.DiffRecord{Diff: signed, StateHash: root}))
	}
	return store, hosts, user, group
}

func appendTerminalInvalidationDiffToStore(t *testing.T, store storage.Storage, escrowID string, hosts []*signing.Secp256k1Signer, user *signing.Secp256k1Signer) {
	t.Helper()
	require.Len(t, hosts, 2)

	meta, err := store.GetSessionMeta(escrowID)
	require.NoError(t, err)
	require.Len(t, meta.Group, 2)

	version := meta.Version
	if version == "" {
		version = testutil.RuntimeTestVersion
	}
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine(
		escrowID,
		meta.Config,
		meta.Group,
		meta.InitialBalance,
		meta.CreatorAddr,
		verifier,
		store,
		state.WithVersion(version),
	)
	require.NoError(t, err)
	if meta.LatestNonce > 0 {
		records, err := store.GetDiffs(escrowID, 1, meta.LatestNonce)
		require.NoError(t, err)
		for _, rec := range records {
			sm.InjectWarmKeys(rec.WarmKeyDelta)
			_, err := sm.ApplyLocal(rec.Nonce, rec.Txs)
			require.NoError(t, err)
		}
	}

	validationMsg := &types.MsgValidation{
		InferenceId:   1,
		ValidatorSlot: meta.Group[0].SlotID,
		Valid:         false,
		EscrowId:      escrowID,
	}
	validationMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], validationMsg)
	voteMsg := &types.MsgValidationVote{
		InferenceId: 1,
		VoterSlot:   meta.Group[1].SlotID,
		VoteValid:   false,
		EscrowId:    escrowID,
	}
	voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], voteMsg)
	txs := []*types.DevshardTx{
		{Tx: &types.DevshardTx_Validation{Validation: validationMsg}},
		{Tx: &types.DevshardTx_ValidationVote{ValidationVote: voteMsg}},
	}
	nonce := sm.SnapshotState().LatestNonce + 1
	root, err := sm.ApplyLocal(nonce, txs)
	require.NoError(t, err)
	require.Equal(t, types.StatusInvalidated, sm.SnapshotState().Inferences[1].Status)

	signed := testutil.SignDiffWithRoot(t, user, escrowID, nonce, txs, root)
	require.NoError(t, store.AppendDiff(escrowID, types.DiffRecord{Diff: signed, StateHash: root}))
}

func newFinishedRetryHost(t *testing.T) *host.Host {
	t.Helper()
	h, _, _ := newFinishedRetryHostWithSigners(t)
	return h
}

func newFinishedRetryHostWithSigners(t *testing.T) (*host.Host, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
	t.Helper()
	hosts, user, group, diffs := newFinishedRetryFixtureForEscrow(t, "escrow-1")
	h := newRetryHostFromDiffs(t, hosts, user, group, diffs)
	return h, hosts, user
}

func newFinishedRetryHostPair(t *testing.T) (*host.Host, *host.Host, []types.SlotAssignment, *signing.Secp256k1Signer) {
	t.Helper()
	hosts, user, group, diffs := newFinishedRetryFixtureForEscrow(t, "escrow-1")
	return newRetryHostFromDiffs(t, hosts, user, group, diffs), newRetryHostFromDiffs(t, hosts, user, group, diffs), group, user
}

func newFinishedRetryFixtureForEscrow(t *testing.T, escrowID string) ([]*signing.Secp256k1Signer, *signing.Secp256k1Signer, []types.SlotAssignment, []types.Diff) {
	t.Helper()
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	engine := stub.NewInferenceEngine()
	diff1 := testutil.SignDiff(t, user, escrowID, 1, []*types.DevshardTx{testutil.StartTx(1)})
	execSig := testutil.SignExecutorReceipt(t, hosts[1], escrowID, 1, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens, 1000, 2000)
	confirmTx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig, ConfirmedAt: 2000,
	}}}
	finishMsg := &types.MsgFinishInference{
		InferenceId:  1,
		ResponseHash: engine.ResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens:  80,
		OutputTokens: 40,
		ExecutorSlot: 1,
		EscrowId:     escrowID,
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsg)
	finishTx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finishMsg}}
	diff2 := testutil.SignDiff(t, user, escrowID, 2, []*types.DevshardTx{confirmTx})
	diff3 := testutil.SignDiff(t, user, escrowID, 3, []*types.DevshardTx{finishTx})
	return hosts, user, group, []types.Diff{diff1, diff2, diff3}
}

func newRetryHostFromDiffs(t *testing.T, hosts []*signing.Secp256k1Signer, user *signing.Secp256k1Signer, group []types.SlotAssignment, diffs []types.Diff) *host.Host {
	t.Helper()
	config := retrySessionConfig()
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100000))
	require.NoError(t, err)

	engine := stub.NewInferenceEngine()
	h, err := host.NewHost(sm, hosts[0], engine, "escrow-1", group, nil)
	require.NoError(t, err)
	_, err = h.HandleRequest(context.Background(), host.HostRequest{Diffs: diffs})
	require.NoError(t, err)
	return h
}

func retrySessionConfig() types.SessionConfig {
	return types.SessionConfig{
		RefusalTimeout:   60,
		ExecutionTimeout: 1200,
		TokenPrice:       1,
		VoteThreshold:    1,
		ValidationRate:   10000,
	}
}

func TestValidationRetryDeferredReleasesWithoutMarkingComplete(t *testing.T) {
	leases := &stubStaleLeaseStore{}
	inner := &stubEngine{validateFn: func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		return nil, devshardpkg.ErrValidationDeferred
	}}
	loop := newTestValidationRetryLoop(leases, inferenceSnap(1, types.StatusFinished), inner)
	err := loop.retryStaleValidation(context.Background(), "escrow-1", 1, 0)
	require.ErrorIs(t, err, devshardpkg.ErrValidationDeferred)
	require.Equal(t, 1, inner.calls)
	require.Len(t, leases.releaseCalls, 1)
	require.Empty(t, leases.setResultCalls, "deferral must not mark the inference submitted or skipped")
}

type creditGatedRetryEngine struct {
	*stubEngine
	available         bool
	availableForModel func(string) bool
}

func (e *creditGatedRetryEngine) CanValidate(model string) bool {
	if e.availableForModel != nil {
		return e.availableForModel(model)
	}
	return e.available
}
func TestValidationRetryCreditGateBeforeClaim(t *testing.T) {
	claims := 0
	leases := &stubStaleLeaseStore{acquireFn: func(context.Context, string, storage.LeaseOwner, time.Duration) (uint64, uint64, error) {
		claims++
		return 1, 0, nil
	}}
	inner := &stubEngine{}
	gate := &creditGatedRetryEngine{stubEngine: inner}
	inner.validateFn = func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		gate.available = false // Another worker spent the credit after the hint.
		return nil, devshardpkg.ErrValidationDeferred
	}
	loop := newTestValidationRetryLoop(leases, inferenceSnap(1, types.StatusFinished), inner)
	loop.inner = gate
	loop.retryStaleValidationsForEscrow(context.Background(), "escrow-1")
	require.Zero(t, claims)
	require.Zero(t, inner.calls)
	gate.available = true
	loop.retryStaleValidationsForEscrow(context.Background(), "escrow-1")
	require.Equal(t, 1, claims, "exhaustion stops further claims")
	require.Len(t, leases.releaseCalls, 1)
	require.Empty(t, leases.setResultCalls)
}

func TestValidationRetryDeferredModelDoesNotBlockCreditedModel(t *testing.T) {
	for _, releaseFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("releaseFails=%t", releaseFails), func(t *testing.T) {
			claims := 0
			leases := &stubStaleLeaseStore{acquireFn: func(context.Context, string, storage.LeaseOwner, time.Duration) (uint64, uint64, error) {
				claims++
				if claims <= 2 {
					return uint64(claims), 0, nil
				}
				return 0, 0, nil
			}}
			if releaseFails {
				leases.releaseFn = func(context.Context, string, uint64, uint64, storage.LeaseOwner) error {
					return errors.New("release unavailable")
				}
			}
			snap := inferenceSnap(1, types.StatusFinished)
			snap.state.Inferences[1].Model = "empty"
			snap.state.Inferences[2] = &types.InferenceRecord{Model: "credited", Status: types.StatusFinished}
			credits := 1
			var attempted []string
			inner := &stubEngine{validateFn: func(_ context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
				attempted = append(attempted, req.Model)
				if req.Model == "empty" {
					return nil, devshardpkg.ErrValidationDeferred
				}
				credits--
				return &devshardpkg.ValidateResult{Valid: true}, nil
			}}
			loop := newTestValidationRetryLoop(leases, snap, inner)
			loop.inner = &creditGatedRetryEngine{stubEngine: inner, availableForModel: func(model string) bool {
				return model == "credited" && credits > 0
			}}
			loop.retryStaleValidationsForEscrow(context.Background(), "escrow-1")
			require.Equal(t, []string{"empty", "credited"}, attempted)
			require.Equal(t, 2, claims, "stop claiming once the remaining model is exhausted")
			require.Contains(t, leases.releaseCalls, "escrow-1/1/0/addr")
			require.Empty(t, leases.setResultCalls, "the exhausted row must stay retryable")
		})
	}
}

// flakyMetaStore is a shared store whose GetSessionMeta fails on demand,
// modelling a transient Postgres error during CatchUpFromStore.
type flakyMetaStore struct {
	*storage.Memory
	failMeta atomic.Bool
}

func (s *flakyMetaStore) GetSessionMeta(id string) (*storage.SessionMeta, error) {
	if s.failMeta.Load() {
		return nil, errors.New("conn reset by peer")
	}
	return s.Memory.GetSessionMeta(id)
}

// laggingReplica binds this replica after the first boundAt diffs are durable.
// A peer then appends the rest to the shared store, takes the validation lease, and dies.
func laggingReplica(t *testing.T, escrowID string, boundAt int) (*flakyMetaStore, *HostManager, *echo.Echo) {
	t.Helper()
	hosts, user, group, diffs := newFinishedRetryFixtureForEscrow(t, escrowID)
	mem := storage.NewMemory()
	store := &flakyMetaStore{Memory: mem}
	config := retrySessionConfig()
	require.NoError(t, mem.CreateSession(storage.CreateSessionParams{
		EscrowID: escrowID, EpochID: 7, Version: testutil.RuntimeTestVersion,
		CreatorAddr: user.Address(), Config: config, Group: group, InitialBalance: 100000,
	}))
	sm, err := state.NewStateMachine(escrowID, config, group, 100000, user.Address(), signing.NewSecp256k1Verifier(), mem, state.WithVersion(testutil.RuntimeTestVersion))
	require.NoError(t, err)
	appendDiff := func(diff types.Diff) {
		root, err := sm.ApplyLocal(diff.Nonce, diff.Txs)
		require.NoError(t, err)
		signed := testutil.SignDiffWithRoot(t, user, escrowID, diff.Nonce, diff.Txs, root)
		require.NoError(t, mem.AppendDiff(escrowID, types.DiffRecord{Diff: signed, StateHash: root}))
	}
	for _, diff := range diffs[:boundAt] {
		appendDiff(diff)
	}

	mgr := newRetryHostManager(t, store, hosts[0], user, group, escrowID)
	t.Cleanup(func() { _ = mgr.Close() })
	e := echo.New()
	mgr.Register(e.Group(""))
	_ = managerMempoolEndpointTxs(t, e, escrowID)
	require.Equal(t, []string{escrowID}, mgr.ActiveEscrowIDs())

	for _, diff := range diffs[boundAt:] {
		appendDiff(diff)
	}
	require.NoError(t, acquireMemoryLease(context.Background(), mem, escrowID, 1, 7, "dead-peer"))
	return store, mgr, e
}

func TestRetryStaleValidation_FailedCatchUpLeavesUnseenLeasePending(t *testing.T) {
	for _, tc := range []struct {
		name    string
		boundAt int
	}{
		{"inference absent from snapshot", 0},
		{"inference not finished in snapshot", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const escrowID = "1"
			store, mgr, e := laggingReplica(t, escrowID, tc.boundAt)
			h, ok := mgr.hostSnapshot(escrowID)
			require.True(t, ok)
			rec, present := h.SnapshotState().Inferences[1]
			require.False(t, present && rec.Status == types.StatusFinished, "precondition: snapshot is behind the finish diff")

			inner := &stubEngine{}
			rl := &ValidationRetryLoop{leases: store, inner: inner, manager: mgr, owner: retryOwner("addr"), leaseTTL: 50 * time.Millisecond}
			ctx := context.Background()

			time.Sleep(60 * time.Millisecond)
			store.failMeta.Store(true) // one transient store error on this tick
			rl.retryStaleValidationsForEscrow(ctx, escrowID)
			store.failMeta.Store(false)

			owned, err := store.OwnsPendingLease(ctx, escrowID, 1, 7, retryOwner("dead-peer"))
			require.NoError(t, err)
			require.True(t, owned, "an inference the snapshot cannot see must stay pending")
			require.Zero(t, inner.calls)

			rl.retryStaleValidationsForEscrow(ctx, escrowID)
			require.Equal(t, 1, inner.calls, "the next tick validates once catch-up succeeds")
			require.True(t, hasValidationTx(managerMempoolEndpointTxs(t, e, escrowID), 1))
		})
	}
}

func TestRetryStaleValidation_FailedCatchUpReclaimsOwedLease(t *testing.T) {
	const escrowID = "1"
	store, mgr, e := laggingReplica(t, escrowID, 3)
	h, ok := mgr.hostSnapshot(escrowID)
	require.True(t, ok)
	rec, present := h.SnapshotState().Inferences[1]
	require.True(t, present && rec.Status == types.StatusFinished, "precondition: finish diff is already in memory")
	require.Contains(t, h.(*host.Host).OwedValidationIDs(), uint64(1), "precondition: this host owes the validation")
	require.NoError(t, acquireMemoryLease(context.Background(), store.Memory, escrowID, 99, 7, "dead-peer"))

	inner := &stubEngine{}
	rl := &ValidationRetryLoop{leases: store, inner: inner, manager: mgr, owner: retryOwner("addr"), leaseTTL: 50 * time.Millisecond}
	ctx := context.Background()

	time.Sleep(60 * time.Millisecond)
	store.failMeta.Store(true)
	rl.retryStaleValidationsForEscrow(ctx, escrowID)
	store.failMeta.Store(false)

	owned, err := store.OwnsPendingLease(ctx, escrowID, 99, 7, retryOwner("dead-peer"))
	require.NoError(t, err)
	require.True(t, owned, "a lease whose inference is not in memory stays pending")
	owned, err = store.OwnsPendingLease(ctx, escrowID, 1, 7, retryOwner("dead-peer"))
	require.NoError(t, err)
	require.False(t, owned, "the finished inference is reclaimed on this tick")
	require.Equal(t, 1, inner.calls)
	require.True(t, hasValidationTx(managerMempoolEndpointTxs(t, e, escrowID), 1))
}

type fixedSessionManager struct{ snap hostSnap }

func (m fixedSessionManager) ActiveEscrowIDs() []string            { return []string{"escrow-1"} }
func (m fixedSessionManager) hostSnapshot(string) (hostSnap, bool) { return m.snap, true }

type validateFunc func(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error)

func (f validateFunc) Validate(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	return f(ctx, req)
}

// Test flow:
//  1. Let the loop claim a stale lease whose check does not end, as a video check that holds its ML node.
//  2. Make a second lease stale and let one interval pass.
//  3. Assert the second one is validated while the first check still runs, and that Run ends only after the first check has ended.
func TestRetryLoop_AHeldCheckDoesNotStopTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const video, text = uint64(1), uint64(2)
		snap := inferenceSnap(video, types.StatusFinished)
		snap.state.Inferences[text] = inferenceSnap(text, types.StatusFinished).state.Inferences[text]
		stale := make(chan uint64, 2)
		leases := &stubStaleLeaseStore{acquireFn: func(context.Context, string, storage.LeaseOwner, time.Duration) (uint64, uint64, error) {
			select {
			case id := <-stale:
				return id, 0, nil
			default:
				return 0, 0, nil
			}
		}}
		validated := make(chan uint64, 2)
		var videoEnded atomic.Bool
		loop := newTestValidationRetryLoop(leases, snap, nil)
		loop.manager = fixedSessionManager{snap: snap}
		loop.inner = validateFunc(func(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
			validated <- req.InferenceID
			if req.InferenceID == video {
				<-ctx.Done()
				videoEnded.Store(true)
				return nil, ctx.Err()
			}
			return &devshardpkg.ValidateResult{Valid: true}, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan struct{})
		go func() {
			loop.Run(ctx)
			close(ended)
		}()

		stale <- video
		time.Sleep(loop.interval)
		synctest.Wait()
		require.Len(t, validated, 1)
		require.Equal(t, video, <-validated)

		stale <- text
		time.Sleep(loop.interval)
		synctest.Wait()
		require.Len(t, validated, 1)
		require.Equal(t, text, <-validated)
		require.False(t, videoEnded.Load())

		cancel()
		<-ended
		require.True(t, videoEnded.Load())
	})
}
