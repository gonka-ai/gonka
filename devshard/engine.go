package devshard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// See docs/engine-contract.md, "Lease conflicts".
var ErrValidationAlreadyLeased = errors.New("validation lease already held")

const (
	LeaseStatusPending   = "pending"
	LeaseStatusSubmitted = "submitted"
	LeaseStatusSkipped   = "skipped"
)

type LeaseConflict struct {
	Status     string
	Owner      string
	InstanceID string
	Hostname   string
	ClaimedAt  time.Time
	Stale      bool
	Detail     string
}

const LeaseRowAbsentDetail = "row absent when read; already released"

func (e *LeaseConflict) ReleasedBeforeRead() bool {
	return e != nil && !e.Observed() && e.Detail == LeaseRowAbsentDetail
}

func (e *LeaseConflict) Observed() bool {
	return e != nil && e.Status != ""
}

func (e *LeaseConflict) OwnerIsSelf(address, instanceID string) bool {
	if e == nil || instanceID == "" || e.InstanceID == "" {
		return false
	}
	return e.Owner == address && e.InstanceID == instanceID
}

func (e *LeaseConflict) Error() string {
	if e == nil {
		return ErrValidationAlreadyLeased.Error()
	}
	var b strings.Builder
	b.WriteString(ErrValidationAlreadyLeased.Error())
	if !e.Observed() {
		detail := e.Detail
		if detail == "" {
			detail = "row not read"
		}
		return b.String() + ": " + detail
	}
	fmt.Fprintf(&b, ": status=%s", e.Status)
	if e.Owner != "" {
		fmt.Fprintf(&b, " owner=%s", e.Owner)
	}
	if e.InstanceID != "" {
		fmt.Fprintf(&b, " instance_id=%s", e.InstanceID)
	}
	if e.Hostname != "" {
		fmt.Fprintf(&b, " hostname=%s", e.Hostname)
	}
	if !e.ClaimedAt.IsZero() {
		fmt.Fprintf(&b, " claimed_at=%s age=%s",
			e.ClaimedAt.UTC().Format(time.RFC3339), time.Since(e.ClaimedAt).Truncate(time.Second))
	}
	if e.Stale {
		b.WriteString(" stale=true")
	}
	return b.String()
}

func (e *LeaseConflict) Unwrap() error { return ErrValidationAlreadyLeased }

var ErrValidationLeaseAbandoned = errors.New("validation lease abandoned")

var ErrValidationLeaseTTLExceeded = errors.New("elapsed since acquire exceeds lease TTL")

var ErrValidationDeferred = errors.New("validation deferred: no credit")

var ErrValidationSkipped = errors.New("devshard validation skipped")

// See docs/engine-contract.md, "Execution and recovery".
type InferenceEngine interface {
	Execute(ctx context.Context, req ExecuteRequest) (*ExecuteResult, error)
}

// See docs/engine-contract.md, "Validation engine".
type ValidationEngine interface {
	Validate(ctx context.Context, req ValidateRequest) (*ValidateResult, error)
}

type ValidationAvailability interface {
	CanValidate(model string) bool
}

func CanValidate(v ValidationEngine, model string) bool {
	gate, ok := v.(ValidationAvailability)
	return !ok || gate.CanValidate(model)
}

type ValidationCompletionRecorder interface {
	AllowValidationSubmit(ctx context.Context, escrowID string, inferenceID uint64) error
	MarkValidationSubmitted(ctx context.Context, escrowID string, inferenceID uint64) error
	ReleaseValidationLease(ctx context.Context, escrowID string, inferenceID uint64) error
}
