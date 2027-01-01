//go:build rocksdb

package cmd

import (
	dbm "github.com/cosmos/cosmos-db"
	"github.com/linxGnu/grocksdb"
)

func openStateStatsRocksDB(path string) (dbm.DB, error) {
	opts := grocksdb.NewDefaultOptions()
	defer opts.Destroy()
	raw, err := grocksdb.OpenDbForReadOnly(opts, path, false)
	if err != nil {
		return nil, err
	}
	return dbm.NewRocksDBWithRawDB(raw, grocksdb.NewDefaultReadOptions(),
		grocksdb.NewDefaultWriteOptions(), grocksdb.NewDefaultWriteOptions()), nil
}
