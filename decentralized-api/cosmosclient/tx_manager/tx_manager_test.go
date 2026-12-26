package tx_manager

import (
	"context"
	"decentralized-api/internal/nats/server"
	"encoding/json"
	"strings"
	"testing"
	"time"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	feegrantkeeper "github.com/cosmos/cosmos-sdk/x/feegrant/keeper"
	"github.com/ignite/cli/v28/ignite/pkg/cosmosclient/mocks"
	natssrv "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/productscience/inference/api/inference/inference"
	testutil "github.com/productscience/inference/testutil/cosmoclient"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPack_Unpack_Msg(t *testing.T) {
	const (
		network = "cosmos"

		accountName = "cosmosaccount"
		mnemonic    = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
		passphrase  = "testpass"
	)

	rpc := mocks.NewRPCClient(t)
	client := testutil.NewMockClient(t, rpc, network, accountName, mnemonic, passphrase)

	rawTx := &inference.MsgClaimRewards{
		Creator:    "some_address",
		Seed:       123,
		EpochIndex: 7,
	}

	bz, err := client.Context().Codec.MarshalInterfaceJSON(rawTx)
	assert.NoError(t, err)

	timeout := getTimestamp(time.Now().UnixNano(), time.Second)
	b, err := json.Marshal(&txToSend{TxInfo: txInfo{RawTx: bz, Timeout: timeout}})
	assert.NoError(t, err)

	var tx txToSend
	err = json.Unmarshal(b, &tx)
	assert.NoError(t, err)

	var unpackedAny codectypes.Any
	err = client.Context().Codec.UnmarshalJSON(tx.TxInfo.RawTx, &unpackedAny)
	assert.NoError(t, err)

	var unmarshalledRawTx sdk.Msg
	err = client.Context().Codec.UnpackAny(&unpackedAny, &unmarshalledRawTx)
	assert.NoError(t, err)

	result := unmarshalledRawTx.(*types.MsgClaimRewards)

	assert.Equal(t, rawTx.Creator, result.Creator)
	assert.Equal(t, rawTx.Seed, result.Seed)
	assert.Equal(t, rawTx.EpochIndex, result.EpochIndex)
}

func TestPack_Unpack_Batch(t *testing.T) {
	const (
		network     = "cosmos"
		accountName = "cosmosaccount"
		mnemonic    = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
		passphrase  = "testpass"
	)

	rpc := mocks.NewRPCClient(t)
	client := testutil.NewMockClient(t, rpc, network, accountName, mnemonic, passphrase)
	cdc := client.Context().Codec

	msgs := []*inference.MsgClaimRewards{
		{Creator: "addr1", Seed: 1, EpochIndex: 10},
		{Creator: "addr2", Seed: 2, EpochIndex: 11},
		{Creator: "addr3", Seed: 3, EpochIndex: 12},
	}

	rawBatch := make([][]byte, len(msgs))
	for i, msg := range msgs {
		bz, err := cdc.MarshalInterfaceJSON(msg)
		assert.NoError(t, err)
		rawBatch[i] = bz
	}

	timeout := getTimestamp(time.Now().UnixNano(), time.Second)
	b, err := json.Marshal(&txToSend{
		TxInfo: txInfo{
			Id:       "batch-id",
			RawBatch: rawBatch,
			Timeout:  timeout,
		},
		Sent:     false,
		Attempts: 0,
	})
	assert.NoError(t, err)

	var tx txToSend
	err = json.Unmarshal(b, &tx)
	assert.NoError(t, err)

	assert.True(t, tx.TxInfo.IsBatch())
	assert.Len(t, tx.TxInfo.RawBatch, 3)

	for i, rawMsg := range tx.TxInfo.RawBatch {
		var unpackedAny codectypes.Any
		err = cdc.UnmarshalJSON(rawMsg, &unpackedAny)
		assert.NoError(t, err)

		var unmarshalledMsg sdk.Msg
		err = cdc.UnpackAny(&unpackedAny, &unmarshalledMsg)
		assert.NoError(t, err)

		result := unmarshalledMsg.(*types.MsgClaimRewards)
		assert.Equal(t, msgs[i].Creator, result.Creator)
		assert.Equal(t, msgs[i].Seed, result.Seed)
		assert.Equal(t, msgs[i].EpochIndex, result.EpochIndex)
	}
}

// ============================================================================
// Test helpers for retry logic tests
// ============================================================================

func startTestNatsServerForTxManager(t *testing.T) (*natssrv.Server, nats.JetStreamContext, *nats.Conn) {
	opts := &natssrv.Options{
		Host:      "127.0.0.1",
		Port:      -1, // random port
		JetStream: true,
		StoreDir:  t.TempDir(),
	}

	ns, err := natssrv.NewServer(opts)
	require.NoError(t, err)

	go ns.Start()
	require.True(t, ns.ReadyForConnections(5*time.Second))

	nc, err := nats.Connect(ns.ClientURL())
	require.NoError(t, err)

	js, err := nc.JetStream()
	require.NoError(t, err)

	// Create TxsToSendStream
	_, err = js.AddStream(&nats.StreamConfig{
		Name:     server.TxsToSendStream,
		Subjects: []string{server.TxsToSendStream},
		Storage:  nats.MemoryStorage,
	})
	require.NoError(t, err)

	// Create TxsToObserveStream
	_, err = js.AddStream(&nats.StreamConfig{
		Name:     server.TxsToObserveStream,
		Subjects: []string{server.TxsToObserveStream},
		Storage:  nats.MemoryStorage,
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		nc.Close()
		ns.Shutdown()
	})

	return ns, js, nc
}

func createTestManager(t *testing.T, js nats.JetStreamContext) *manager {
	return &manager{
		ctx:           context.Background(),
		natsJetStream: js,
		blockTimeTracker: &blockTimeTracker{
			latestBlockTime: time.Now(),
			lastUpdatedAt:   time.Now(),
			maxBlockTimeout: 10 * time.Second,
			pauseSending:    false,
		},
	}
}

// ============================================================================
// Unit tests for requeue helper
// ============================================================================

func TestRequeue_IncrementsAttemptsAndSetsTime(t *testing.T) {
	_, js, _ := startTestNatsServerForTxManager(t)
	m := createTestManager(t, js)

	tx := &txToSend{
		TxInfo: txInfo{
			Id: "test-tx-1",
		},
		Attempts:    0,
		RequeueTime: time.Time{}, // zero value
	}

	beforeRequeue := time.Now()
	err := m.requeue(tx)
	afterRequeue := time.Now()

	require.NoError(t, err)
	assert.Equal(t, 1, tx.Attempts, "Attempts should be incremented")
	assert.False(t, tx.RequeueTime.IsZero(), "RequeueTime should be set")
	assert.True(t, tx.RequeueTime.After(beforeRequeue) || tx.RequeueTime.Equal(beforeRequeue),
		"RequeueTime should be >= beforeRequeue")
	assert.True(t, tx.RequeueTime.Before(afterRequeue) || tx.RequeueTime.Equal(afterRequeue),
		"RequeueTime should be <= afterRequeue")
}

func TestRequeue_MaxAttemptsReturnsNil(t *testing.T) {
	_, js, _ := startTestNatsServerForTxManager(t)
	m := createTestManager(t, js)

	tx := &txToSend{
		TxInfo: txInfo{
			Id: "test-tx-max",
		},
		Attempts: 99, // Will become 100 after requeue, hitting maxAttempts
	}

	// Get initial stream info
	streamInfo, err := js.StreamInfo(server.TxsToSendStream)
	require.NoError(t, err)
	initialMsgs := streamInfo.State.Msgs

	err = m.requeue(tx)
	require.NoError(t, err)
	assert.Equal(t, 100, tx.Attempts, "Attempts should be incremented to 100")

	// Verify no message was published
	streamInfo, err = js.StreamInfo(server.TxsToSendStream)
	require.NoError(t, err)
	assert.Equal(t, initialMsgs, streamInfo.State.Msgs, "No message should be published when max attempts reached")
}

func TestRequeue_PublishesToSendStream(t *testing.T) {
	_, js, _ := startTestNatsServerForTxManager(t)
	m := createTestManager(t, js)

	tx := &txToSend{
		TxInfo: txInfo{
			Id:     "test-tx-publish",
			TxHash: "abc123",
		},
		Attempts: 0,
	}

	// Get initial stream info
	streamInfo, err := js.StreamInfo(server.TxsToSendStream)
	require.NoError(t, err)
	initialMsgs := streamInfo.State.Msgs

	err = m.requeue(tx)
	require.NoError(t, err)

	// Verify message was published
	streamInfo, err = js.StreamInfo(server.TxsToSendStream)
	require.NoError(t, err)
	assert.Equal(t, initialMsgs+1, streamInfo.State.Msgs, "One message should be published")

	// Verify message content
	sub, err := js.SubscribeSync(server.TxsToSendStream, nats.DeliverLast())
	require.NoError(t, err)
	defer sub.Unsubscribe()

	msg, err := sub.NextMsg(time.Second)
	require.NoError(t, err)

	var receivedTx txToSend
	err = json.Unmarshal(msg.Data, &receivedTx)
	require.NoError(t, err)

	assert.Equal(t, "test-tx-publish", receivedTx.TxInfo.Id)
	assert.Equal(t, 1, receivedTx.Attempts)
	assert.False(t, receivedTx.RequeueTime.IsZero())
}

// ============================================================================
// Unit tests for RequeueTime JSON serialization
// ============================================================================

func TestTxToSend_RequeueTimeSerializes(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond) // JSON loses nanosecond precision

	original := txToSend{
		TxInfo: txInfo{
			Id: "serialize-test",
		},
		Sent:        false,
		Attempts:    2,
		RequeueTime: now,
	}

	// Marshal to JSON
	data, err := json.Marshal(original)
	require.NoError(t, err)

	// Unmarshal back
	var restored txToSend
	err = json.Unmarshal(data, &restored)
	require.NoError(t, err)

	assert.Equal(t, original.TxInfo.Id, restored.TxInfo.Id)
	assert.Equal(t, original.Attempts, restored.Attempts)
	assert.Equal(t, original.Sent, restored.Sent)
	// Compare with truncated time since JSON loses some precision
	assert.True(t, restored.RequeueTime.Sub(original.RequeueTime).Abs() < time.Second,
		"RequeueTime should be preserved within 1 second precision")
}

