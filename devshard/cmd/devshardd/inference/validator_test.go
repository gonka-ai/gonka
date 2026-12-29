//go:build devshard_test

package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"common/chain"
	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/observability"
	"devshard/storage"
	"devshard/transport"
)

// stubLeases implements leaseOps for testing.
type stubLeases struct {
	acquireFn      func(ctx context.Context, escrowId string, inferenceId uint64, epochId uint64, owner storage.LeaseOwner) (bool, error)
	describeFn     func(ctx context.Context, escrowId string, inferenceId, epochId uint64) (storage.LeaseInfo, bool, error)
	setResultFn    func(ctx context.Context, escrowId string, inferenceId, epochId uint64, status storage.LeaseStatus, owner storage.LeaseOwner) error
	ownsFn         func(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) (bool, error)
	releaseFn      func(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) error
	setResultCalls []string // records "escrowId/inferenceId/epochId/status"
	releaseCalls   []string // records "escrowId/inferenceId/epochId/instanceAddr"
	acquireEpochs  []uint64
	describeCalls  int
}

func (s *stubLeases) Acquire(ctx context.Context, escrowId string, inferenceId uint64, epochId uint64, owner storage.LeaseOwner) (bool, error) {
	s.acquireEpochs = append(s.acquireEpochs, epochId)
	return s.acquireFn(ctx, escrowId, inferenceId, epochId, owner)
}

func (s *stubLeases) DescribeLease(ctx context.Context, escrowId string, inferenceId, epochId uint64) (storage.LeaseInfo, bool, error) {
	s.describeCalls++
	if s.describeFn != nil {
		return s.describeFn(ctx, escrowId, inferenceId, epochId)
	}
	return storage.LeaseInfo{}, false, nil
}

func (s *stubLeases) SetResult(ctx context.Context, escrowId string, inferenceId, epochId uint64, status storage.LeaseStatus, owner storage.LeaseOwner) error {
	s.setResultCalls = append(s.setResultCalls, fmt.Sprintf("%s/%d/%d/%s", escrowId, inferenceId, epochId, status))
	if s.setResultFn != nil {
		return s.setResultFn(ctx, escrowId, inferenceId, epochId, status, owner)
	}
	return nil
}

func (s *stubLeases) OwnsPendingLease(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) (bool, error) {
	if s.ownsFn != nil {
		return s.ownsFn(ctx, escrowId, inferenceId, epochId, owner)
	}
	return true, nil
}

func (s *stubLeases) Release(ctx context.Context, escrowId string, inferenceId, epochId uint64, owner storage.LeaseOwner) error {
	s.releaseCalls = append(s.releaseCalls, fmt.Sprintf("%s/%d/%d/%s", escrowId, inferenceId, epochId, owner.Address))
	if s.releaseFn != nil {
		return s.releaseFn(ctx, escrowId, inferenceId, epochId, owner)
	}
	return nil
}

func makeReq() devshardpkg.ValidateRequest {
	return devshardpkg.ValidateRequest{
		InferenceID: 42,
		EscrowID:    "escrow-1",
		Model:       "test-model",
	}
}

// stubValidator implements devshardpkg.ValidationEngine for testing.
type stubValidator struct {
	fn func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error)
}

func (s *stubValidator) Validate(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	return s.fn(ctx, req)
}

// newTestLeaseValidator builds a LeaseValidator wrapping a stub ValidationEngine.
// phase is always a zero *chain.Phase (EpochID returns 0).
func testLeaseOwner() storage.LeaseOwner {
	return storage.LeaseOwner{Address: "validator-addr", InstanceID: "validator-proc", Hostname: "versiond"}
}

func newTestLeaseValidator(leases leaseOps, innerFn func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error)) *LeaseValidator {
	return NewLeaseValidator(&stubValidator{fn: innerFn}, new(chain.Phase), leases, testLeaseOwner(), time.Hour)
}

// successInner returns a valid result.
func successInner(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	return &devshardpkg.ValidateResult{Valid: true}, nil
}

func TestResolveValidationEpoch(t *testing.T) {
	t.Parallel()
	phase := new(chain.Phase)
	phase.SetEpoch(10)
	assert.Equal(t, uint64(5), resolveValidationEpoch(phase, 5))
	assert.Equal(t, uint64(10), resolveValidationEpoch(phase, 0))
}

func TestLeaseValidator_AcquireUsesRequestEpoch(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, epochId uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	phase := new(chain.Phase)
	phase.SetEpoch(11)
	c := NewLeaseValidator(&stubValidator{fn: successInner}, phase, store, testLeaseOwner(), time.Hour)

	req := makeReq()
	req.EpochID = 5
	_, err := c.Validate(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, []uint64{5}, store.acquireEpochs)

	req.EpochID = 0
	_, err = c.Validate(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, []uint64{5, 11}, store.acquireEpochs, "unset request epoch falls back to phase")
}

