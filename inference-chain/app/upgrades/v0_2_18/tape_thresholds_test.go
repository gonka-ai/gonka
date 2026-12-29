package v0_2_18

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/store"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestSetTapeThresholds(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	const glm, other = "zai-org/GLM-5.3-Flash", "Qwen/Qwen3-0.6B"
	threshold := &types.Decimal{Value: 951, Exponent: -3}
	k.SetModel(ctx, &types.Model{Id: glm, ValidationThreshold: threshold})
	k.SetModel(ctx, &types.Model{Id: other})

	logs := captureSlog(t)
	require.NoError(t, setTapeThresholds(ctx, k))

	model, found := k.GetGovernanceModel(ctx, glm)
	require.True(t, found)
	require.Equal(t, &types.Decimal{Value: 9, Exponent: -2}, model.TapeFlipRate)
	require.Equal(t, &types.Decimal{Value: 10, Exponent: 0}, model.TapeEndGapLimit)
	require.Equal(t, threshold, model.ValidationThreshold)

	model, _ = k.GetGovernanceModel(ctx, other)
	require.Nil(t, model.TapeFlipRate, "a model outside the list keeps devshard's built-in value")
	_, found = k.GetGovernanceModel(ctx, "MiniMaxAI/MiniMax-M2.7")
	require.False(t, found, "a model the chain does not have is not created")

	logged := logs.String()
	require.Contains(t, logged, "MiniMaxAI/MiniMax-M2.7")
	require.Contains(t, logged, "deepseek-ai/DeepSeek-V4-Flash-0731")
}

func TestSetTapeThresholds_StoreWriteFailure(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	const glm = "zai-org/GLM-5.3-Flash"
	replaceModelsWithFailingWrites(t, &k, ctx, glm)

	err := setTapeThresholds(ctx, k)
	require.Error(t, err)
}

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func replaceModelsWithFailingWrites(t *testing.T, k *keeper.Keeper, ctx context.Context, modelID string) {
	t.Helper()
	backing := newMemKVStore()
	sb := collections.NewSchemaBuilder(backing)
	models := collections.NewMap(sb, types.ModelsPrefix, "models", collections.StringKey, codec.CollValue[types.Model](k.Codec()))
	_, err := sb.Build()
	require.NoError(t, err)
	require.NoError(t, models.Set(ctx, modelID, types.Model{Id: modelID}))
	backing.store.failWrites = true
	k.Models = models
}

type memKVStoreService struct {
	store *memKVStore
}

func newMemKVStore() *memKVStoreService {
	return &memKVStoreService{store: &memKVStore{data: map[string][]byte{}}}
}

func (s *memKVStoreService) OpenKVStore(context.Context) store.KVStore {
	return s.store
}

type memKVStore struct {
	data       map[string][]byte
	failWrites bool
}

func (s *memKVStore) Get(key []byte) ([]byte, error) {
	return s.data[string(key)], nil
}

func (s *memKVStore) Has(key []byte) (bool, error) {
	_, ok := s.data[string(key)]
	return ok, nil
}

func (s *memKVStore) Set(key, value []byte) error {
	if s.failWrites {
		return errors.New("injected store write failure")
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	s.data[string(key)] = cp
	return nil
}

func (s *memKVStore) Delete(key []byte) error {
	delete(s.data, string(key))
	return nil
}

func (s *memKVStore) Iterator(start, end []byte) (store.Iterator, error) {
	return nil, errors.New("iterator unused")
}

func (s *memKVStore) ReverseIterator(start, end []byte) (store.Iterator, error) {
	return nil, errors.New("iterator unused")
}