func TestTxToSend_ZeroRequeueTimePreserved(t *testing.T) {
	tx := txToSend{
		TxInfo: txInfo{
			Id: "zero-time-test",
		},
		Attempts:    0,
		RequeueTime: time.Time{}, // zero value
	}

	data, err := json.Marshal(tx)
	require.NoError(t, err)

	// Unmarshal and verify zero time is preserved
	var restored txToSend
	err = json.Unmarshal(data, &restored)
	require.NoError(t, err)
	assert.True(t, restored.RequeueTime.IsZero(), "RequeueTime should remain zero after round-trip")
}

// ============================================================================
// Unit tests for delay check logic
// ============================================================================

func TestDelayCheck_RecentRequeueShouldBeDelayed(t *testing.T) {
	// Test the logic that checks if a requeued message should be delayed
	tx := txToSend{
		TxInfo:      txInfo{Id: "delay-test"},
		Attempts:    1,
		RequeueTime: time.Now(), // Just now - should be delayed
	}

	// Simulate the delay check logic from sendTxs
	if !tx.RequeueTime.IsZero() {
		elapsed := time.Since(tx.RequeueTime)
		shouldDelay := elapsed < defaultSenderNackDelay
		assert.True(t, shouldDelay, "Recently requeued message should be delayed")
	}
}

