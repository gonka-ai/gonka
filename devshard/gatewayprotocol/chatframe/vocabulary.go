package chatframe

import "devshard/types"

// Defaults, caps, and the unset sentinel for a chat-frame schedule; they match types so a host that never imports this package still applies the same numbers.
const (
	Unset            = types.ChatFrameUnset
	DefaultJoin      = types.DefaultChatFrameJoin
	DefaultSignEvery = types.DefaultChatFrameSignEvery
	MaxJoin          = types.MaxChatFrameJoin
	MinSignEvery     = types.MinChatFrameSignEvery
	MaxSignEvery     = types.MaxChatFrameSignEvery
)
