package metrics

import (
	"maps"
	"slices"

	"devshard/cmd/gateway/timeouts"
	"devshard/heightsync"
	"devshard/host"
	"devshard/types"
	"devshard/user"
)

// What a height-sync exchange carried, and how many bits a peer-seen bitmap byte holds.
const (
	exchangeTotal       = "total"
	exchangeWithSection = "section"
	exchangeWithStamp   = "stamp"
	exchangeAgreed      = "agree"

	bitsPerByte = 8
)

// What one sweep tick did with the nonces it found.
const (
	sweepOutcomeApplied = "applied"
	sweepOutcomeFailed  = "failed"
)

// Why a store writer lost a row: shed on a full queue or a closed writer, or refused by the database.
const (
	lostCauseShed        = "shed"
	lostCauseWriteFailed = "write_failed"
)

// Why an active escrow's session would not open; any other cause is UnopenedOther. See operations.md, "Boot".
const (
	UnopenedLocalState = "local_state_unrecoverable"
	UnopenedKeyMissing = "private_key_missing"
	UnopenedChain      = "chain_unavailable"
	UnopenedDraining   = "draining"
	UnopenedOther      = "other"
)

func unopenedReasonLabel(reason string) string {
	switch reason {
	case UnopenedLocalState, UnopenedKeyMissing, UnopenedChain, UnopenedDraining:
		return reason
	}
	return UnopenedOther
}

// What a verifier's error-miss reject cause is folded to. See README.md, "Cardinality in practice".
const missRejectOther = "other"

func missRejectCauseLabel(cause string) string {
	label := metricLabel(cause, labelUnknown)
	switch label {
	case host.ErrorTimeoutRejectNoFinishTx, host.ErrorTimeoutRejectNoPayload, host.ErrorTimeoutRejectSig,
		host.ErrorTimeoutRejectHashMismatch, host.ErrorTimeoutRejectNotErrorBody, labelUnknown:
		return label
	}
	return missRejectOther
}

func UsageChallengeReasonLabel(reason types.UsageChallengeReason) string {
	switch reason {
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND:
		return "stream_unbound"
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM:
		return "empty_stream"
	default:
		return labelUnknown
	}
}

func UsageChallengeOutcomeLabel(outcome types.UsageChallengeOutcome) string {
	switch outcome {
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID:
		return "valid"
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION:
		return "violation"
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER:
		return "inconclusive_verifier"
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD:
		return "inconclusive_record"
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_UNSPECIFIED:
		return ""
	default:
		return labelUnknown
	}
}

func UsageChallengeVoteReasonLabel(reason types.UsageChallengeInconclusiveReason) string {
	switch reason {
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH:
		return "verifier_fetch"
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED:
		return "fetch_blame_disabled"
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED:
		return "payload_expired"
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR:
		return "terminal_error"
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_UNSPECIFIED:
		return ""
	default:
		return labelUnknown
	}
}

// Keep diagnostics outside the label vocabulary from adding unbounded series.
func usageChallengePollOutcomeLabel(stage user.UsageChallengeStage, outcome types.UsageChallengeOutcome, detail string) string {
	if outcome != 0 && (stage != user.UsageChallengeRefused || detail == "") {
		return UsageChallengeOutcomeLabel(outcome)
	}
	if detail == "" || detail == labelUnknown || user.IsUsageChallengeDetail(detail) || timeouts.IsScheduleDetail(detail) {
		return detail
	}
	return "other"
}

// What a probe wave did.
const (
	HostPingTickStarted = "started"
	HostPingTickSkipped = "skipped"
)

// What a host's RPC stats report is folded to, and the labels they are exported under. See ../hostrpc/README.md.
const (
	hostRPCOther          = "other"
	hostRPCReconnectWatch = "watch"
	hostRPCReconnectTTL   = "ttl"
	hostRPCAttachFloor    = "floor"
	hostRPCAttachOrigin   = "origin"
	hostRPCParticipant    = "participant_key"
	hostRPCEndpoint       = "endpoint"
	hostRPCZone           = "zone"
	hostRPCReason         = "reason"
)

// See README.md, "Race labels".
const (
	outcomeFailure = "failure"

	statusNoCode = "0"

	reasonNone             = "none"
	reasonNoAttempts       = "no_attempts"
	reasonEscrowMissing    = "escrow_missing"
	reasonBalanceExhausted = "balance_exhausted"
	reasonReplyRefused     = "reply_refused"
)

// The host sync states and anchor kinds one escrow's height-sync series are labelled with.
var (
	syncStates  = slices.Sorted(maps.Values(types.SyncState_name))
	anchorKinds = []string{heightsync.AnchorKindCadence, heightsync.AnchorKindHeartbeat, heightsync.AnchorKindForced, heightsync.AnchorKindResponse}
)