func TestDelayCheck_OldRequeueProcessedImmediately(t *testing.T) {
	// Test that old requeued messages are processed immediately
	tx := txToSend{
		TxInfo:      txInfo{Id: "old-requeue-test"},
		Attempts:    1,
		RequeueTime: time.Now().Add(-10 * time.Second), // 10 seconds ago
	}

	// Simulate the delay check logic from sendTxs
	if !tx.RequeueTime.IsZero() {
		elapsed := time.Since(tx.RequeueTime)
		shouldDelay := elapsed < defaultSenderNackDelay
		assert.False(t, shouldDelay, "Old requeued message should be processed immediately")
	}
}

func TestDelayCheck_FirstAttemptNoDelay(t *testing.T) {
	// First attempt has zero RequeueTime - should not delay
	tx := txToSend{
		TxInfo:      txInfo{Id: "first-attempt-test"},
		Attempts:    0,
		RequeueTime: time.Time{}, // zero - first attempt
	}

	// Zero RequeueTime means first attempt, should not delay
	assert.True(t, tx.RequeueTime.IsZero(), "First attempt should have zero RequeueTime")
}

// ============================================================================
// Integration test for max attempts terminates
// ============================================================================

func TestMaxAttemptsCheck(t *testing.T) {
	// Test the max attempts check logic directly
	testCases := []struct {
		name            string
		attempts        int
		shouldTerminate bool
	}{
		{"attempts 0", 0, false},
		{"attempts 50", 50, false},
		{"attempts 99", 99, false},
		{"attempts 100 (max)", 100, true},
		{"attempts 101 (over max)", 101, true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tx := txToSend{
				Attempts: tc.attempts,
			}

			shouldTerminate := tx.Attempts >= maxAttempts
			assert.Equal(t, tc.shouldTerminate, shouldTerminate,
				"Attempts=%d should terminate=%v", tc.attempts, tc.shouldTerminate)
		})
	}
}

