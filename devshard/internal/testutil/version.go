package testutil

import (
	"devshard/types"
)

// See README.md, "Protocol version".
var RuntimeTestVersion = types.EffectiveStateRootAndProtocolVersion

func SessionVersion() string {
	if pinned := types.FixtureProtocolVersion(); pinned != "" {
		return pinned
	}
	return RuntimeTestVersion
}

func TestRoutePrefix() string {
	return "/devshard/" + RuntimeTestVersion
}
