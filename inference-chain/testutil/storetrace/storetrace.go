// Package storetrace records the KV operations of an sdk.Context in tests.
// It replaces MultiStore.SetTracer, which store/v2 no longer has, and writes
// the same JSON lines: one object per operation with base64 key and value.
package storetrace

import (
	"encoding/json"
	"io"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Start returns ctx with every store read, write, delete and iteration step logged to w,
// also inside CacheContext branches.
func Start(ctx sdk.Context, w io.Writer) sdk.Context {
	return ctx.WithMultiStore(multiStore{MultiStore: ctx.MultiStore(), w: w})
}

// Stop returns ctx over the store that Start wrapped.
func Stop(ctx sdk.Context) sdk.Context {
	if ms, ok := ctx.MultiStore().(multiStore); ok {
		return ctx.WithMultiStore(ms.MultiStore)
	}
	return ctx
}

type multiStore struct {
	storetypes.MultiStore
	w io.Writer
}

func (m multiStore) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return kvStore{m.MultiStore.GetKVStore(key), m.w}
}

func (m multiStore) CacheMultiStore() storetypes.CacheMultiStore {
	return cacheMultiStore{m.MultiStore.CacheMultiStore(), m.w}
}

// cached avoids a field named like the CacheMultiStore method below.
type cached = storetypes.CacheMultiStore

type cacheMultiStore struct {
	cached
	w io.Writer
}

func (m cacheMultiStore) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	return kvStore{m.cached.GetKVStore(key), m.w}
}

func (m cacheMultiStore) CacheMultiStore() storetypes.CacheMultiStore {
	return cacheMultiStore{m.cached.CacheMultiStore(), m.w}
}

type kvStore struct {
	storetypes.KVStore
	w io.Writer
}

func (s kvStore) Get(key []byte) []byte {
	value := s.KVStore.Get(key)
	record(s.w, "read", key, value)
	return value
}

func (s kvStore) Set(key, value []byte) {
	record(s.w, "write", key, value)
	s.KVStore.Set(key, value)
}

func (s kvStore) Delete(key []byte) {
	record(s.w, "delete", key, nil)
	s.KVStore.Delete(key)
}

func (s kvStore) Iterator(start, end []byte) storetypes.Iterator {
	return iterator{s.KVStore.Iterator(start, end), s.w}
}

func (s kvStore) ReverseIterator(start, end []byte) storetypes.Iterator {
	return iterator{s.KVStore.ReverseIterator(start, end), s.w}
}

type iterator struct {
	storetypes.Iterator
	w io.Writer
}

func (i iterator) Key() []byte {
	key := i.Iterator.Key()
	record(i.w, "iterKey", key, nil)
	return key
}

func (i iterator) Value() []byte {
	value := i.Iterator.Value()
	record(i.w, "iterValue", nil, value)
	return value
}

func record(w io.Writer, operation string, key, value []byte) {
	line, err := json.Marshal(struct {
		Operation string `json:"operation"`
		Key       []byte `json:"key"`
		Value     []byte `json:"value"`
	}{operation, key, value})
	if err != nil {
		panic(err)
	}
	if _, err := w.Write(append(line, '\n')); err != nil {
		panic(err)
	}
}
