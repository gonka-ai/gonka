package registry

import (
	"devshard/host"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

// chatFrameSchedule is the executor's join and sign interval for one committed nonce.
// Disabled requests stay unsigned. A positive join override replaces the session Join.
// Zero fields take the defaults, then both fields are clamped to the transport caps.
func chatFrameSchedule(enabled bool, cfg types.SessionConfig, joinOverride uint32) *host.ChatFrameSchedule {
	if !enabled {
		return nil
	}
	join := cfg.ChatFrameJoin
	if joinOverride > 0 {
		join = joinOverride
	}
	if join == 0 {
		join = types.DefaultChatFrameJoin
	}
	if join > uint32(transport.MaxChatFrameJoin) {
		join = uint32(transport.MaxChatFrameJoin)
	}
	signEvery := cfg.ChatFrameSignEvery
	if signEvery == 0 {
		signEvery = types.DefaultChatFrameSignEvery
	}
	if signEvery > uint32(transport.MaxChatFrameSignEvery) {
		signEvery = uint32(transport.MaxChatFrameSignEvery)
	}
	return &host.ChatFrameSchedule{Join: join, SignEvery: signEvery}
}

func (s nonceStream) applyChatFrames(params user.InferenceParams) user.InferenceParams {
	reader, ok := s.session.(interface{ SessionConfig() types.SessionConfig })
	if !ok {
		return params
	}
	params.ChatFrames = chatFrameSchedule(params.ChatFramesEnabled, reader.SessionConfig(), params.ChatFrameJoinOverride)
	return params
}
