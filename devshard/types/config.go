package types

const (
	defaultInferenceSealGraceMultiplier = 1 // for tests
	minInferenceSealGraceNonces         = 20
	// DefaultInferenceSealGraceSeconds is the extra state-clock grace after
	// ExecutionTimeout before sealing stale-finished inferences.
	// The Finished clock gate is
	// stateClock - ConfirmedAt >= InferenceSealGraceSeconds + ExecutionTimeout.
	// Must match inference-chain DefaultDevshardInferenceSealGraceSeconds (3600 = 1 hour).
	DefaultInferenceSealGraceSeconds = 3600
	// DefaultAutoSealEveryNNonces is how often auto-seal runs during Active phase.
	// Must match inference-chain DefaultDevshardAutoSealEveryNNonces.
	DefaultAutoSealEveryNNonces uint32 = 150
	// DefaultValidationRate is used when the escrow carries no rate. It is not
	// the chain default: inference-chain DefaultDevshardValidationRate is 1000.
	DefaultValidationRate uint32 = 5000
	// DefaultRefusalTimeoutSeconds is how long a host may hold an inference before verifiers vote to refuse it.
	DefaultRefusalTimeoutSeconds = 10
	// DefaultExecutionTimeoutSeconds is how long the chain still settles an inference. Work held past it
	// can no longer be paid for, so callers bound their own waits by it.
	DefaultExecutionTimeoutSeconds = 32 * 60
	// RefusalProofWindowSeconds is how long past its refusal deadline a pending
	// inference waits for the executor to answer a verifier's refusal check.
	// After it, verifiers vote from the evidence they already hold.
	RefusalProofWindowSeconds = 5 * 60
	// ChatFrameUnset means a Join or SignEvery field should take its default.
	ChatFrameUnset uint32 = 0
	// DefaultChatFrameJoin is how many content tokens share one gzip chunk
	// after the first. Must match inference-chain DefaultDevshardChatFrameJoin.
	DefaultChatFrameJoin uint32 = 5
	// DefaultChatFrameSignEvery is how many content tokens share one signature.
	// The escrow stores this token count; it is not a chunk count and is not scaled by Join.
	DefaultChatFrameSignEvery uint32 = 61
	// MaxChatFrameJoin bounds Join on a schedule the gateway or a request sets.
	// A joined group holds tokens until it fills. The inter-chunk stall does not grow with Join.
	MaxChatFrameJoin uint32 = 64
	// MinChatFrameSignEvery is the fewest content tokens per signature.
	// Eleven tokens of the shortest 47-byte content event clear the verifier's
	// 512-byte cadence (11×47 = 517). Zero still means the default.
	MinChatFrameSignEvery uint32 = 11
	// MaxChatFrameSignEvery bounds how many content tokens can pass between signatures.
	MaxChatFrameSignEvery uint32 = 4096
)

// DefaultInferenceSealGraceNonces returns the canonical seal grace for a session group.
// Phase 1 uses a nonce gate of 10 * groupSize with a floor of 20 so small
// groups still leave enough room for post-terminal traffic before sealing.
func DefaultInferenceSealGraceNonces(groupSize int) uint32 {
	grace := groupSize * defaultInferenceSealGraceMultiplier
	if grace < minInferenceSealGraceNonces {
		grace = minInferenceSealGraceNonces
	}
	return uint32(grace)
}

// NormalizeSessionConfig applies derived defaults that must be fixed once a
// session is created. Zero values that have protocol meaning (such as timeout=0)
// are preserved; only fields with explicit "unset means use canonical default"
// semantics are filled here.
func NormalizeSessionConfig(cfg SessionConfig, groupSize int) SessionConfig {
	if cfg.InferenceSealGraceNonces == 0 {
		cfg.InferenceSealGraceNonces = DefaultInferenceSealGraceNonces(groupSize)
	}
	if cfg.InferenceSealGraceSeconds == 0 {
		cfg.InferenceSealGraceSeconds = DefaultInferenceSealGraceSeconds
	}
	if cfg.AutoSealEveryNNonces == 0 {
		cfg.AutoSealEveryNNonces = DefaultAutoSealEveryNNonces
	}
	cfg.ChatFrameJoin, cfg.ChatFrameSignEvery = NormalizeChatFrameSchedule(cfg.ChatFrameJoin, cfg.ChatFrameSignEvery)
	return cfg
}

// NormalizeChatFrameSchedule fills an unset join or sign-every with its default, clamps join to MaxChatFrameJoin, and clamps sign-every into [MinChatFrameSignEvery, MaxChatFrameSignEvery]. Zero is unset.
func NormalizeChatFrameSchedule(join, signEvery uint32) (uint32, uint32) {
	if join == ChatFrameUnset {
		join = DefaultChatFrameJoin
	}
	if join > MaxChatFrameJoin {
		join = MaxChatFrameJoin
	}
	if signEvery == ChatFrameUnset {
		signEvery = DefaultChatFrameSignEvery
	}
	if signEvery < MinChatFrameSignEvery {
		signEvery = MinChatFrameSignEvery
	}
	if signEvery > MaxChatFrameSignEvery {
		signEvery = MaxChatFrameSignEvery
	}
	return join, signEvery
}