// TestLeaseValidator_InvalidResult_DoesNotSetSubmitted verifies that an
// inner Valid:false result (hash mismatch or executor payload fault, converted
// in Validator.Validate) is passed through without completing the lease.
func TestLeaseValidator_InvalidResult_DoesNotSetSubmitted(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	c := newTestLeaseValidator(store, func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		return &devshardpkg.ValidateResult{Valid: false, Reason: executorPayloadUnavailableReason}, nil
	})

	result, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)
	assert.False(t, result.Valid)
	assert.Equal(t, executorPayloadUnavailableReason, result.Reason)
	require.Empty(t, store.setResultCalls)
	require.Empty(t, store.releaseCalls, "executor-fault verdict is submitted by the caller; do not release")
}

// TestLeaseValidator_LeaseLost_ReturnsLeasedEachCall verifies that every call
// goes to Postgres; losing the lease always returns ErrValidationAlreadyLeased.
func TestLeaseValidator_LeaseLost_ReturnsLeasedEachCall(t *testing.T) {
	acquireCalls := 0
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			acquireCalls++
			return false, nil
		},
	}
	c := newTestLeaseValidator(store, successInner)

	_, err := c.Validate(context.Background(), makeReq())
	assert.ErrorIs(t, err, devshardpkg.ErrValidationAlreadyLeased)
	_, err = c.Validate(context.Background(), makeReq())
	assert.ErrorIs(t, err, devshardpkg.ErrValidationAlreadyLeased)
	assert.Equal(t, 2, acquireCalls, "Acquire must be called for every Validate call")
	require.Empty(t, store.releaseCalls, "never acquired, so must not release")
}

// TestLeaseValidator_RefusedAcquire_ReportsConflictingRow covers the diagnosis
// path: Acquire only reports that some row was in the way, so the refusal is
// explained by reading the row back. Stale is graded against the lease TTL, not
// against a wall-clock constant.
func TestLeaseValidator_RefusedAcquire_ReportsConflictingRow(t *testing.T) {
	claimedAt := time.Now().Add(-45 * time.Minute)
	tests := []struct {
		name      string
		info      storage.LeaseInfo
		leaseTTL  time.Duration
		wantStale bool
	}{
		{
			name:      "pending within ttl",
			info:      storage.LeaseInfo{InstanceAddr: "gonka1peer", InstanceID: "proc-b", Hostname: "versiond2", Status: storage.LeaseStatusPending, ClaimedAt: claimedAt},
			leaseTTL:  time.Hour,
			wantStale: false,
		},
		{
			name:      "pending past ttl",
			info:      storage.LeaseInfo{InstanceAddr: "gonka1peer", Status: storage.LeaseStatusPending, ClaimedAt: claimedAt},
			leaseTTL:  30 * time.Minute,
			wantStale: true,
		},
		{
			name: "submitted is never stale",
			info: storage.LeaseInfo{InstanceAddr: "gonka1peer", Status: storage.LeaseStatusSubmitted, ClaimedAt: claimedAt},
			// Only a pending row can be reclaimed on age alone, so a submitted
			// row well past the TTL must not be graded as stale.
			leaseTTL:  time.Minute,
			wantStale: false,
		},
		{
			name:      "skipped is never stale",
			info:      storage.LeaseInfo{InstanceAddr: "gonka1peer", Status: storage.LeaseStatusSkipped, ClaimedAt: claimedAt},
			leaseTTL:  time.Minute,
			wantStale: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &stubLeases{
				acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
					return false, nil
				},
				describeFn: func(_ context.Context, _ string, _, _ uint64) (storage.LeaseInfo, bool, error) {
					return tt.info, true, nil
				},
			}
			c := NewLeaseValidator(&stubValidator{fn: successInner}, new(chain.Phase), store, testLeaseOwner(), tt.leaseTTL)

			_, err := c.Validate(context.Background(), makeReq())

			require.ErrorIs(t, err, devshardpkg.ErrValidationAlreadyLeased)
			var conflict *devshardpkg.LeaseConflict
			require.ErrorAs(t, err, &conflict)
			assert.Equal(t, string(tt.info.Status), conflict.Status)
			assert.Equal(t, tt.info.InstanceAddr, conflict.Owner)
			assert.Equal(t, tt.info.InstanceID, conflict.InstanceID)
			assert.Equal(t, tt.info.Hostname, conflict.Hostname)
			assert.False(t, conflict.OwnerIsSelf(testLeaseOwner().Address, testLeaseOwner().InstanceID))
			assert.True(t, conflict.OwnerIsSelf(tt.info.InstanceAddr, tt.info.InstanceID) || tt.info.InstanceID == "")
			assert.WithinDuration(t, claimedAt, conflict.ClaimedAt, time.Second)
			assert.Equal(t, tt.wantStale, conflict.Stale)
			assert.Equal(t, 1, store.describeCalls)
			require.Empty(t, store.releaseCalls, "never acquired, so must not release")
		})
	}
}

