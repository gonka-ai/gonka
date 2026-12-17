package user

import (
	"crypto/sha256"
	"sync"
	"time"

	"devshard/types"
)

// ServedStreamFacts describes the attempt's stream independently of host scoring.
type ServedStreamFacts struct {
	Hashes              [][sha256.Size]byte
	Text                ServedText
	Empty               bool
	TokensBurned        bool
	ProvesExecutorError bool
	StartedAt           time.Time
	CompletedAt         time.Time
	// JudgeUsage is the gateway's pure check of a bound stream against a Finish.
	JudgeUsage func(record *types.InferenceRecord, inputTokens, outputTokens uint64) UsageChallengeComparison
}

type UsageChallengeComparison struct {
	Reason        types.UsageChallengeReason
	ClaimedTokens uint64
	TokenBound    uint64
}

// ServedText is the local byte measurement of choice zero in one attempt.
type ServedText struct {
	// Measured indicates the attempt used a byte-counting classifier.
	Measured bool
	// Unmeasured indicates some of the data needed for a complete count was lost.
	Unmeasured bool
	Bytes      uint64
	ToolCalls  uint64
	Arguments  uint64
}

// UsageChallengePoCCheck identifies the participant and the interval of the empty attempt.
type UsageChallengePoCCheck struct {
	Participant string
	StartedAt   time.Time
	CompletedAt time.Time
}

// UsageChallengePoC reports whether it started a bounded check that calls done asynchronously once even on cancellation.
type UsageChallengePoC interface {
	CheckEmptyStream(check UsageChallengePoCCheck, done func(UsageChallengePoCResult)) bool
}

// UsageChallengeEvent reports the disposition of one attempt, opening or poll.
type UsageChallengeEvent struct {
	EscrowID   string
	Nonce      uint64
	DiffNonce  uint64
	Reason     types.UsageChallengeReason
	Stage      UsageChallengeStage
	Detail     UsageChallengeDetail
	Outcome    types.UsageChallengeOutcome
	VoteReason types.UsageChallengeInconclusiveReason
	Verifier   string

	Model                string
	HasEvidence          bool
	DeclaredOutputTokens uint64
	StreamHashes         int
	ClaimedTokens        uint64
	TokenBound           uint64
}

// UsageChallengePollResult carries readiness, the next mark or window end, and the starting floor of an assigned retry.
type UsageChallengePollResult struct {
	Outcome        UsageChallengePollOutcome
	Applied        bool
	NextMarkMs     int64
	Detail         UsageChallengeDetail
	AttemptFloorMs int64
}

type usageChallengeSession struct {
	usageChallengePoC      UsageChallengePoC
	usageChallengeOpenings map[uint64]*usageChallengeOpening
	usageChallengePolls    map[uint64]*usageChallengePoll
	usageChallengeRuns     sync.WaitGroup

	usageChallengeInvalidated func(string, uint64)
}

// UsageChallengeSink supplies the gateway's challenge schedule and transaction builders independently of timeout support.
type UsageChallengeSink interface {
	HoldUsageChallenge(escrowID string) (release func(), ok bool)
	RegisterUsageChallenge(escrowID string, nonce uint64, reason types.UsageChallengeReason, markMs int64, release func()) bool
	CancelUsageChallenge(escrowID string, nonce uint64, detail string)
	ReportUsageChallenge(event UsageChallengeEvent)
	UsageOpening(uint64, types.UsageChallengeReason) *types.DevshardTx
	UsageAnswer(uint64, *types.UsageChallengeVote, []*types.UsageChallengeRPCFailure) *types.DevshardTx
	UsageFailures(*types.InferenceRecord, map[string]*types.UsageChallengeRPCFailure, string, bool) []*types.UsageChallengeRPCFailure
	UsageBatch(uint64, *types.InferenceRecord, []*types.UsageChallengeVote, map[string]*types.UsageChallengeRPCFailure, bool) *types.DevshardTx
}

func (s *Session) usageSink() UsageChallengeSink {
	sink, _ := s.timeoutSink.(UsageChallengeSink)
	return sink
}