func TestRequeueIntegration_MultipleRequeues(t *testing.T) {
	_, js, _ := startTestNatsServerForTxManager(t)
	m := createTestManager(t, js)

	tx := &txToSend{
		TxInfo: txInfo{
			Id: "multi-requeue-test",
		},
		Attempts: 97, // Start near max to test boundary
	}

	// First requeue (97 -> 98)
	err := m.requeue(tx)
	require.NoError(t, err)
	assert.Equal(t, 98, tx.Attempts)
	firstRequeueTime := tx.RequeueTime

	// Second requeue (98 -> 99)
	time.Sleep(10 * time.Millisecond) // Ensure time difference
	err = m.requeue(tx)
	require.NoError(t, err)
	assert.Equal(t, 99, tx.Attempts)
	assert.True(t, tx.RequeueTime.After(firstRequeueTime), "RequeueTime should be updated")

	// Third requeue (99 -> 100) - should hit max attempts
	err = m.requeue(tx)
	require.NoError(t, err)
	assert.Equal(t, 100, tx.Attempts)

	// Verify 2 messages published (third was at max, not published)
	streamInfo, err := js.StreamInfo(server.TxsToSendStream)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), streamInfo.State.Msgs, "Only 2 messages should be published (3rd hit max)")
}

func TestFeeRelatedHints(t *testing.T) {
	assert.Empty(t, feeRelatedHints(nil))
	assert.Empty(t, feeRelatedHints(&sdk.TxResponse{}))
	assert.Empty(t, feeRelatedHints(failedTx(sdkerrors.ErrOutOfGas, "out of gas")))

	grant := feeRelatedHints(&sdk.TxResponse{Code: 38, Codespace: "sdk", RawLog: "fee-grant not found: not found"})
	require.Len(t, grant, 1)
	assert.Contains(t, grant[0], "grant-ml-ops-permissions")

	expired := feeRelatedHints(failedTx(feegrant.ErrFeeLimitExpired, "basic allowance: fee allowance expired"))
	require.Len(t, expired, 1)
	assert.Equal(t, grant[0], expired[0])

	spent := feeRelatedHints(failedTx(feegrant.ErrFeeLimitExceeded, "gonka1cold does not allow to pay fees for gonka1warm: basic allowance: fee limit exceeded"))
	require.Len(t, spent, 1)
	assert.Contains(t, spent[0], "spend limit")
	assert.Contains(t, spent[0], "grant-ml-ops-permissions")

	fee := feeRelatedHints(failedTx(sdkerrors.ErrInsufficientFee, "insufficient fee: got 0ngonka, required at least 10ngonka"))
	require.Len(t, fee, 1)
	assert.Contains(t, fee[0], "enabled_fee_groups")
	assert.Contains(t, fee[0], "groups[].min_gas_price")
	assert.Contains(t, fee[0], "fee-tree")
	assert.Contains(t, fee[0], "feegrant")
	assert.NotContains(t, strings.ToLower(fee[0]), "set min_gas_price_ngonka")
	assert.NotContains(t, fee[0], "DAPI_CHAIN_NODE")

	funds := feeRelatedHints(failedTx(sdkerrors.ErrInsufficientFunds, "spendable balance 105000000ngonka is smaller than 10000000000ngonka: insufficient funds"))
	require.Len(t, funds, 1)
	assert.Contains(t, funds[0], "spendable")
	assert.Contains(t, funds[0], "CheckTx")
	assert.NotContains(t, funds[0], "will not send")
}

