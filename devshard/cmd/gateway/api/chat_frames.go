package api

import (
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/gatewayprotocol/chatframe"
	"devshard/internal/boolvalue"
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
	enabled, err := boolvalue.Parse(raw)
	if err != nil {
		return false
	}
	return enabled
}

func chatFrameJoinOverride(header string) uint32 {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return chatframe.Unset
	}
	parsed, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || parsed == uint64(chatframe.Unset) {
		return chatframe.Unset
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
