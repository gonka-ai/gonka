package event_listener

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"common/logging"

	"github.com/productscience/inference/x/inference/types"
)

// errCorruptHeadMarker means the marker file exists and its JSON does not parse.
// An I/O error is not corrupt: boot retries the read instead of resetting.
var errCorruptHeadMarker = errors.New("host event head marker is corrupt")

// headMarker is the last height this process served for one writer.
// It lives beside the data directory so a rolled-back database is visible at boot.
type headMarker struct {
	Writer     string `json:"writer"`
	Generation uint64 `json:"generation"`
	Seq        uint64 `json:"seq"`
	Height     int64  `json:"height"`
}

func markerPath(dataDir string) string {
	return filepath.Join(dataDir, "host_events.head")
}

func writeHeadMarkerFile(path string, m headMarker) error {
	if path == "" {
		return errors.New("host event head marker path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "host_events.head.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	enc, err := json.Marshal(m)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(enc); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	// The rename is atomic, but the directory entry is not durable until the
	// directory is fsynced. A lost entry degrades to "no marker", which boot
	// restores from the store; the store commit stays the durability anchor.
	return syncDirectory(dir)
}

// dirSyncHook fails the directory fsync in tests; nil in production.
var dirSyncHook func(dir string) error

// dirSyncUnsupported logs the first filesystem that rejects a directory fsync.
var dirSyncUnsupported sync.Once

// syncDirectory fsyncs dir so a rename's directory entry survives a power
// loss. A filesystem that rejects directory fsync (EINVAL, ENOTSUP or
// EOPNOTSUPP) is tolerated: the entry is as durable as that filesystem makes
// entries. Every other error fails the marker write, which stalls the feed.
func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return syncFile(d)
}

// syncFile fsyncs an open directory and applies the errno split. The hook lets
// a test fail the fsync itself; nil in production.
func syncFile(d *os.File) error {
	var err error
	if dirSyncHook != nil {
		err = dirSyncHook(d.Name())
	} else {
		err = d.Sync()
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
		dirSyncUnsupported.Do(func() {
			logging.Warn("host_event_marker: directory fsync unsupported; marker entries follow the filesystem's own durability", types.Config)
		})
		return nil
	}
	return err
}

func readHeadMarker(path string) (headMarker, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return headMarker{}, false, nil
		}
		return headMarker{}, false, err
	}
	var m headMarker
	if err := json.Unmarshal(raw, &m); err != nil {
		return headMarker{}, false, fmt.Errorf("%w: %s", errCorruptHeadMarker, err.Error())
	}
	return m, true, nil
}
