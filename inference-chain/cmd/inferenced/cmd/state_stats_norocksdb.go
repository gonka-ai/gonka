//go:build !rocksdb

package cmd

import (
	"errors"

	dbm "github.com/cosmos/cosmos-db"
)

func openStateStatsRocksDB(string) (dbm.DB, error) {
	return nil, errors.New("inspecting a RocksDB requires a binary built with the rocksdb tag")
}
