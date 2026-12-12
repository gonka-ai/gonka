package scenarios

import (
	"testing"

	"go.uber.org/goleak"

	"devshard/state"
)

// TestMain ignores the goroutines that live for the process: database/sql's cleaner and the sqlite finalizer.
func TestMain(m *testing.M) {
	state.SetFallbackHeaderTimes(bubbleHeaders{})
	goleak.VerifyTestMain(m,
		goleak.IgnoreTopFunction("database/sql.(*DB).connectionOpener"),
		goleak.IgnoreTopFunction("modernc.org/sqlite.(*conn).interruptOnDone.func1"),
		goleak.IgnoreTopFunction("github.com/desertbit/timer.timerRoutine"),
		goleak.IgnoreAnyFunction("github.com/godbus/dbus.(*Conn).inWorker"),
	)
}