// TestLeaseValidator_RefusedAcquire_UnreadableRow verifies the error still
// carries the sentinel, and claims no status, when the row cannot be read. A
// vanished row and a failed read are different diagnoses and must not collapse.
func TestLeaseValidator_RefusedAcquire_UnreadableRow(t *testing.T) {
	tests := []struct {
		name       string
		describeFn func(context.Context, string, uint64, uint64) (storage.LeaseInfo, bool, error)
		wantDetail string
	}{
		{
			name: "row absent",
			describeFn: func(context.Context, string, uint64, uint64) (storage.LeaseInfo, bool, error) {
				return storage.LeaseInfo{}, false, nil
			},
			wantDetail: "already released",
		},
		{
			name: "read failed",
			describeFn: func(context.Context, string, uint64, uint64) (storage.LeaseInfo, bool, error) {
				return storage.LeaseInfo{}, false, errors.New("connection refused")
			},
			wantDetail: "connection refused",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &stubLeases{
				acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
					return false, nil
				},
				describeFn: tt.describeFn,
			}
			c := newTestLeaseValidator(store, successInner)

			_, err := c.Validate(context.Background(), makeReq())

			require.ErrorIs(t, err, devshardpkg.ErrValidationAlreadyLeased)
			var conflict *devshardpkg.LeaseConflict
			require.ErrorAs(t, err, &conflict)
			assert.False(t, conflict.Observed())
			assert.Empty(t, conflict.Status)
			assert.Contains(t, conflict.Detail, tt.wantDetail)
			require.Empty(t, store.releaseCalls)
		})
	}
}

// TestLeaseValidator_LeaseDBError_FailsClosed verifies that a lease store
// failure prevents validation from running without cross-instance deduplication.
func TestLeaseValidator_LeaseDBError_FailsClosed(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return false, errors.New("connection refused")
		},
	}
	innerCalls := 0
	c := newTestLeaseValidator(store, func(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		innerCalls++
		return successInner(ctx, req)
	})

	result, err := c.Validate(context.Background(), makeReq())
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, 0, innerCalls)
}

// TestLeaseValidator_Success_DoesNotSetSubmitted verifies that validation
// execution does not complete the lease before MsgValidation is submitted.
func TestLeaseValidator_Success_DoesNotSetSubmitted(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	c := newTestLeaseValidator(store, successInner)

	result, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)
	assert.True(t, result.Valid)
	require.Empty(t, store.setResultCalls)
}

// TestLeaseValidator_CachesResult_SkipsInnerOnRetry covers the Phase-B
// optimization: after a successful Validate, a later acquire of the same
// (escrow, inference) returns the cached verdict without re-running ML/payload work.
func TestLeaseValidator_CachesResult_SkipsInnerOnRetry(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	innerCalls := 0
	c := newTestLeaseValidator(store, func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		innerCalls++
		return &devshardpkg.ValidateResult{Valid: false, Reason: executorPayloadUnavailableReason}, nil
	})

	first, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)
	require.False(t, first.Valid)
	require.Equal(t, executorPayloadUnavailableReason, first.Reason)
	require.Equal(t, 1, innerCalls)

	require.NoError(t, c.ReleaseValidationLease(context.Background(), "escrow-1", 42))

	second, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)
	require.False(t, second.Valid)
	require.Equal(t, executorPayloadUnavailableReason, second.Reason)
	require.Equal(t, 1, innerCalls, "cached verdict must skip the inner ValidationEngine")
	require.Equal(t, 2, len(store.acquireEpochs), "each Validate still acquires a lease")
}

// TestLeaseValidator_InnerError_NotCached verifies failed attempts do not
// poison the cache: a later successful Validate still runs the engine.
func TestLeaseValidator_InnerError_NotCached(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	innerCalls := 0
	c := newTestLeaseValidator(store, func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		innerCalls++
		if innerCalls == 1 {
			return nil, errors.New("local ml 503")
		}
		return &devshardpkg.ValidateResult{Valid: false, Reason: executorPayloadUnavailableReason}, nil
	})

	_, err := c.Validate(context.Background(), makeReq())
	require.Error(t, err)
	require.Equal(t, 1, innerCalls)

	result, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)
	require.False(t, result.Valid)
	require.Equal(t, 2, innerCalls, "errors must not be cached")
}

type stubThresholdResolver struct {
	threshold float64
	err       error
}

func (s stubThresholdResolver) Resolve(_ context.Context, _ uint64, _ string) (float64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.threshold, nil
}

type unknownValidationResult struct{}

func (unknownValidationResult) IsSuccessful() bool                 { return true }
func (unknownValidationResult) GetInferenceId() string             { return "unknown" }
func (unknownValidationResult) GetValidationResponseBytes() []byte { return nil }

func TestEvaluateValidationResult_UsesModelThreshold(t *testing.T) {
	resolver := stubThresholdResolver{threshold: 0.90}

	tests := []struct {
		name       string
		similarity float64
		want       bool
	}{
		{name: "above threshold passes", similarity: 0.91, want: true},
		{name: "equal threshold fails", similarity: 0.90, want: false},
		{name: "below threshold fails", similarity: 0.89, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &commonvalidation.SimilarityValidationResult{Value: tt.similarity}
			valid, err := evaluateValidationResult(context.Background(), result, 7, "model-a", resolver)
			require.NoError(t, err)
			assert.Equal(t, tt.want, valid)
		})
	}
}

func TestEvaluateValidationResult_KnownFailureTypesFailWithoutThreshold(t *testing.T) {
	results := []commonvalidation.ValidationResult{
		&commonvalidation.DifferentLengthValidationResult{},
		&commonvalidation.DifferentTokensValidationResult{},
		&commonvalidation.InvalidInferenceResult{},
	}

	for _, result := range results {
		valid, err := evaluateValidationResult(context.Background(), result, 7, "model-a", nil)
		require.NoError(t, err)
		assert.False(t, valid)
	}
}

