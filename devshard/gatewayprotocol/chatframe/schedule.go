// Package chatframe holds the join and sign-every schedule a host applies to a chat stream. See README.md.
package chatframe

import "devshard/host"

// Schedule fills unset join and sign-every with the defaults, then clamps join to its cap and sign-every into [MinSignEvery, MaxSignEvery].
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
	if signEvery < MinSignEvery {
		signEvery = MinSignEvery
	}
	if signEvery > MaxSignEvery {
		signEvery = MaxSignEvery
	}
	return host.ChatFrameSchedule{Join: join, SignEvery: signEvery}
}
