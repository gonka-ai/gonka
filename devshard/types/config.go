package types

const (
	defaultInferenceSealGraceMultiplier        = 1
	minInferenceSealGraceNonces                = 20
	DefaultInferenceSealGraceSeconds           = 3600
	DefaultAutoSealEveryNNonces         uint32 = 150
	DefaultValidationRate               uint32 = 5000
	DefaultRefusalTimeoutSeconds               = 10
	DefaultExecutionTimeoutSeconds             = 32 * 60
	RefusalProofWindowSeconds                  = 5 * 60
	ChatFrameUnset                      uint32 = 0
	DefaultChatFrameJoin                uint32 = 5
	DefaultChatFrameSignEvery           uint32 = 61
	MaxChatFrameJoin                    uint32 = 64
	MinChatFrameSignEvery               uint32 = 11
	MaxChatFrameSignEvery               uint32 = 4096
)

func DefaultInferenceSealGraceNonces(groupSize int) uint32 {
	grace := groupSize * defaultInferenceSealGraceMultiplier
	if grace < minInferenceSealGraceNonces {
		grace = minInferenceSealGraceNonces
	}
	return uint32(grace)
}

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

// See README.md, "Chat-frame schedule".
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

type EscrowSessionFields struct {
	TokenPrice                uint64
	CreateDevshardFee         uint64
	FeePerNonce               uint64
	InferenceSealGraceNonces  uint32
	InferenceSealGraceSeconds uint32
	AutoSealEveryNNonces      uint32
	ValidationRate            uint32
	VoteThresholdFactor       uint32
	RefusalTimeout            int64
	ExecutionTimeout          int64
	HeightsyncTimeoutClock    bool
	ChatFrameJoin             uint32
	ChatFrameSignEvery        uint32
}

func ComputeVoteThreshold(groupSize int, factor uint32) uint32 {
	if factor == 0 {
		return uint32(groupSize) / 2
	}
	return uint32(groupSize) * factor / 100
}

// See README.md, "Session configuration".
func SessionConfigFromEscrow(groupSize int, fields EscrowSessionFields) SessionConfig {
	cfg := DefaultSessionConfig(groupSize)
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

// Deprecated: use SessionConfigFromEscrow with EscrowSessionFields{TokenPrice: tokenPrice}.
func SessionConfigWithPrice(groupSize int, tokenPrice uint64) SessionConfig {
	return SessionConfigFromEscrow(groupSize, EscrowSessionFields{TokenPrice: tokenPrice})
}