func TestEvaluateValidationResult_UnknownTypeErrors(t *testing.T) {
	valid, err := evaluateValidationResult(context.Background(), unknownValidationResult{}, 7, "model-a", nil)
	require.Error(t, err)
	assert.False(t, valid)
}

func TestEvaluateValidationResult_ThresholdResolveError(t *testing.T) {
	resolver := stubThresholdResolver{err: errors.New("threshold unavailable")}
	result := &commonvalidation.SimilarityValidationResult{Value: 0.95}

	valid, err := evaluateValidationResult(context.Background(), result, 7, "model-a", resolver)
	require.Error(t, err)
	assert.False(t, valid)
}

func TestLeaseValidator_MarkValidationSubmitted_SetsSubmitted(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	c := newTestLeaseValidator(store, successInner)

	_, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)

	err = c.MarkValidationSubmitted(context.Background(), "escrow-1", 42)
	require.NoError(t, err)
	require.Len(t, store.setResultCalls, 1)
	assert.Contains(t, store.setResultCalls[0], storage.LeaseStatusSubmitted)
}

func TestLeaseValidator_AllowValidationSubmit_TTLExceeded(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	c := NewLeaseValidator(&stubValidator{fn: successInner}, new(chain.Phase), store, testLeaseOwner(), time.Millisecond)
	_, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)
	time.Sleep(2 * time.Millisecond)

	err = c.AllowValidationSubmit(context.Background(), "escrow-1", 42)
	require.ErrorIs(t, err, devshardpkg.ErrValidationLeaseAbandoned)
	require.ErrorIs(t, err, devshardpkg.ErrValidationLeaseTTLExceeded)
	require.Empty(t, store.setResultCalls)
	require.Empty(t, store.releaseCalls, "AllowValidationSubmit must leave the acquire recorded")

	err = c.ReleaseValidationLease(context.Background(), "escrow-1", 42)
	require.NoError(t, err)
	require.Equal(t, []string{"escrow-1/42/0/validator-addr"}, store.releaseCalls)
}

func TestLeaseValidator_AllowValidationSubmit_NotOwned(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
		ownsFn: func(_ context.Context, _ string, _, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return false, nil
		},
	}
	c := newTestLeaseValidator(store, successInner)
	_, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)

	err = c.AllowValidationSubmit(context.Background(), "escrow-1", 42)
	require.ErrorIs(t, err, devshardpkg.ErrValidationLeaseAbandoned)
	require.NotErrorIs(t, err, devshardpkg.ErrValidationLeaseTTLExceeded)
	require.Empty(t, store.releaseCalls, "AllowValidationSubmit must leave the acquire recorded")
}

func TestLeaseValidator_InnerError_Releases(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	c := newTestLeaseValidator(store, func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		return nil, errors.New("local ml 503")
	})

	result, err := c.Validate(context.Background(), makeReq())
	require.Error(t, err)
	assert.Nil(t, result)
	require.Empty(t, store.setResultCalls)
	require.Equal(t, []string{"escrow-1/42/0/validator-addr"}, store.releaseCalls)

	err = c.ReleaseValidationLease(context.Background(), "escrow-1", 42)
	require.NoError(t, err)
	require.Len(t, store.releaseCalls, 1, "forgotten acquire must not release again")
}

func TestLeaseValidator_Canceled_Releases(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	c := newTestLeaseValidator(store, func(_ context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		return nil, context.Canceled
	})

	result, err := c.Validate(context.Background(), makeReq())
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
	require.Empty(t, store.setResultCalls)
	require.Equal(t, []string{"escrow-1/42/0/validator-addr"}, store.releaseCalls,
		"graceful abort must free the row so a sibling can re-acquire")

	err = c.ReleaseValidationLease(context.Background(), "escrow-1", 42)
	require.NoError(t, err)
	require.Len(t, store.releaseCalls, 1, "forgotten acquire must not release again")
}

func TestLeaseValidator_CanceledParentContext_StillReleases(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &stubLeases{
		acquireFn: func(ctx context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			require.NoError(t, ctx.Err())
			return true, nil
		},
		releaseFn: func(ctx context.Context, _ string, _, _ uint64, _ storage.LeaseOwner) error {
			require.NoError(t, ctx.Err(), "release must not inherit the canceled request context")
			return nil
		},
	}
	started := make(chan struct{})
	c := newTestLeaseValidator(store, func(ctx context.Context, _ devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := c.Validate(ctx, makeReq())
		errCh <- err
	}()
	<-started
	cancel()
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Validate did not return after cancel")
	}
	require.Equal(t, []string{"escrow-1/42/0/validator-addr"}, store.releaseCalls,
		"shutdown abort must still DELETE the pending row")
}

