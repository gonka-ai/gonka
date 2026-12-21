package user

// The words TimeoutResult uses for how a timeout ended and why.
const (
	TimeoutOutcomeSkipped              = "skipped"
	TimeoutOutcomeApplied              = "applied"
	TimeoutOutcomeVoteCollectionFailed = "vote_collection_failed"
	TimeoutOutcomeDiffSendFailed       = "diff_send_failed"
	TimeoutOutcomeInsufficientVotes    = "insufficient_votes"
	TimeoutDetailNonceClosed           = "nonce_closed"
	TimeoutDetailNonceCapReached       = "nonce_cap_reached"
	TimeoutDetailNotArmed              = "timeout_not_armed"
	TimeoutDetailContextCanceled       = "context_canceled"
	TimeoutDetailConfirmedBeforeVote   = "confirmed_before_vote"
	TimeoutDetailDeadlineNotDue        = "deadline_not_due"
	TimeoutDetailDiffDeliveryFailed    = "timeout_diff_delivery_failed"
	TimeoutDetailNotApplied            = "timeout_not_applied"
	TimeoutDetailVoteWeightShort       = "vote_weight_short"
)

// UsageChallengeDetail identifies the disposition of a challenge step.
type UsageChallengeDetail string

const (
	UsageChallengeDetailVersionUnsupported     UsageChallengeDetail = "version_unsupported"
	UsageChallengeDetailSessionNotActive       UsageChallengeDetail = "session_not_active"
	UsageChallengeDetailSessionClosed          UsageChallengeDetail = "session_closed"
	UsageChallengeDetailNonceCapReached        UsageChallengeDetail = "nonce_cap_reached"
	UsageChallengeDetailInsufficientFee        UsageChallengeDetail = "insufficient_fee"
	UsageChallengeDetailInferenceSealed        UsageChallengeDetail = "inference_sealed"
	UsageChallengeDetailInferenceNotFinished   UsageChallengeDetail = "inference_not_finished"
	UsageChallengeDetailAlreadyOpened          UsageChallengeDetail = "already_opened"
	UsageChallengeDetailMLVoteApplied          UsageChallengeDetail = "ml_vote_applied"
	UsageChallengeDetailNoVerifier             UsageChallengeDetail = "no_verifier"
	UsageChallengeDetailHoldUnavailable        UsageChallengeDetail = "hold_unavailable"
	UsageChallengeDetailScheduleUnavailable    UsageChallengeDetail = "schedule_unavailable"
	UsageChallengeDetailOpeningRejected        UsageChallengeDetail = "opening_rejected"
	UsageChallengeDetailPoCUnknown             UsageChallengeDetail = "poc_unknown"
	UsageChallengeDetailPoCStopped             UsageChallengeDetail = "poc_stopped"
	UsageChallengeDetailPoCExplainsEmptyStream UsageChallengeDetail = "poc_explains_empty_stream"
	UsageChallengeDetailFloorUnknown           UsageChallengeDetail = "floor_unknown"
	UsageChallengeDetailSessionBusy            UsageChallengeDetail = "session_busy"
	UsageChallengeDetailMLHistoryPending       UsageChallengeDetail = "ml_history_pending"
	UsageChallengeDetailRPCCanceled            UsageChallengeDetail = "rpc_canceled"
	UsageChallengeDetailChallengeClosed        UsageChallengeDetail = "challenge_closed"
	UsageChallengeDetailCPUClosed              UsageChallengeDetail = "cpu_closed"
	UsageChallengeDetailMLClosed               UsageChallengeDetail = "ml_closed"
	UsageChallengeDetailVoteRejected           UsageChallengeDetail = "vote_rejected"
	UsageChallengeDetailNoSignedVotes          UsageChallengeDetail = "no_signed_votes"
	UsageChallengeDetailBelowThreshold         UsageChallengeDetail = "below_threshold"
	UsageChallengeDetailInvalidated            UsageChallengeDetail = "invalidated"
	UsageChallengeDetailHistoryApplied         UsageChallengeDetail = "history_applied"
	UsageChallengeDetailHistoryRejected        UsageChallengeDetail = "history_rejected"
	UsageChallengeDetailRPCInvalidArgument     UsageChallengeDetail = "rpc_invalid_argument"
	UsageChallengeDetailRPCUnimplemented       UsageChallengeDetail = "rpc_unimplemented"
)

