// Package chatframe holds the join and sign-every schedule a host applies to a chat stream. See README.md.
package chatframe

import (
	"devshard/host"
	"devshard/types"
)

// See devshard/docs/gateway-protocol-library.md, "Chat frame schedule".
func Schedule(join, signEvery uint32) host.ChatFrameSchedule {
	join, signEvery = types.NormalizeChatFrameSchedule(join, signEvery)
	return host.ChatFrameSchedule{Join: join, SignEvery: signEvery}
}
