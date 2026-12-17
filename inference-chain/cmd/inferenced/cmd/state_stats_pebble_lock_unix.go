//go:build unix

package cmd

import (
	"os"

	"golang.org/x/sys/unix"
)

// Match the POSIX record lock used by Pebble writers. A whole-file shared
// lock works with a read-only descriptor and conflicts with their write lock.
func lockStateStatsPebbleFile(file *os.File) error {
	return unix.FcntlFlock(file.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_RDLCK})
}