func TestLeaseValidator_ReleaseValidationLease_CanceledContext(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
		releaseFn: func(ctx context.Context, _ string, _, _ uint64, _ storage.LeaseOwner) error {
			require.NoError(t, ctx.Err(), "explicit release must not inherit a canceled parent")
			return nil
		},
	}
	c := newTestLeaseValidator(store, successInner)
	_, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = c.ReleaseValidationLease(ctx, "escrow-1", 42)
	require.NoError(t, err)
	require.Equal(t, []string{"escrow-1/42/0/validator-addr"}, store.releaseCalls)
}

func TestLeaseValidator_AlreadyLeased_DoesNotRelease(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return false, nil
		},
	}
	innerCalls := 0
	c := newTestLeaseValidator(store, func(ctx context.Context, req devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		innerCalls++
		return successInner(ctx, req)
	})

	_, err := c.Validate(context.Background(), makeReq())
	assert.ErrorIs(t, err, devshardpkg.ErrValidationAlreadyLeased)
	assert.Equal(t, 0, innerCalls)
	require.Empty(t, store.releaseCalls)
}

func TestLeaseValidator_ReleaseValidationLease_NoAcquire_NoOp(t *testing.T) {
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
	}
	c := newTestLeaseValidator(store, successInner)

	err := c.ReleaseValidationLease(context.Background(), "escrow-1", 42)
	require.NoError(t, err)
	require.Empty(t, store.releaseCalls)
}

func TestLeaseValidator_ReleaseValidationLease_ErrorForgetsAcquire(t *testing.T) {
	releaseErr := errors.New("release failed")
	store := &stubLeases{
		acquireFn: func(_ context.Context, _ string, _ uint64, _ uint64, _ storage.LeaseOwner) (bool, error) {
			return true, nil
		},
		releaseFn: func(_ context.Context, _ string, _, _ uint64, _ storage.LeaseOwner) error {
			return releaseErr
		},
	}
	c := newTestLeaseValidator(store, successInner)

	_, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)

	err = c.ReleaseValidationLease(context.Background(), "escrow-1", 42)
	require.ErrorIs(t, err, releaseErr)
	require.Equal(t, []string{"escrow-1/42/0/validator-addr"}, store.releaseCalls)

	err = c.ReleaseValidationLease(context.Background(), "escrow-1", 42)
	require.NoError(t, err)
	require.Len(t, store.releaseCalls, 1, "release error must still forget the local acquire")
}

type stubChainParams struct{}

func (stubChainParams) LogprobsMode() string { return "" }

func faultReq(epoch uint64) devshardpkg.ValidateRequest {
	req := makeReq()
	req.EpochID = epoch
	req.ExecutorAddress = "executor-1"
	return req
}

func newFaultTestValidator(phaseEpoch uint64, voteFalse bool, fetch payloadFetchFunc, executeML mlExecuteFunc, thresholds ValidationThresholdResolver) *Validator {
	phase := new(chain.Phase)
	phase.SetEpoch(phaseEpoch)
	if thresholds == nil {
		thresholds = stubThresholdResolver{threshold: 0.9}
	}
	return &Validator{
		phase:                   phase,
		chainParams:             stubChainParams{},
		thresholds:              thresholds,
		vocabularySizes:         stubVocabularyResolver{},
		voteFalseOnFetchFailure: voteFalse,
		fetchPayloads:           fetch,
		executeML:               executeML,
	}
}

type stubVocabularyResolver struct {
	vocabularySize int
}

func (resolver stubVocabularyResolver) Resolve(context.Context, uint64, string) int {
	return resolver.vocabularySize
}

// Test flow:
// 1. The executor stored token id 42 and the resolver reports the model's vocab size.
// 2. With vocab 42 the id is out of range: the validator votes false and never calls its ML node.
// 3. With vocab 43 the id is valid and the replay reaches the ML node.
func TestValidator_Validate_BoundsTokenIDsByResolvedVocabulary(t *testing.T) {
	validPrompt := []byte(`{"messages":[]}`)
	storedResponse := []byte(`{"id":"test","object":"chat.completion","choices":[{"index":0,"logprobs":{"content":[{"token":"42","logprob":-0.5,"top_logprobs":[{"token":"42","logprob":-0.5}]}]}}]}`)
	cases := []struct {
		name           string
		vocabularySize int
		wantReplayed   bool
	}{
		{"id at vocab size votes false without replay", 42, false},
		{"id inside vocab is replayed", 43, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			replayed := false
			fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return validPrompt, storedResponse, nil
			}
			executeML := func(context.Context, string, string, []byte) (*http.Response, error) {
				replayed = true
				return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}, nil
			}
			validator := newFaultTestValidator(10, true, fetch, executeML, nil)
			validator.vocabularySizes = stubVocabularyResolver{vocabularySize: testCase.vocabularySize}

			result, err := validator.Validate(context.Background(), faultReq(10))
			require.NoError(t, err)
			assert.Equal(t, testCase.wantReplayed, replayed)
			assert.Equal(t, testCase.wantReplayed, result.Valid)
		})
	}
}

func taggedFetch(err error) payloadFetchFunc {
	return func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return nil, nil, err
	}
}

