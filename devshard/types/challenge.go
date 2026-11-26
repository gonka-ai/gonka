package types

// StructuralChallengeKind reports whether kind may invalidate through
// MsgChallenge. VALIDATION stays on MsgValidation. UNSPECIFIED and any
// other value are refused.
func StructuralChallengeKind(kind ChallengeKind) bool {
	switch kind {
	case ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT:
		return true
	default:
		return false
	}
}

// StructuralStrikeKindLabel is the metric / log label for an applied
// structural strike (Step 2b). Settlement fields stay unchanged until Step 16.
func StructuralStrikeKindLabel(kind ChallengeKind) string {
	switch kind {
	case ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK:
		return "empty_chunk"
	case ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH:
		return "signed_count"
	case ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT:
		return "token_count"
	case ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT:
		return "context_limit"
	case ChallengeKind_CHALLENGE_KIND_VALIDATION:
		return "validation"
	default:
		return "unspecified"
	}
}

// ChallengeFaultLabel is the metric label for one Case 1 vote.
func ChallengeFaultLabel(fault ChallengeFault) string {
	switch fault {
	case ChallengeFault_CHALLENGE_FAULT_NONE:
		return "none"
	case ChallengeFault_CHALLENGE_FAULT_STRIKE:
		return "strike"
	default:
		return "unspecified"
	}
}
