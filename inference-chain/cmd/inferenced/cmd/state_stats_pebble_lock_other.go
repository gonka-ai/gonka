//go:build !unix

package cmd

import (
	"fmt"
	"os"
	"runtime"
)

func lockStateStatsPebbleFile(_ *os.File) error {
	// os.Open requests read access with OPEN_EXISTING. A Windows Pebble
	// writer requires exclusive access, which conflicts with our open handle.
	if runtime.GOOS == "windows" {
		return nil
	}
	return fmt.Errorf("read-only Pebble locking is unsupported on %s", runtime.GOOS)
}
