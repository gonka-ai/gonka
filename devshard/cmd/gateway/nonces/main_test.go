package nonces

import (
	"testing"

	"devshard/internal/testutil"
	"devshard/state"
)

func TestMain(m *testing.M) {
	state.SetFallbackHeaderTimes(testutil.HeightClock{})
	// Fixtures apply unstamped starts on an empty floor, which v7's floor rule
	// rejects; the v6 fixture tag keeps them legal. Tests that exercise the
	// floor pass an explicit version. See state/machine.go, SetFixtureProtocolVersion.
	state.SetFixtureProtocolVersion("v6")
	m.Run()
}
