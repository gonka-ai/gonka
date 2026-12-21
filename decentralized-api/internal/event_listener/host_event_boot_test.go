package event_listener

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
	"unsafe"

	"common/nodemanager/gen"
	"decentralized-api/apiconfig"
	"decentralized-api/cosmosclient"
	"decentralized-api/cosmosclient/tx_manager"
	"decentralized-api/nodemanager"

	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/golang/protobuf/proto"
	"github.com/nats-io/nats.go"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// blockingHeadStore delays Head so construction that boots synchronously
// cannot return inside the review's 50 ms budget.
type blockingHeadStore struct {
	HostEventStore
	delay time.Duration
}

func (s blockingHeadStore) Head(ctx context.Context) (StoreHead, error) {
	time.Sleep(s.delay)
	return s.HostEventStore.Head(ctx)
}

// stubTxManager lets NewEventListener construct without a live chain node.
// Only GetClientContext is used during construction.
type stubTxManager struct{}

func (stubTxManager) SendTransactionAsyncWithRetry(sdk.Msg, ...tx_manager.TxSendOptions) (*sdk.TxResponse, error) {
	return &sdk.TxResponse{}, nil
}
func (stubTxManager) SendTransactionAsyncNoRetry(sdk.Msg, ...tx_manager.TxSendOptions) (*sdk.TxResponse, error) {
	return &sdk.TxResponse{}, nil
}
func (stubTxManager) SendBatchAsyncWithRetry([]sdk.Msg, ...tx_manager.TxSendOptions) error {
	return nil
}
func (stubTxManager) SendTransactionSyncNoRetry(proto.Message) (*ctypes.ResultTx, error) {
	return nil, nil
}
func (stubTxManager) BroadcastMessages(string, ...sdk.Msg) (*sdk.TxResponse, time.Time, error) {
	return &sdk.TxResponse{}, time.Now(), nil
}
func (stubTxManager) GetClientContext() client.Context    { return client.Context{} }
func (stubTxManager) GetKeyring() *keyring.Keyring        { return nil }
func (stubTxManager) GetApiAccount() apiconfig.ApiAccount { return apiconfig.ApiAccount{} }
func (stubTxManager) Status(context.Context) (*ctypes.ResultStatus, error) {
	return nil, nil
}
func (stubTxManager) BankBalances(context.Context, string) ([]sdk.Coin, error) {
	return nil, nil
}
func (stubTxManager) GetJetStream() nats.JetStreamContext    { return nil }
func (stubTxManager) RefreshFeeTree(*types.FeeParams)        {}
func (stubTxManager) SetStoreCommitPrev(map[string]uint32)   {}
func (stubTxManager) SetHardwarePrev([]*types.HardwareNode)  {}
func (stubTxManager) SimulateMsgs([]sdk.Msg) (uint64, error) { return 0, nil }
func (stubTxManager) SetStoreCommitIntrinsic(uint64, uint)   {}
func (stubTxManager) ClearStoreCommitIntrinsic()             {}
func (stubTxManager) StoreCommitRawLeaf() (uint64, uint64, uint64, bool) {
	return 0, 0, 0, false
}

func stubRecorder() cosmosclient.InferenceCosmosClient {
	rec := cosmosclient.InferenceCosmosClient{}
	field := reflect.ValueOf(&rec).Elem().FieldByName("manager")
	var mgr tx_manager.TxManager = stubTxManager{}
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(mgr))
	return rec
}

func TestNewEventListener_StoreHeadDoesNotBlockConstruction(t *testing.T) {
	dir := t.TempDir()
	inner, err := openSQLiteStore(filepath.Join(dir, hostEventDBFile), "writer-boot")
	require.NoError(t, err)
	t.Cleanup(func() { _ = inner.Close() })
	inner.generation = 4
	_, err = inner.AppendHeight(t.Context(), 1, 1, []apiconfig.HostEvent{blockOnly(1, 1)}, at(inner, 1, 0))
	require.NoError(t, err)

	store := blockingHeadStore{HostEventStore: inner, delay: 500 * time.Millisecond}
	ring := apiconfig.NewHostEventRing(16, uint64(time.Now().UnixNano()))

	start := time.Now()
	el := NewEventListener(
		&apiconfig.ConfigManager{},
		nil,
		nil,
		stubRecorder(),
		nil,
		func() {},
		nil,
		WithHostEventRing(ring),
		WithHostEventPersistence(store, dir),
	)
	elapsed := time.Since(start)
	require.Less(t, elapsed, 50*time.Millisecond)

	feed := el.HostEventFeed()
	require.NotNil(t, feed)
	require.False(t, feed.RingRestored())

	srv := nodemanager.NewServer(nil, nil, nil,
		nodemanager.WithHostEventRing(ring),
		nodemanager.WithHostEventLog(store),
		nodemanager.WithHostEventStatus(feed),
	)
	resp, err := srv.GetHostEvents(t.Context(), &gen.GetHostEventsRequest{
		Subscribe: []gen.HostEventKind{gen.HostEventKind_HOST_EVENT_KIND_BLOCK},
	})
	require.NoError(t, err)
	require.NotEmpty(t, resp.Events)
	require.Equal(t, int64(1), resp.Events[0].GetBlock().GetHeight())
}
