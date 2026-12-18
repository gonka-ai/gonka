package api

import (
	"math/rand/v2"
	"net/http"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/gatewayprotocol/chatframe"
	"devshard/user"
)

// chatFramesForRequest decides enablement from the process switch and the sample.
// Client HTTP headers are ignored. The schedule reaches the host only
// via HostRequest.ChatFrames from the process config and the frozen session.
func chatFramesForRequest(server config.Server, draw int) bool {
	if !server.ChatFramesEnabled {
		return false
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

func (s *Server) chatInferenceParams(_ *http.Request, normalized filters.Result, prompt promptCount, outputTokens uint64, logprobsOptimization *bool) user.InferenceParams {
	server := s.config.Load().Server
	return user.InferenceParams{
		Model:                        normalized.Model,
		Prompt:                       normalized.Body,
		InputLength:                  uint64(len(normalized.Body)),
		MaxTokens:                    outputTokens,
		StartedAt:                    s.now().Unix(),
		LogprobsOptimizationOverride: logprobsOptimization,
		ChatFramesEnabled:            chatFramesForRequest(server, rand.IntN(chatFramesSampleUniverse)),
		ChatFrameJoinOverride:        chatframe.Unset,
	}
}