func TestValidator_Validate_ExecutorFaultClassification(t *testing.T) {
	validPrompt := []byte(`{"messages":[]}`)
	validResponse := []byte(`{"id":"test","object":"chat.completion","choices":[{"index":0,"logprobs":{"content":[{"token":"42","logprob":-0.5,"top_logprobs":[{"token":"42","logprob":-0.5},{"token":"99","logprob":-1.5}]}]}}]}`)
	okFetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return validPrompt, validResponse, nil
	}

	tests := []struct {
		name       string
		fetch      payloadFetchFunc
		executeML  mlExecuteFunc
		thresholds ValidationThresholdResolver
		voteFalse  bool
		phaseEpoch uint64
		reqEpoch   uint64
		ctx        context.Context
		wantFalse  bool
		wantSkip   bool
		wantErr    bool
	}{
		{
			name:       "executor 500 votes false",
			fetch:      taggedFetch(tagExecutorPayloadFault(errors.New("executor returned status 500"))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "connection refused votes false",
			fetch:      taggedFetch(tagExecutorPayloadFault(errors.New("request failed: connection refused"))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "undecodable body votes false",
			fetch:      taggedFetch(tagExecutorPayloadFault(errors.New("failed to decode response"))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "invalid signature votes false",
			fetch:      taggedFetch(tagExecutorPayloadFault(errors.New("verify executor signature: bad sig"))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "prompt hash mismatch votes false",
			fetch:      taggedFetch(tagExecutorPayloadFault(fmt.Errorf("%w: prompt", commonvalidation.ErrHashMismatch))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "response hash mismatch votes false",
			fetch:      taggedFetch(tagExecutorPayloadFault(fmt.Errorf("%w: response", commonvalidation.ErrHashMismatch))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "oversized body votes false",
			fetch:      taggedFetch(tagExecutorPayloadFault(fmt.Errorf("%w: over 1024 bytes", commonvalidation.ErrPayloadTooLarge))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "404 in window votes false",
			fetch:      taggedFetch(fmt.Errorf("payload not found: %w", commonvalidation.ErrPayloadGone)),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			// PoC window: phase is LatestEpoch (11 from poc_start), the escrow
			// is still on EffectiveEpoch 10 until set_new_validators.
			name:       "404 at phase epoch+1 votes false",
			fetch:      taggedFetch(fmt.Errorf("payload not found: %w", commonvalidation.ErrPayloadGone)),
			voteFalse:  true,
			phaseEpoch: 11,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name:       "404 out of window skipped",
			fetch:      taggedFetch(fmt.Errorf("payload not found: %w", commonvalidation.ErrPayloadGone)),
			voteFalse:  true,
			phaseEpoch: 12,
			reqEpoch:   10,
			wantSkip:   true,
		},
		{
			name: "malformed prompt votes false",
			fetch: func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return []byte("not-json"), validResponse, nil
			},
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name: "malformed response votes false",
			fetch: func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return validPrompt, []byte("not-json"), nil
			},
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantFalse:  true,
		},
		{
			name: "malformed prompt with switch off errors",
			fetch: func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return []byte("not-json"), validResponse, nil
			},
			voteFalse:  false,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantErr:    true,
		},
		{
			name: "malformed response with switch off errors",
			fetch: func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return validPrompt, []byte("not-json"), nil
			},
			voteFalse:  false,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantErr:    true,
		},
		{
			name:  "local ML 503 does not vote",
			fetch: okFetch,
			executeML: func(context.Context, string, string, []byte) (*http.Response, error) {
				return nil, errors.New("ml node 503")
			},
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantErr:    true,
		},
		{
			name:  "threshold resolve does not vote",
			fetch: okFetch,
			executeML: func(context.Context, string, string, []byte) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}, nil
			},
			thresholds: stubThresholdResolver{err: errors.New("threshold unavailable")},
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantErr:    true,
		},
		{
			name:       "untagged pubkey resolve does not vote",
			fetch:      taggedFetch(errors.New("resolve executor pubkeys: chain down")),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantErr:    true,
		},
		{
			name:       "cancelled context does not vote",
			fetch:      taggedFetch(tagExecutorPayloadFault(errors.New("executor returned status 500"))),
			voteFalse:  true,
			phaseEpoch: 10,
			reqEpoch:   10,
			ctx:        cancelledCtx(),
			wantErr:    true,
		},
		{
			name:       "switch off 500 does not vote",
			fetch:      taggedFetch(tagExecutorPayloadFault(errors.New("executor returned status 500"))),
			voteFalse:  false,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantErr:    true,
		},
		{
			name:       "switch off 404 skipped",
			fetch:      taggedFetch(fmt.Errorf("payload not found: %w", commonvalidation.ErrPayloadGone)),
			voteFalse:  false,
			phaseEpoch: 10,
			reqEpoch:   10,
			wantSkip:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			v := newFaultTestValidator(tt.phaseEpoch, tt.voteFalse, tt.fetch, tt.executeML, tt.thresholds)
			result, err := v.Validate(ctx, faultReq(tt.reqEpoch))
			switch {
			case tt.wantFalse:
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.False(t, result.Valid)
				assert.Equal(t, executorPayloadUnavailableReason, result.Reason)
			case tt.wantSkip:
				require.ErrorIs(t, err, devshardpkg.ErrValidationSkipped)
				assert.Nil(t, result)
			case tt.wantErr:
				require.Error(t, err)
				assert.Nil(t, result)
				assert.False(t, errors.Is(err, devshardpkg.ErrValidationSkipped))
			default:
				t.Fatal("test case must set wantFalse, wantSkip, or wantErr")
			}
		})
	}
}

func cancelledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestValidator_RateLimitAfterRetryVotesFalse(t *testing.T) {
	t.Cleanup(transport.ResetOutboundPeerReleaseForTest)
	retried := classifyPayloadFetchError(context.Background(), fmt.Errorf("%w: %w", errPayloadRateLimitRetried, ErrPayloadRateLimited))
	v := newFaultTestValidator(10, true, taggedFetch(retried), nil, nil)

	result, err := v.Validate(context.Background(), faultReq(10))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.Valid)
	require.Equal(t, executorPayloadUnavailableReason, result.Reason)
	require.Contains(t, fmt.Sprint(result.Details), string(observability.ReasonRateLimited))

	off := newFaultTestValidator(10, false, taggedFetch(retried), nil, nil)
	_, err = off.Validate(context.Background(), faultReq(10))
	require.ErrorIs(t, err, ErrPayloadRateLimited)
}

func TestValidator_UntaggedRateLimitDoesNotVote(t *testing.T) {
	rateLimited := fmt.Errorf("get payload: %w", ErrPayloadRateLimited)
	for _, voteFalse := range []bool{true, false} {
		v := newFaultTestValidator(10, voteFalse, taggedFetch(rateLimited), nil, nil)
		_, err := v.Validate(context.Background(), faultReq(10))
		require.ErrorIs(t, err, ErrPayloadRateLimited)
		require.NotErrorIs(t, err, errExecutorPayloadFault)
		reason, _ := observability.ErrorReason(err, "", "")
		require.Equal(t, observability.ReasonRateLimited, reason)
	}
}

// One participant runs HA replicas under one address. The rate-limit wait
// runs inside Validate, so the replica that waits holds the pending lease
// and a sibling cannot start a second deferral for the same inference.
func TestLeaseValidator_SiblingCannotTakeLeaseDuringRateLimitWait(t *testing.T) {
	store := storage.NewMemory()
	waiting := make(chan struct{})
	resume := make(chan struct{})
	replicaA := NewLeaseValidator(&stubValidator{fn: func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		close(waiting)
		<-resume
		return &devshardpkg.ValidateResult{Valid: false}, nil
	}}, new(chain.Phase), store, storage.LeaseOwner{Address: "validator-addr", InstanceID: "replica-a"}, time.Hour)
	replicaB := NewLeaseValidator(&stubValidator{fn: func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		t.Error("a sibling must not validate while the waiting replica holds the lease")
		return nil, nil
	}}, new(chain.Phase), store, storage.LeaseOwner{Address: "validator-addr", InstanceID: "replica-b"}, time.Hour)

	done := make(chan error, 1)
	go func() {
		_, err := replicaA.Validate(context.Background(), makeReq())
		done <- err
	}()
	<-waiting

	_, err := replicaB.Validate(context.Background(), makeReq())
	var conflict *devshardpkg.LeaseConflict
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "replica-a", conflict.InstanceID)
	require.Equal(t, string(storage.LeaseStatusPending), conflict.Status)

	close(resume)
	require.NoError(t, <-done)
}

func TestExecutorFaultVerdict_DisabledOrCancelled(t *testing.T) {
	phase := new(chain.Phase)
	phase.SetEpoch(10)
	req := faultReq(10)
	err := tagExecutorPayloadFault(errors.New("executor returned status 500"))

	assert.Nil(t, executorFaultVerdict(context.Background(), phase, req, req.EpochID, err, false))
	assert.Nil(t, executorFaultVerdict(cancelledCtx(), phase, req, req.EpochID, err, true))
	assert.Nil(t, executorFaultVerdict(context.Background(), phase, req, req.EpochID, errors.New("local bridge down"), true))
	assert.Nil(t, executorFaultVerdict(context.Background(), phase, req, req.EpochID, transport.ErrPeerNotReady, true))
}

func TestLeaseValidator_PeerNotReadyReleasesForNextAcquire(t *testing.T) {
	held := false
	store := &stubLeases{
		acquireFn: func(context.Context, string, uint64, uint64, storage.LeaseOwner) (bool, error) {
			if held {
				return false, nil
			}
			held = true
			return true, nil
		},
		releaseFn: func(context.Context, string, uint64, uint64, storage.LeaseOwner) error {
			held = false
			return nil
		},
	}
	calls := 0
	c := newTestLeaseValidator(store, func(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
		calls++
		if calls == 1 {
			return nil, transport.ErrPeerNotReady
		}
		return &devshardpkg.ValidateResult{Valid: true}, nil
	})

	_, err := c.Validate(context.Background(), makeReq())
	require.ErrorIs(t, err, transport.ErrPeerNotReady)
	require.Len(t, store.releaseCalls, 1)

	result, err := c.Validate(context.Background(), makeReq())
	require.NoError(t, err)
	require.True(t, result.Valid)
	require.Equal(t, 2, calls)
}

