package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func openStateStatsDB(dataDir string, backend dbm.BackendType) (dbm.DB, error) {
	const name = "application"
	path := filepath.Join(dataDir, name+dbm.DBFileSuffix)
	switch backend {
	case dbm.GoLevelDBBackend:
		// GoLevelDB creates a missing LOCK even when opened read-only.
		lock, err := os.Stat(filepath.Join(path, "LOCK"))
		if err != nil {
			return nil, fmt.Errorf("check database lock file: %w", err)
		}
		if !lock.Mode().IsRegular() {
			return nil, fmt.Errorf("%s/LOCK is not a regular file", path)
		}
		return dbm.NewGoLevelDBWithOpts(name, dataDir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	case dbm.PebbleDBBackend:
		db, err := pebble.Open(path, &pebble.Options{
			ReadOnly: true, ErrorIfNotExists: true, FS: stateStatsPebbleFS{vfs.Default},
		})
		if err != nil {
			return nil, err
		}
		return &stateStatsPebbleDB{db}, nil
	case dbm.RocksDBBackend:
		return openStateStatsRocksDB(path)
	default:
		return nil, fmt.Errorf("unsupported state-stats database backend %q", backend)
	}
}