// DefaultSessionConfig returns the canonical session config that both user and
// host must use. A single source of truth prevents state root divergence caused
// by config mismatches (e.g. different ValidationRate values).
func DefaultSessionConfig(groupSize int) SessionConfig {
	return NormalizeSessionConfig(SessionConfig{
		RefusalTimeout:     DefaultRefusalTimeoutSeconds,
		ExecutionTimeout:   DefaultExecutionTimeoutSeconds,
		TokenPrice:         1,
		CreateDevshardFee:  10_000,
		FeePerNonce:        1_000,
		VoteThreshold:      uint32(groupSize) / 2,
		ValidationRate:     DefaultValidationRate,
		ChatFrameJoin:      DefaultChatFrameJoin,
		ChatFrameSignEvery: DefaultChatFrameSignEvery,
	}, groupSize)
}

// EscrowSessionFields collects per-escrow parameters frozen onto DevshardEscrow
// at create. Every field is "zero means use the compiled default" so callers can
// populate only what the chain returned.
type EscrowSessionFields struct {
	MainnetAnchorHeight       int64
	MainnetAnchorHash         []byte
	TokenPrice                uint64
	CreateDevshardFee         uint64
	FeePerNonce               uint64
	InferenceSealGraceNonces  uint32
	InferenceSealGraceSeconds uint32
	AutoSealEveryNNonces      uint32
	ValidationRate            uint32
	VoteThresholdFactor       uint32 // percent; 0 == legacy groupSize/2
	RefusalTimeout            int64
	ExecutionTimeout          int64
	HeightsyncTimeoutClock    bool
	// ChatFrameJoin is content tokens per gzip chunk after the first. Zero
	// means the compiled default.
	ChatFrameJoin uint32
	// ChatFrameSignEvery is content tokens between signatures. Zero means the
	// compiled default (61). Values below MinChatFrameSignEvery are raised to
	// that floor. Copied as tokens; not a chunk count.
	ChatFrameSignEvery uint32
}

// ComputeVoteThreshold derives the slot-majority vote threshold from group
// size and governance vote_threshold_factor (percent). factor == 0 uses the
// legacy groupSize/2 fallback.
func ComputeVoteThreshold(groupSize int, factor uint32) uint32 {
	if factor == 0 {
		return uint32(groupSize) / 2
	}
	return uint32(groupSize) * factor / 100
}

// SessionConfigFromEscrow builds a SessionConfig by starting from the
// compiled DefaultSessionConfig and overlaying any non-zero per-escrow values.
//
// Zero fields fall through to defaults so legacy escrows (no snapshot)
// keep today's behavior. ChatFrameSignEvery is copied as a content-token
// count with no Join conversion.
func SessionConfigFromEscrow(groupSize int, fields EscrowSessionFields) SessionConfig {
	cfg := DefaultSessionConfig(groupSize)
	cfg.MainnetAnchorHeight = fields.MainnetAnchorHeight
	cfg.MainnetAnchorHash = append([]byte(nil), fields.MainnetAnchorHash...)
	if fields.TokenPrice > 0 {
		cfg.TokenPrice = fields.TokenPrice
	}
	if fields.CreateDevshardFee > 0 {
		cfg.CreateDevshardFee = fields.CreateDevshardFee
	}
	if fields.FeePerNonce > 0 {
		cfg.FeePerNonce = fields.FeePerNonce
	}
	if fields.InferenceSealGraceNonces > 0 {
		cfg.InferenceSealGraceNonces = fields.InferenceSealGraceNonces
	}
	if fields.InferenceSealGraceSeconds > 0 {
		cfg.InferenceSealGraceSeconds = fields.InferenceSealGraceSeconds
	}
	if fields.AutoSealEveryNNonces > 0 {
		cfg.AutoSealEveryNNonces = fields.AutoSealEveryNNonces
	}
	if fields.ValidationRate > 0 {
		cfg.ValidationRate = fields.ValidationRate
	}
	if fields.RefusalTimeout > 0 {
		cfg.RefusalTimeout = fields.RefusalTimeout
	}
	if fields.ExecutionTimeout > 0 {
		cfg.ExecutionTimeout = fields.ExecutionTimeout
	}
	cfg.HeightsyncTimeoutClock = fields.HeightsyncTimeoutClock
	if fields.ChatFrameJoin != ChatFrameUnset {
		cfg.ChatFrameJoin = fields.ChatFrameJoin
	}
	if fields.ChatFrameSignEvery != ChatFrameUnset {
		cfg.ChatFrameSignEvery = fields.ChatFrameSignEvery
	}
	cfg.VoteThreshold = ComputeVoteThreshold(groupSize, fields.VoteThresholdFactor)
	return NormalizeSessionConfig(cfg, groupSize)
}

// SessionConfigWithPrice returns a session config with a custom token price.
// tokenPrice == 0 is treated as 1 for backward compatibility.
//
// Deprecated: use SessionConfigFromEscrow with EscrowSessionFields{TokenPrice:
// tokenPrice}. Kept as a thin wrapper so existing callers (tests, transitional
// code) keep compiling while phase 1 of session-config-flow-plan.md lands.
func SessionConfigWithPrice(groupSize int, tokenPrice uint64) SessionConfig {
	return SessionConfigFromEscrow(groupSize, EscrowSessionFields{TokenPrice: tokenPrice})
}