// The D2 window must follow the epoch the payload was actually requested for.
// req.EpochID is zero whenever the caller leaves it unset, and Validate then
// resolves it from the phase.
func TestExecutorFaultVerdict_UnsetRequestEpochUsesResolvedEpoch(t *testing.T) {
	gone := fmt.Errorf("payload not found: %w", commonvalidation.ErrPayloadGone)
	v := newFaultTestValidator(10, true, taggedFetch(gone), nil, nil)

	req := faultReq(0)
	result, err := v.Validate(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.False(t, result.Valid)
	assert.Equal(t, executorPayloadUnavailableReason, result.Reason)
}

func TestExecutorFaultVerdict_TooLargeUsesDistinctReason(t *testing.T) {
	err := tagExecutorPayloadFault(fmt.Errorf("%w: over 1024 bytes", commonvalidation.ErrPayloadTooLarge))
	v := newFaultTestValidator(10, true, taggedFetch(err), nil, nil)

	result, verr := v.Validate(context.Background(), faultReq(10))
	require.NoError(t, verr)
	require.NotNil(t, result)
	assert.False(t, result.Valid)
	assert.Equal(t, executorPayloadUnavailableReason, result.Reason)
	assert.Contains(t, fmt.Sprint(result.Details), "payload_too_large")
}

func TestTruncateCause(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "short", truncateCause("short"))

	long := strings.Repeat("x", maxVerdictCauseBytes*2)
	got := truncateCause(long)
	assert.Len(t, got, maxVerdictCauseBytes+len("...(truncated)"))
	assert.True(t, strings.HasSuffix(got, "...(truncated)"))
}

// Test flow:
// 1. The stored output has one position past the per-position ceiling but passes the mean-distance check.
// 2. On an enforced model the validator votes false.
// 3. On any other model the ceiling check only logs, and the validator votes true.
func TestValidator_Validate_ShortOutputChecksPerModel(t *testing.T) {
	position := func(token string, chosen, alternative float64) string {
		return fmt.Sprintf(`{"token":%q,"logprob":%g,"top_logprobs":[{"token":%q,"logprob":%g},{"token":"999","logprob":%g}]}`, token, chosen, token, chosen, alternative)
	}
	completion := func(outlier bool) []byte {
		positions := make([]string, 10)
		for i := range positions {
			positions[i] = position(fmt.Sprint(i+1), -0.1, -2.5)
		}
		if outlier {
			positions[3] = position("4", -5, -0.01)
		}
		return []byte(`{"id":"test","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","logprobs":{"content":[` + strings.Join(positions, ",") + `]}}]}`)
	}
	fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":16}`), completion(true), nil
	}
	executeML := func(context.Context, string, string, []byte) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(completion(false)))}, nil
	}
	for model, wantValid := range map[string]bool{
		"deepseek-ai/DeepSeek-V4-Flash-0731": false,
		"zai-org/GLM-5.3-Flash":              false,
		"MiniMaxAI/MiniMax-M2.7":             true,
	} {
		t.Run(model, func(t *testing.T) {
			validator := newFaultTestValidator(10, true, fetch, executeML, nil)
			req := faultReq(10)
			req.Model = model
			result, err := validator.Validate(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, wantValid, result.Valid)
		})
	}
}

func TestValidator_Validate_ClientFaultReplayVerdicts(t *testing.T) {
	prompt := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	clientFault := []byte(`{"events":["data: {\"error\":{\"code\":400,\"message\":\"bad\"},\"id\":\"x\"}","data: [DONE]"]}`)
	hiddenOutputThenFault := []byte(`{"events":["data: {\"choices\":[{\"delta\":{},\"index\":0,\"logprobs\":{\"content\":[{\"token\":\"42\",\"logprob\":-0.5,\"top_logprobs\":[{\"token\":\"42\",\"logprob\":-0.5}]}]}}],\"id\":\"x\"}","data: {\"error\":{\"code\":400,\"message\":\"bad\"},\"id\":\"x\"}","data: [DONE]"]}`)
	for _, tc := range []struct {
		name         string
		stored       []byte
		replayStatus int
		wantEnforced bool
		wantValid    bool
	}{
		{name: "replay rejects too", stored: clientFault, replayStatus: http.StatusBadRequest, wantValid: true},
		{name: "replay serves", stored: clientFault, replayStatus: http.StatusOK},
		{name: "hidden output before the fault takes the output replay", stored: hiddenOutputThenFault, replayStatus: http.StatusBadRequest, wantEnforced: true, wantValid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var replayed map[string]any
			fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return prompt, tc.stored, nil
			}
			executeML := func(_ context.Context, _ string, _ string, body []byte) (*http.Response, error) {
				require.NoError(t, json.Unmarshal(body, &replayed))
				return &http.Response{StatusCode: tc.replayStatus, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"answer"}}]}`))}, nil
			}
			req := faultReq(10)
			req.InputTokens, req.OutputTokens = 0, 0
			result, err := newFaultTestValidator(10, true, fetch, executeML, nil).Validate(context.Background(), req)
			require.NoError(t, err)
			require.Equal(t, tc.wantValid, result.Valid)
			require.NotNil(t, replayed)
			_, enforced := replayed["enforced_tokens"]
			require.Equal(t, tc.wantEnforced, enforced)
		})
	}
}
