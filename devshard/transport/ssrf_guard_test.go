package transport

import (
	"os"
	"testing"

	"common/httpguard"

	"devshard/host"
	"devshard/state"
)

// Test flow:
// 1. Enable the permissive dialer for this package, because tests dial httptest servers on loopback, which the SSRF guard rejects by default.
// 2. Run the tests.
func TestMain(m *testing.M) {
	httpguard.SetAllowPrivate(true)
	state.SetFixtureProtocolVersion("v6")
	host.SetTestChainTip(host.StaticTipOracle(1))
	os.Exit(m.Run())
}