// IsUsageChallengeDetail reports one of the details above, so a metric can keep its label set bounded.
func IsUsageChallengeDetail(detail UsageChallengeDetail) bool {
	switch detail {
	case UsageChallengeDetailVersionUnsupported, UsageChallengeDetailSessionNotActive, UsageChallengeDetailSessionClosed,
		UsageChallengeDetailNonceCapReached, UsageChallengeDetailInsufficientFee, UsageChallengeDetailInferenceSealed,
		UsageChallengeDetailInferenceNotFinished, UsageChallengeDetailAlreadyOpened, UsageChallengeDetailMLVoteApplied,
		UsageChallengeDetailNoVerifier, UsageChallengeDetailHoldUnavailable, UsageChallengeDetailScheduleUnavailable,
		UsageChallengeDetailOpeningRejected, UsageChallengeDetailPoCUnknown, UsageChallengeDetailPoCStopped,
		UsageChallengeDetailPoCExplainsEmptyStream, UsageChallengeDetailFloorUnknown, UsageChallengeDetailSessionBusy,
		UsageChallengeDetailMLHistoryPending, UsageChallengeDetailRPCCanceled, UsageChallengeDetailChallengeClosed,
		UsageChallengeDetailCPUClosed, UsageChallengeDetailMLClosed, UsageChallengeDetailVoteRejected,
		UsageChallengeDetailNoSignedVotes, UsageChallengeDetailBelowThreshold, UsageChallengeDetailInvalidated,
		UsageChallengeDetailHistoryApplied, UsageChallengeDetailHistoryRejected, UsageChallengeDetailRPCInvalidArgument,
		UsageChallengeDetailRPCUnimplemented:
		return true
	default:
		return false
	}
}

// UsageChallengeDecision is empty when the attempt can give rise to a dispute.
type UsageChallengeDecision string

const (
	UsageChallengeEligible     UsageChallengeDecision = ""
	UsageChallengeNoReceipt    UsageChallengeDecision = "no_receipt"
	UsageChallengePhaseAborted UsageChallengeDecision = "poc_aborted"
)

// UsageChallengePoCResult describes whether proof of compute explains an empty attempt.
type UsageChallengePoCResult uint8

const (
	UsageChallengePoCUnknown UsageChallengePoCResult = iota
	UsageChallengePoCExplains
	UsageChallengePoCDoesNotExplain
)

// UsageChallengeStage names the lifecycle step reported by the session.
type UsageChallengeStage string

const (
	UsageChallengeTriggered    UsageChallengeStage = "triggered"
	UsageChallengeApplied      UsageChallengeStage = "applied"
	UsageChallengeSkipped      UsageChallengeStage = "skipped"
	UsageChallengeAnswered     UsageChallengeStage = "answered"
	UsageChallengeBatch        UsageChallengeStage = "batch"
	UsageChallengeHistory      UsageChallengeStage = "history"
	UsageChallengeFinished     UsageChallengeStage = "finished"
	UsageChallengeInconclusive UsageChallengeStage = "inconclusive"
	UsageChallengeRefused      UsageChallengeStage = "refused"
)

// UsageChallengePollOutcome identifies how the caller should schedule further work.
type UsageChallengePollOutcome uint8

const (
	UsageChallengePollDone UsageChallengePollOutcome = iota
	UsageChallengePollWait
	UsageChallengePollNext
	UsageChallengePollRepeat
	UsageChallengePollReady
)

type verificationReason string

const (
	verificationUsageChallenge verificationReason   = "usage_challenge"
	noUsageVerifier                                 = ""
	noUsageDetail              UsageChallengeDetail = ""
)
