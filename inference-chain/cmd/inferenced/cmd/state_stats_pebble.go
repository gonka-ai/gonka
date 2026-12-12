package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cosmos/cosmos-db"
)

// Pebble's normal filesystem opens LOCK for writing even in read-only mode.
type stateStatsPebbleFS struct{ vfs.FS }

func (stateStatsPebbleFS) Lock(path string) (io.Closer, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		// Native checkpoints omit LOCK. A writer creates it before opening
		// the database and keeps the file after closing.
		return stateStatsCheckpointLock(path), nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular lock file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := lockStateStatsPebbleFile(file); err != nil {
		file.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return file, nil
}

type stateStatsCheckpointLock string

func (path stateStatsCheckpointLock) Close() error {
	_, err := os.Lstat(string(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%s appeared during the scan; the checkpoint was opened for writing", path)
}

// cosmos-db's Pebble constructor always opens its files for writing. Adapt a
// native read-only handle so inspecting a stopped node cannot compact its DB.
type stateStatsPebbleDB struct {
	db *pebble.DB
}

func (p *stateStatsPebbleDB) Get(key []byte) ([]byte, error) {
	value, closer, err := p.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	copied := append([]byte{}, value...)
	return copied, closer.Close()
}

func (p *stateStatsPebbleDB) Has(key []byte) (bool, error) {
	value, err := p.Get(key)
	return value != nil, err
}

func (p *stateStatsPebbleDB) Iterator(start, end []byte) (dbm.Iterator, error) {
	return p.iterator(start, end, false)
}

func (p *stateStatsPebbleDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	return p.iterator(start, end, true)
}

func (p *stateStatsPebbleDB) iterator(start, end []byte, reverse bool) (dbm.Iterator, error) {
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: start, UpperBound: end})
	if err != nil {
		return nil, err
	}
	if reverse {
		iter.Last()
	} else {
		iter.First()
	}
	return &stateStatsPebbleIterator{Iterator: iter, start: start, end: end, reverse: reverse}, nil
}

type stateStatsPebbleIterator struct {
	*pebble.Iterator
	start, end []byte
	reverse    bool
}

func (i *stateStatsPebbleIterator) Domain() ([]byte, []byte) { return i.start, i.end }
func (i *stateStatsPebbleIterator) Key() []byte              { return bytes.Clone(i.Iterator.Key()) }
func (i *stateStatsPebbleIterator) Value() []byte            { return bytes.Clone(i.Iterator.Value()) }
func (i *stateStatsPebbleIterator) Next() {
	if i.reverse {
		i.Prev()
	} else {
		i.Iterator.Next()
	}
}

func (p *stateStatsPebbleDB) Close() error               { return p.db.Close() }
func (*stateStatsPebbleDB) Set([]byte, []byte) error     { return pebble.ErrReadOnly }
func (*stateStatsPebbleDB) SetSync([]byte, []byte) error { return pebble.ErrReadOnly }
func (*stateStatsPebbleDB) Delete([]byte) error          { return pebble.ErrReadOnly }
func (*stateStatsPebbleDB) DeleteSync([]byte) error      { return pebble.ErrReadOnly }
func (*stateStatsPebbleDB) Print() error {
	return errors.New("state-stats database does not support Print")
}
func (*stateStatsPebbleDB) Stats() map[string]string { return nil }

// IAVL allocates a batch when loading a store, even for a read-only scan.
func (*stateStatsPebbleDB) NewBatch() dbm.Batch            { return stateStatsReadOnlyBatch{} }
func (*stateStatsPebbleDB) NewBatchWithSize(int) dbm.Batch { return stateStatsReadOnlyBatch{} }

type stateStatsReadOnlyBatch struct{}

func (stateStatsReadOnlyBatch) Set([]byte, []byte) error  { return pebble.ErrReadOnly }
func (stateStatsReadOnlyBatch) Delete([]byte) error       { return pebble.ErrReadOnly }
func (stateStatsReadOnlyBatch) Write() error              { return pebble.ErrReadOnly }
func (stateStatsReadOnlyBatch) WriteSync() error          { return pebble.ErrReadOnly }
func (stateStatsReadOnlyBatch) GetByteSize() (int, error) { return 0, nil }
func (stateStatsReadOnlyBatch) Close() error              { return nil }
