package bridge

import (
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	ErrNotImplemented      = errors.New("not implemented")
	ErrEscrowNotFound      = errors.New("escrow not found")
	ErrParticipantNotFound = errors.New("participant not found")
	ErrEscrowSettled       = errors.New("escrow already settled")
	ErrChainUnavailable    = errors.New("chain unavailable")
	ErrEscrowLookupLimited = errors.New("too many escrow lookups")
)

// See README.md, "Errors and retries".
func ClassifyQueryError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrEscrowNotFound) || errors.Is(err, ErrParticipantNotFound) ||
		errors.Is(err, ErrChainUnavailable) || errors.Is(err, ErrEscrowSettled) {
		return err
	}
	switch status.Code(err) {
	case codes.NotFound:
		return ErrEscrowNotFound
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.ResourceExhausted, codes.Aborted:
		return fmt.Errorf("%w: %w", ErrChainUnavailable, err)
	case codes.InvalidArgument, codes.PermissionDenied, codes.Unauthenticated, codes.FailedPrecondition, codes.AlreadyExists:
		return err
	default:
		return fmt.Errorf("%w: %w", ErrChainUnavailable, err)
	}
}
