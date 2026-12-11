// Package chatframe holds the join and sign-every schedule a host applies to a chat stream. See README.md.
package chatframe

import "devshard/host"

// Schedule fills Unset join and sign-every with the defaults, then clamps both to the caps.
func Schedule(join, signEvery uint32) host.ChatFrameSchedule {
	if join == Unset {
		join = DefaultJoin
	}
	if join > MaxJoin {
		join = MaxJoin
	}
	if signEvery == Unset {
		signEvery = DefaultSignEvery
	}
	if signEvery > MaxSignEvery {
		signEvery = MaxSignEvery
	}
	return host.ChatFrameSchedule{Join: join, SignEvery: signEvery}
}
