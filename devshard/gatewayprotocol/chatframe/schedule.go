// Package chatframe holds the join and sign-every schedule a host applies to a chat stream. See README.md.
package chatframe

import (
	"devshard/host"
	"devshard/types"
)

// Schedule fills unset join and sign-every with the defaults, then clamps join to its cap and sign-every into [MinSignEvery, MaxSignEvery].
func Schedule(join, signEvery uint32) host.ChatFrameSchedule {
	join, signEvery = types.NormalizeChatFrameSchedule(join, signEvery)
	return host.ChatFrameSchedule{Join: join, SignEvery: signEvery}
}
