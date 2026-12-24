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

const (
	challengeStreamUnbound         challengeLabel = "stream_unbound"
	challengeEmptyStream           challengeLabel = "empty_stream"
	challengeValid                 challengeLabel = "valid"
	challengeViolation             challengeLabel = "violation"
	challengeInconclusiveVerifier  challengeLabel = "inconclusive_verifier"
	challengeInconclusiveRecord    challengeLabel = "inconclusive_record"
	challengeVerifierFetch         challengeLabel = "verifier_fetch"
	challengeFetchBlameDisabled    challengeLabel = "fetch_blame_disabled"
	challengePayloadExpired        challengeLabel = "payload_expired"
	challengeTerminalError         challengeLabel = "terminal_error"
	challengeOutputAboveBytes      challengeLabel = "output_above_bytes"
	challengeInputAboveBytes       challengeLabel = "input_above_bytes"
	challengeUnmeasured            challengeLabel = "unmeasured"
	challengeNoRender              challengeLabel = "no_render"
	challengeRenderBusy            challengeLabel = "render_busy"
	challengeRenderUnavailable     challengeLabel = "render_unavailable"
	challengeRenderAmbiguous       challengeLabel = "render_ambiguous"
	challengeRenderFailed          challengeLabel = "render_failed"
	challengeTruncatedToolArgument challengeLabel = "truncated_tool_argument"
	challengeAllowanceUnavailable  challengeLabel = "allowance_unavailable"
	challengeAbsent                challengeLabel = ""
	challengeOther                 challengeLabel = "other"
)

type challengeLabel string

// UsageChallengeReasonLabel returns a bounded label for the trigger.
func UsageChallengeReasonLabel(reason types.UsageChallengeReason) challengeLabel {
	switch reason {
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND:
		return challengeStreamUnbound
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM:
		return challengeEmptyStream
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES:
		return challengeOutputAboveBytes
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES:
		return challengeInputAboveBytes
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED:
		return challengeUnmeasured
	default:
		return labelUnknown
	}
}

// UsageChallengeOutcomeLabel returns a bounded label for the CPU verdict.
func UsageChallengeOutcomeLabel(outcome types.UsageChallengeOutcome) challengeLabel {
	switch outcome {
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID:
		return challengeValid
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION:
		return challengeViolation
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER:
		return challengeInconclusiveVerifier
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD:
		return challengeInconclusiveRecord
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_UNSPECIFIED:
		return challengeAbsent
	default:
		return labelUnknown
	}
}

// UsageChallengeVoteReasonLabel returns a bounded label for the reason for an inconclusive vote.
func UsageChallengeVoteReasonLabel(reason types.UsageChallengeInconclusiveReason) challengeLabel {
	switch reason {
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH:
		return challengeVerifierFetch
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED:
		return challengeFetchBlameDisabled
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED:
		return challengePayloadExpired
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR:
		return challengeTerminalError
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER:
		return challengeNoRender
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY:
		return challengeRenderBusy
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_UNAVAILABLE:
		return challengeRenderUnavailable
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS:
		return challengeRenderAmbiguous
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED:
		return challengeRenderFailed
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT:
		return challengeTruncatedToolArgument
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_ALLOWANCE_UNAVAILABLE:
		return challengeAllowanceUnavailable
	case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_UNSPECIFIED:
		return challengeAbsent
	default:
		return labelUnknown
	}
}

func usageChallengePollOutcomeLabel(stage user.UsageChallengeStage, outcome types.UsageChallengeOutcome, detail user.UsageChallengeDetail) string {
	if outcome != types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_UNSPECIFIED && (stage != user.UsageChallengeRefused || detail == user.UsageChallengeDetail(challengeAbsent)) {
		return string(UsageChallengeOutcomeLabel(outcome))
	}
	return usageChallengeDetailLabel(detail)
}

func usageChallengeDetailLabel(detail user.UsageChallengeDetail) string {
	if detail == user.UsageChallengeDetail(challengeAbsent) || detail == labelUnknown || user.IsUsageChallengeDetail(detail) || timeouts.IsScheduleDetail(string(detail)) {
		return string(detail)
	}
	return string(challengeOther)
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
