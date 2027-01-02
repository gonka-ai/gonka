package scenarios

import (
	"os"
	"testing"

	"common/httpguard"

	"devshard/state"
)

// See ../../docs/testenv.md#in-process-scenarios-scenarios.
func TestMain(m *testing.M) {
	httpguard.SetAllowPrivate(true)
	state.SetFixtureProtocolVersion(hsE2EProtocolVersion)
	os.Exit(m.Run())
}
