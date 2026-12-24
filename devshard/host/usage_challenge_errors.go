package host

import "errors"

// ErrUsageChallengeUnsupported and the admission errors identify distinct verification failures for the RPC adapter.
var (
	ErrUsageChallengeUnsupported     = errors.New("usage challenge verification is unsupported")
	ErrUsageChallengeNotAdmitted     = errors.New("usage challenge verifier is not admitted")
	ErrUsageChallengeCatchUp         = errors.New("usage challenge catch-up failed")
	ErrUsageChallengeInvalidFailures = errors.New("invalid usage challenge RPC failures")
)
