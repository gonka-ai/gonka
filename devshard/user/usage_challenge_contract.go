package user

import (
	"time"

	"devshard/types"
)

// ServedStreamFacts describes the attempt's stream independently of host scoring.
type ServedStreamFacts struct {
	Hashes              [][32]byte
	Empty               bool
	TokensBurned        bool
	ProvesExecutorError bool
	StartedAt           time.Time
	CompletedAt         time.Time
}

// UsageChallengeDecision is empty when the attempt can give rise to a dispute.
type UsageChallengeDecision string

const (
	UsageChallengeEligible     UsageChallengeDecision = ""
	UsageChallengeNoReceipt    UsageChallengeDecision = "no_receipt"
	UsageChallengePhaseAborted UsageChallengeDecision = "poc_aborted"
)

type UsageChallengePoCCheck struct {
	Participant string
	StartedAt   time.Time
	CompletedAt time.Time
}

type UsageChallengePoCResult uint8

const (
	UsageChallengePoCUnknown UsageChallengePoCResult = iota
	UsageChallengePoCExplains
	UsageChallengePoCDoesNotExplain
)

// UsageChallengePoC starts a bounded check and calls done once asynchronously,
// including on cancellation. It returns false when shutdown prevents starting.
type UsageChallengePoC interface {
	CheckEmptyStream(check UsageChallengePoCCheck, done func(UsageChallengePoCResult)) bool
}

type UsageChallengeEvent struct {
	EscrowID   string
	Nonce      uint64
	DiffNonce  uint64
	Reason     types.UsageChallengeReason
	Stage      UsageChallengeStage
	Detail     string
	Outcome    types.UsageChallengeOutcome
	VoteReason types.UsageChallengeInconclusiveReason
	Verifier   string

	Model                string
	DeclaredOutputTokens uint64
	StreamHashes         int
}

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

type UsageChallengePollOutcome uint8

const (
	UsageChallengePollDone UsageChallengePollOutcome = iota
	UsageChallengePollWait
	UsageChallengePollNext
	UsageChallengePollRepeat
	UsageChallengePollReady
)

// UsageChallengePollResult reports readiness or the result of a polling operation.
// NextMarkMs is used when waiting for a successor's protocol window.
// For an assigned retry, NextMarkMs is the window end and AttemptFloorMs is
// the applied floor at the start of that attempt.
type UsageChallengePollResult struct {
	Outcome        UsageChallengePollOutcome
	Applied        bool
	NextMarkMs     int64
	Detail         string
	AttemptFloorMs int64
}
