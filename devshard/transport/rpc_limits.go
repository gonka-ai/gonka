package transport

import (
	"math"
	"os"
	"strconv"
	"strings"

	"devshard/logging"
)

const (
	DefaultRPCMessagesPerMin      uint32 = 6000
	DefaultRPCMessagesBurst              = DefaultRPCMessagesPerMin / 10
	DefaultRPCMaxChatsPerPeer     uint32 = 2560
	DefaultRPCMaxStreams          uint32 = DefaultRPCMaxChatsPerPeer + 1
	DefaultRPCMaxChatsTotal       uint32 = 10240
	DefaultRPCMaxStreamsTotal     uint32 = DefaultRPCMaxChatsTotal + 1
	DefaultH2MaxConcurrentStreams uint32 = 16384
	DefaultRPCAttachFloorPerMin          = 10_000
	MaxRPCAttachFloorPerMin              = 100_000
	DefaultRPCLimiterMaxEntries          = 100_000
)

const (
	envRPCLimitsOff         = "DEVSHARD_RPC_LIMITS"
	envRPCMsgsPerMin        = "DEVSHARD_RPC_MSGS_PER_MIN"
	envRPCMsgsBurst         = "DEVSHARD_RPC_MSGS_BURST"
	envRPCMaxStreams        = "DEVSHARD_RPC_MAX_STREAMS_PER_PEER"
	envRPCMaxStreamsTotal   = "DEVSHARD_RPC_MAX_STREAMS_TOTAL"
	envRPCAttachPerMinTotal = "DEVSHARD_RPC_ATTACH_PER_MIN_TOTAL"
)

const UnlimitedRPCLimit uint32 = math.MaxUint32

// See devshard/docs/transport.md, "Rate limits and traffic statistics".
type ChannelLimitConfig struct {
	Disabled          bool
	MessagesPerMin    uint32
	MessagesBurst     uint32
	MaxStreams        uint32
	MaxStreamsTotal   uint32
	MaxChatsTotal     uint32
	MaxConns          int
	AttachFloorPerMin int
	MaxEntries        int
}

func LoadChannelLimitConfig() ChannelLimitConfig {
	cfg := ChannelLimitConfig{
		Disabled:          strings.EqualFold(strings.TrimSpace(os.Getenv(envRPCLimitsOff)), "off"),
		MessagesPerMin:    parseRPCLimit(envRPCMsgsPerMin, DefaultRPCMessagesPerMin),
		MessagesBurst:     parseRPCLimit(envRPCMsgsBurst, 0),
		MaxStreams:        parseRPCLimit(envRPCMaxStreams, DefaultRPCMaxStreams),
		MaxStreamsTotal:   parseRPCLimit(envRPCMaxStreamsTotal, DefaultRPCMaxStreamsTotal),
		MaxConns:          RPCMaxConnsPerPeerFromEnv(),
		AttachFloorPerMin: parseRPCLimitInt(envRPCAttachPerMinTotal, DefaultRPCAttachFloorPerMin),
	}
	return cfg.WithDefaults()
}

func (c ChannelLimitConfig) WithDefaults() ChannelLimitConfig {
	if c.Disabled {
		c.AttachFloorPerMin = math.MaxInt
		return c
	}
	if c.MessagesPerMin == 0 {
		c.MessagesPerMin = DefaultRPCMessagesPerMin
	}
	if IsUnlimitedRPCLimit(c.MessagesPerMin) {
		c.MessagesBurst = UnlimitedRPCLimit
	} else if c.MessagesBurst == 0 {
		c.MessagesBurst = c.MessagesPerMin / 10
		if c.MessagesBurst == 0 {
			c.MessagesBurst = 1
		}
	}
	if c.MaxStreams == 0 {
		c.MaxStreams = DefaultRPCMaxStreams
	}
	if c.MaxStreamsTotal == 0 {
		c.MaxStreamsTotal = DefaultRPCMaxStreamsTotal
	}
	if !IsUnlimitedRPCLimit(c.MaxStreamsTotal) && c.MaxChatsTotal == 0 {
		c.MaxChatsTotal = DefaultRPCMaxChatsTotal
		if c.MaxChatsTotal > c.MaxStreamsTotal {
			c.MaxChatsTotal = c.MaxStreamsTotal
		}
	}
	if c.MaxConns <= 0 {
		c.MaxConns = DefaultRPCMaxConnsPerPeer
	}
	if c.AttachFloorPerMin <= 0 {
		c.AttachFloorPerMin = DefaultRPCAttachFloorPerMin
	} else {
		c.AttachFloorPerMin = ClampAttachFloorPerMin(c.AttachFloorPerMin)
	}
	if c.MaxEntries <= 0 {
		c.MaxEntries = DefaultRPCLimiterMaxEntries
	}
	return c
}

func IsUnlimitedRPCLimit(n uint32) bool {
	return n == UnlimitedRPCLimit
}

func (c ChannelLimitConfig) ProcessStreamCaps() (streams, chats uint32, unlimited bool) {
	if c.Disabled {
		return UnlimitedRPCLimit, UnlimitedRPCLimit, true
	}
	c = c.WithDefaults()
	if IsUnlimitedRPCLimit(c.MaxStreamsTotal) {
		return UnlimitedRPCLimit, UnlimitedRPCLimit, true
	}
	streams = c.MaxStreamsTotal
	chats = c.MaxChatsTotal
	if chats == 0 || chats > streams {
		chats = streams
	}
	return streams, chats, false
}

func parseRPCLimit(env string, def uint32) uint32 {
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return def
	}
	if raw == "-1" {
		return UnlimitedRPCLimit
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		warnIgnoredRPCLimit(env, raw, def, "invalid")
		return def
	}
	if n == 0 {
		warnIgnoredRPCLimit(env, raw, def, "zero")
		return def
	}
	if uint32(n) == UnlimitedRPCLimit {
		warnIgnoredRPCLimit(env, raw, def, "unlimited_sentinel")
		return def
	}
	return uint32(n)
}

func (c ChannelLimitConfig) EffectiveMaxStreams() uint32 {
	c = c.WithDefaults()
	if c.Disabled || IsUnlimitedRPCLimit(c.MaxStreams) {
		return c.MaxStreams
	}
	return minUint32Cap(c.MaxStreams, c.MaxConns)
}

func minUint32Cap(streams uint32, maxConns int) uint32 {
	if maxConns <= 0 {
		return streams
	}
	if uint64(maxConns) >= uint64(streams) {
		return streams
	}
	return uint32(maxConns)
}

func parseRPCLimitInt(env string, def int) int {
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return def
	}
	if raw == "-1" {
		return math.MaxInt
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		warnIgnoredRPCLimit(env, raw, def, "invalid")
		return def
	}
	if n <= 0 {
		reason := "zero"
		if n < 0 {
			reason = "non_positive"
		}
		warnIgnoredRPCLimit(env, raw, def, reason)
		return def
	}
	if n > MaxRPCAttachFloorPerMin {
		warnIgnoredRPCLimit(env, raw, MaxRPCAttachFloorPerMin, "too_large")
		return MaxRPCAttachFloorPerMin
	}
	return n
}

func ClampAttachFloorPerMin(n int) int {
	if n <= 0 || n == math.MaxInt {
		return n
	}
	if n > MaxRPCAttachFloorPerMin {
		return MaxRPCAttachFloorPerMin
	}
	return n
}

func warnIgnoredRPCLimit(env, raw string, def any, reason string) {
	logging.Warn("DEVSHARD_RPC limit env ignored; using default",
		"subsystem", "transport",
		"env", env,
		"value", raw,
		"default", def,
		"reason", reason,
	)
}
