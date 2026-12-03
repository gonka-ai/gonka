package scenarios

import (
	"testing"

	"go.uber.org/goleak"

	"devshard/internal/testutil"
	"devshard/state"
)

// TestMain ignores the goroutines that live for the process: database/sql's cleaner, the sqlite finalizer and the unclosable chain client.
func TestMain(m *testing.M) {
	state.SetFallbackHeaderTimes(testutil.HeightClock{})
	// Fixtures apply unstamped starts on an empty floor, which v7's floor rule
	// rejects; the v6 fixture tag keeps them legal. Tests that exercise the
	// floor pass an explicit version. See state/machine.go, SetFixtureProtocolVersion.
	state.SetFixtureProtocolVersion("v6")
	goleak.VerifyTestMain(m,
		goleak.IgnoreTopFunction("database/sql.(*DB).connectionOpener"),
		goleak.IgnoreTopFunction("modernc.org/sqlite.(*conn).interruptOnDone.func1"),
		goleak.IgnoreTopFunction("github.com/desertbit/timer.timerRoutine"),
		goleak.IgnoreTopFunction("google.golang.org/grpc/internal/grpcsync.(*CallbackSerializer).run"),
		goleak.IgnoreTopFunction("google.golang.org/grpc/internal/resolver/dns.(*dnsResolver).watcher"),
		goleak.IgnoreTopFunction("google.golang.org/grpc.(*addrConn).resetTransportAndUnlock"),
		goleak.IgnoreAnyFunction("github.com/godbus/dbus.(*Conn).inWorker"),
	)
}
