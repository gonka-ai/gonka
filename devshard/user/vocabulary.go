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
