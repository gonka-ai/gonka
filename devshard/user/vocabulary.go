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

// The words a usage challenge event and its poll use for why a step did not go on.
const (
	UsageChallengeDetailVersionUnsupported     = "version_unsupported"
	UsageChallengeDetailSessionNotActive       = "session_not_active"
	UsageChallengeDetailSessionClosed          = "session_closed"
	UsageChallengeDetailNonceCapReached        = "nonce_cap_reached"
	UsageChallengeDetailInsufficientFee        = "insufficient_fee"
	UsageChallengeDetailInferenceSealed        = "inference_sealed"
	UsageChallengeDetailInferenceNotFinished   = "inference_not_finished"
	UsageChallengeDetailAlreadyOpened          = "already_opened"
	UsageChallengeDetailMLVoteApplied          = "ml_vote_applied"
	UsageChallengeDetailNoVerifier             = "no_verifier"
	UsageChallengeDetailHoldUnavailable        = "hold_unavailable"
	UsageChallengeDetailScheduleUnavailable    = "schedule_unavailable"
	UsageChallengeDetailOpeningRejected        = "opening_rejected"
	UsageChallengeDetailPoCUnknown             = "poc_unknown"
	UsageChallengeDetailPoCStopped             = "poc_stopped"
	UsageChallengeDetailPoCExplainsEmptyStream = "poc_explains_empty_stream"
	UsageChallengeDetailFloorUnknown           = "floor_unknown"
	UsageChallengeDetailSessionBusy            = "session_busy"
	UsageChallengeDetailMLHistoryPending       = "ml_history_pending"
	UsageChallengeDetailRPCCanceled            = "rpc_canceled"
	UsageChallengeDetailChallengeClosed        = "challenge_closed"
	UsageChallengeDetailCPUClosed              = "cpu_closed"
	UsageChallengeDetailMLClosed               = "ml_closed"
	UsageChallengeDetailVoteRejected           = "vote_rejected"
	UsageChallengeDetailNoSignedVotes          = "no_signed_votes"
	UsageChallengeDetailBelowThreshold         = "below_threshold"
	UsageChallengeDetailInvalidated            = "invalidated"
	UsageChallengeDetailHistoryApplied         = "history_applied"
	UsageChallengeDetailHistoryRejected        = "history_rejected"
	UsageChallengeDetailRPCInvalidArgument     = "rpc_invalid_argument"
	UsageChallengeDetailRPCUnimplemented       = "rpc_unimplemented"
)

// IsUsageChallengeDetail reports one of the details above, so a metric can keep its label set bounded.
func IsUsageChallengeDetail(detail string) bool {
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
