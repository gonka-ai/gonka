package registry

import (
	"devshard/gatewayprotocol/chatframe"
	"devshard/host"
	"devshard/types"
	"devshard/user"
)

func chatFrameSchedule(enabled bool, cfg types.SessionConfig) *host.ChatFrameSchedule {
	if !enabled {
		return nil
	}
	schedule := chatframe.Schedule(cfg.ChatFrameJoin, cfg.ChatFrameSignEvery)
	return &schedule
}

func (s nonceStream) applyChatFrames(params user.InferenceParams) user.InferenceParams {
	reader, ok := s.session.(interface{ SessionConfig() types.SessionConfig })
	if !ok {
		return params
	}
	params.ChatFrames = chatFrameSchedule(params.ChatFramesEnabled, reader.SessionConfig())
	return params
}
