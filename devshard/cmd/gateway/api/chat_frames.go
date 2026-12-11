package api

import (
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/user"
)

func chatFramesForRequest(server config.Server, header string, draw int) bool {
	requested := chatFramesRequested(server.ChatFramesEnabled, header)
	if !requested || !server.ChatFramesEnabled {
		return requested
	}
	percent := server.ChatFramesSamplePercent
	if percent >= chatFramesSampleUniverse {
		return true
	}
	if percent <= 0 {
		return false
	}
	return draw < int(percent)
}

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

func (s *Server) chatInferenceParams(r *http.Request, normalized filters.Result, prompt promptCount, outputTokens uint64, logprobsOptimization *bool) user.InferenceParams {
	server := s.config.Load().Server
	return user.InferenceParams{
		Model:                        normalized.Model,
		Prompt:                       normalized.Body,
		InputLength:                  uint64(len(normalized.Body)),
		MaxTokens:                    outputTokens,
		StartedAt:                    s.now().Unix(),
		LogprobsOptimizationOverride: logprobsOptimization,
		ChatFramesEnabled:            chatFramesForRequest(server, r.Header.Get(ChatFramesHeader), rand.IntN(chatFramesSampleUniverse)),
		ChatFrameJoinOverride:        chatFrameJoinOverride(r.Header.Get(ChatFrameJoinHeader)),
	}
}