func TestFeeRelatedHints_CodeWinsOverText(t *testing.T) {
	// A renamed SDK message still yields the hint from codespace and code.
	spent := feeRelatedHints(failedTx(feegrant.ErrFeeLimitExceeded, "basic allowance: spend limit reached"))
	require.Len(t, spent, 1)
	assert.Contains(t, spent[0], "spend limit")

	// The text of an unrelated code does not pull a fee hint in.
	assert.Equal(t, []string{insufficientFundsHint},
		feeRelatedHints(failedTx(sdkerrors.ErrInsufficientFunds, "insufficient funds; fee limit exceeded")))

	// Unknown codespace or code falls back to the text.
	assert.Equal(t, []string{feeGrantSpentHint},
		feeRelatedHints(&sdk.TxResponse{Code: 99, Codespace: "custom", RawLog: "basic allowance: fee limit exceeded"}))
}

func TestFeeRelatedHints_MissingGrantFromKeeper(t *testing.T) {
	key := storetypes.NewKVStoreKey(feegrant.StoreKey)
	ctx := sdktestutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient"))
	k := feegrantkeeper.NewKeeper(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), runtime.NewKVStoreService(key), nil)

	err := k.UseGrantedFees(ctx, sdk.AccAddress("granter_____________"), sdk.AccAddress("grantee_____________"), nil, nil)
	require.Error(t, err)
	codespace, code, log := errorsmod.ABCIInfo(err, false)
	assert.Equal(t, []string{feeGrantHint},
		feeRelatedHints(&sdk.TxResponse{Codespace: codespace, Code: code, RawLog: log}))
}

func failedTx(err interface {
	Codespace() string
	ABCICode() uint32
}, rawLog string) *sdk.TxResponse {
	return &sdk.TxResponse{Code: err.ABCICode(), Codespace: err.Codespace(), RawLog: rawLog}
}

func TestSimFactory_SetsTimeoutAndGas(t *testing.T) {
	timeout := time.Now().Add(time.Minute)
	sim := simFactory(tx.Factory{}.WithUnordered(true), "alice", 1, timeout, nil, 105_000)
	require.True(t, sim.Unordered())
	require.Equal(t, timeout, sim.TimeoutTimestamp())
	require.Equal(t, uint64(105_000), sim.Gas())
	require.Equal(t, 1.0, sim.GasAdjustment())
}

func TestTimeoutTimestamp_UsesLatestBlockTime(t *testing.T) {
	block := time.Unix(1_700_000_000, 0)
	m := &manager{
		defaultTimeout:   30 * time.Second,
		blockTimeTracker: &blockTimeTracker{latestBlockTime: block},
	}
	got, err := m.timeoutTimestamp()
	require.NoError(t, err)
	require.False(t, got.IsZero())
	require.True(t, got.After(block))
	require.True(t, !got.Before(block.Add(30*time.Second)))
}

func TestRefreshBlockTimeForTimeout_NoClientLeavesCache(t *testing.T) {
	stale := time.Unix(1_700_000_000, 0)
	m := &manager{
		defaultTimeout: 30 * time.Second,
		blockTimeTracker: &blockTimeTracker{
			latestBlockTime: stale,
			lastUpdatedAt:   time.Unix(1, 0),
		},
	}
	require.NoError(t, m.refreshBlockTimeForTimeout())
	require.Equal(t, stale, m.blockTimeTracker.latestBlockTime)
}
