package registry

import (
	"devshard/gatewayprotocol/chatframe"
	"devshard/host"
	"devshard/types"
	"devshard/user"
)

func chatFrameSchedule(enabled bool, cfg types.SessionConfig, joinOverride uint32) *host.ChatFrameSchedule {
	if !enabled {
		return nil
	}
	join := cfg.ChatFrameJoin
	if joinOverride != chatframe.Unset {
		join = joinOverride
	}
	schedule := chatframe.Schedule(join, cfg.ChatFrameSignEvery)
	return &schedule
}

func (s nonceStream) applyChatFrames(params user.InferenceParams) user.InferenceParams {
	reader, ok := s.session.(interface{ SessionConfig() types.SessionConfig })
	if !ok {
		return params
	}
	params.ChatFrames = chatFrameSchedule(params.ChatFramesEnabled, reader.SessionConfig(), params.ChatFrameJoinOverride)
	return params
}
