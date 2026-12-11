package api

import (
	"strconv"
	"strings"

	"devshard/cmd/gateway/config"
)

const (
	chatFramesHeader    = "X-Devshard-Chat-Frames"
	chatFrameJoinHeader = "X-Devshard-Chat-Frame-Join"
)

// chatFramesForRequest decides frames and signatures together for one request.
// The header can turn one request off, or on while the process switch is off.
// When the process switch is on, draw (0–99) keeps the request only when it falls
// under ChatFramesSamplePercent. That one draw covers both the frames and the signature.
func chatFramesForRequest(server config.Server, header string, draw int) bool {
	requested := chatFramesRequested(server.ChatFramesEnabled, header)
	if !requested || !server.ChatFramesEnabled {
		return requested
	}
	percent := server.ChatFramesSamplePercent
	if percent >= 100 {
		return true
	}
	if percent <= 0 {
		return false
	}
	return draw < int(percent)
}

// chatFramesRequested is the process default, unless this request's header overrides it.
// An unrecognized header disables signing for this request only.
func chatFramesRequested(processDefault bool, header string) bool {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return processDefault
	}
	switch strings.ToLower(raw) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	default:
		return false
	}
}

// chatFrameJoinOverride is the request's Join when the header is a positive integer.
// Absent, zero, or not an integer leaves the session Join in place. The value is not clamped here.
func chatFrameJoinOverride(header string) uint32 {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return 0
	}
	parsed, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || parsed == 0 {
		return 0
	}
	return uint32(parsed)
}
