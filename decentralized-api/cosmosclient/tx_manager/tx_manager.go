package tx_manager

import (
	"common/logging"
	"context"
	"decentralized-api/apiconfig"
	"decentralized-api/internal/nats/server"
	"decentralized-api/observability"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/tx"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/golang/protobuf/proto"
	"github.com/google/uuid"
	"github.com/ignite/cli/v28/ignite/pkg/cosmosclient"

	"strings"

	"github.com/nats-io/nats.go"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	v1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/productscience/inference/app"
	blstypes "github.com/productscience/inference/x/bls/types"
	collateraltypes "github.com/productscience/inference/x/collateral/types"
	"github.com/productscience/inference/x/inference/types"
	restrictionstypes "github.com/productscience/inference/x/restrictions/types"
	streamvestingtypes "github.com/productscience/inference/x/streamvesting/types"
)

const (
	txSenderConsumer   = "tx-sender"
	txObserverConsumer = "tx-observer"

	defaultSenderNackDelay   = time.Second * 7
	defaultObserverNackDelay = time.Second * 5

	hashHeader = "TX_HASH"
	idHeader   = "TX_ID"

	maxBlockTimeDrift = 120 * time.Second

	// BatchGasLimit is the maximum gas one transaction may declare.
	// DAPI puts several messages in that one transaction. This is not a
	// per-message cap and not the block gas limit. It must not exceed
	// NetworkDutyFeeBypassDecorator.GasCap so a fee-exempt duty transaction
	// is not rejected by the duty gas cap.
	BatchGasLimit = 1_000_000_000
)

// TxSendOptions is per-broadcast configuration for the generic signer.
// WithRetry, NoRetry, and SendBatch all take the same options; unused
// fields are ignored. Do not special-case message types in getSignedBytes.
type TxSendOptions struct {
	// TimeoutHeight is copied onto the tx body when > 0 (SDK timeout_height).
	TimeoutHeight uint64
	// DeadlineBlock is the retry/observe queue cutoff. Used by WithRetry and
	// SendBatch. If 0, WithRetry computes height + getMaxBlocksForType.
	// NoRetry ignores this field.
	DeadlineBlock int64
}

func firstTxSendOptions(opts []TxSendOptions) TxSendOptions {
	if len(opts) > 0 {
		return opts[0]
	}
	return TxSendOptions{}
}

type TxManager interface {
	SendTransactionAsyncWithRetry(rawTx sdk.Msg, opts ...TxSendOptions) (*sdk.TxResponse, error)
	SendTransactionAsyncNoRetry(rawTx sdk.Msg, opts ...TxSendOptions) (*sdk.TxResponse, error)
	SendBatchAsyncWithRetry(msgs []sdk.Msg, opts ...TxSendOptions) error
	SendTransactionSyncNoRetry(msg proto.Message) (*ctypes.ResultTx, error)
	BroadcastMessages(id string, msgs ...sdk.Msg) (*sdk.TxResponse, time.Time, error)
	GetClientContext() client.Context
	GetKeyring() *keyring.Keyring
	GetApiAccount() apiconfig.ApiAccount
	Status(ctx context.Context) (*ctypes.ResultStatus, error)
	BankBalances(ctx context.Context, address string) ([]sdk.Coin, error)
	GetJetStream() nats.JetStreamContext
	RefreshFeeTree(fp *types.FeeParams)
	SetStoreCommitPrev(prev map[string]uint32)
	SetHardwarePrev(nodes []*types.HardwareNode)
	SimulateMsgs(msgs []sdk.Msg) (uint64, error)
	SetStoreCommitIntrinsic(gas uint64, calibratedEntries uint)
	ClearStoreCommitIntrinsic()
	StoreCommitRawLeaf() (rate, base, gasPerNew uint64, loaded bool)
}

type blockTimeTracker struct {
	latestBlockTime time.Time
	lastUpdatedAt   time.Time
	maxBlockTimeout time.Duration
	pauseSending    bool
	mtx             sync.Mutex
}

type manager struct {
	ctx               context.Context
	client            *cosmosclient.Client
	apiAccount        *apiconfig.ApiAccount
	txFactory         *tx.Factory
	accountRetriever  client.AccountRetriever
	address           string
	defaultTimeout    time.Duration
	natsConnection    *nats.Conn
	natsJetStream     nats.JetStreamContext
	blockTimeTracker  *blockTimeTracker
	getHeightFunc     func() int64
	minGasPriceNgonka int64
	txGasMultiplier   float64
	feeTree           *FeeTreeCache
}

func StartTxManager(
	ctx context.Context,
	client *cosmosclient.Client,
	account *apiconfig.ApiAccount,
	defaultTimeout time.Duration,
	natsConnection *nats.Conn,
	address string,
	minGasPriceNgonka int64,
	txGasMultiplier float64,
	getHeight func() int64) (*manager, error) {
	js, err := natsConnection.JetStream()
	if err != nil {
		return nil, err
	}

	// Register all module interfaces to match admin server codec
	app.RegisterLegacyModules(client.Context().InterfaceRegistry)
	types.RegisterInterfaces(client.Context().InterfaceRegistry)
	banktypes.RegisterInterfaces(client.Context().InterfaceRegistry)
	v1.RegisterInterfaces(client.Context().InterfaceRegistry)
	upgradetypes.RegisterInterfaces(client.Context().InterfaceRegistry)
	collateraltypes.RegisterInterfaces(client.Context().InterfaceRegistry)
	restrictionstypes.RegisterInterfaces(client.Context().InterfaceRegistry)
	blstypes.RegisterInterfaces(client.Context().InterfaceRegistry)
	streamvestingtypes.RegisterInterfaces(client.Context().InterfaceRegistry)
	feegrant.RegisterInterfaces(client.Context().InterfaceRegistry)

	m := &manager{
		ctx:               ctx,
		client:            client,
		address:           address,
		apiAccount:        account,
		accountRetriever:  authtypes.AccountRetriever{},
		defaultTimeout:    defaultTimeout,
		natsConnection:    natsConnection,
		natsJetStream:     js,
		getHeightFunc:     getHeight,
		minGasPriceNgonka: minGasPriceNgonka,
		txGasMultiplier:   apiconfig.ResolveTxGasMultiplier(txGasMultiplier),
		feeTree:           newFeeTreeCache(),
		blockTimeTracker: &blockTimeTracker{
			maxBlockTimeout: 10 * time.Second,
		},
	}
	if err := m.sendTxs(); err != nil {
		return nil, err
	}

	if err := m.observeTxs(); err != nil {
		return nil, err
	}

	return m, nil
}

const maxAttempts = 100

func getJitteredDelay(base time.Duration) time.Duration {
	jitterFactor := 0.7 + rand.Float64()*0.6
	return time.Duration(float64(base) * jitterFactor)
}

type txToSend struct {
	TxInfo      txInfo
	Sent        bool
	Attempts    int
	RequeueTime time.Time `json:",omitempty"`
}

type txInfo struct {
	Id            string
	RawTx         []byte
	RawBatch      [][]byte
	TxHash        string
	Timeout       time.Time
	Attempts      int
	DeadlineBlock int64  `json:",omitempty"` // Block after which retry/observe is stale
	TimeoutHeight uint64 `json:",omitempty"` // SDK timeout_height, reapplied on retry
}

func (t *txInfo) IsBatch() bool {
	return len(t.RawBatch) > 0
}

func (t txInfo) sendOpts() TxSendOptions {
	return TxSendOptions{
		TimeoutHeight: t.TimeoutHeight,
		DeadlineBlock: t.DeadlineBlock,
	}
}

func (m *manager) GetApiAccount() apiconfig.ApiAccount {
	return *m.apiAccount
}

func (m *manager) Status(ctx context.Context) (*ctypes.ResultStatus, error) {
	return m.client.Status(ctx)
}

func (m *manager) SendTransactionAsyncWithRetry(rawTx sdk.Msg, opts ...TxSendOptions) (*sdk.TxResponse, error) {
	id := uuid.New().String()
	logging.Debug("SendTransactionAsyncWithRetry: sending tx", types.Messages, "tx_id", id)

	sendOpts := firstTxSendOptions(opts)
	if sendOpts.DeadlineBlock <= 0 {
		msgType := sdk.MsgTypeURL(rawTx)
		sendOpts.DeadlineBlock = m.getLatestBlockHeight() + getMaxBlocksForType(msgType)
	}

	if halt, err := m.updateChainHalt(); err != nil || halt {
		logging.Error("chain is slowing down or couldn't fetch actual chain status", types.Messages, "latest_block_timestamp", m.blockTimeTracker.latestBlockTime)

		if err := m.putOnRetry(id, "", time.Time{}, rawTx, 0, false, sendOpts); err != nil {
			logging.Error("failed to put in queue", types.Messages, "tx_id", id, "resend_err", err)
			return nil, fmt.Errorf("%w: tx_id=%s: %w", ErrTxRetryEnqueueFailed, id, err)
		}
		return &sdk.TxResponse{}, nil
	}

	resp, timeout, broadcastErr := m.broadcastMessage(id, rawTx, sendOpts)
	if broadcastErr != nil {
		// Check if broadcast error is retryable
		if isRetryableBroadcastError(broadcastErr) {
			if err := m.putOnRetry(id, "", timeout, rawTx, 1, false, sendOpts); err != nil {
				logging.Error("tx failed to broadcast, failed to put in queue", types.Messages, "tx_id", id, "broadcast_err", broadcastErr, "resend_err", err)
				return nil, fmt.Errorf("%w: tx_id=%s: broadcast_err=%v: %w", ErrTxRetryEnqueueFailed, id, broadcastErr, err)
			}
			return nil, ErrTxQueuedForRetry
		}
		// Non-retryable broadcast error - fail immediately
		logging.Error("SendTransactionAsyncWithRetry: non-retryable broadcast error", types.Messages, "tx_id", id, "err", broadcastErr)
		return nil, broadcastErr
	}

	// Classify the response to determine action
	action := classifyBroadcastResponse(resp)
	switch action {
	case TxActionFail:
		logging.Warn("Non-retryable business error, failing immediately", types.Messages,
			"tx_id", id, "code", resp.Code, "codespace", resp.Codespace, "rawLog", resp.RawLog)
		return nil, NewTransactionErrorFromResponse(resp)
	case TxActionRetry:
		logging.Warn("Retryable response error, queuing for retry", types.Messages,
			"tx_id", id, "code", resp.Code, "rawLog", resp.RawLog)
		if err := m.putOnRetry(id, "", timeout, rawTx, 1, false, sendOpts); err != nil {
			logging.Error("tx failed, failed to put in queue for retry", types.Messages, "tx_id", id, "err", err)
			return nil, fmt.Errorf("%w: tx_id=%s: code=%d: %w", ErrTxRetryEnqueueFailed, id, resp.Code, err)
		}
		return nil, ErrTxQueuedForRetry
	case TxActionObserve:
		// Success or tx-in-mempool - queue for observation
		if err := m.putOnRetry(id, resp.TxHash, timeout, rawTx, 1, true, sendOpts); err != nil {
			logging.Error("tx broadcast, but failed to put in queue", types.Messages, "tx_id", id, "err", err)
		}
		return resp, nil
	}

	// Should never reach here, but fail safe
	logging.Error("Unexpected classification result", types.Messages, "tx_id", id)
	return nil, fmt.Errorf("unexpected broadcast classification result for tx_id %s", id)
}

func (m *manager) SendBatchAsyncWithRetry(msgs []sdk.Msg, opts ...TxSendOptions) error {
	if len(msgs) == 0 {
		return nil
	}

	sendOpts := firstTxSendOptions(opts)
	if sendOpts.DeadlineBlock <= 0 {
		var minBlocks int64 = defaultMaxBlocks
		for _, msg := range msgs {
			if blocks := getMaxBlocksForType(sdk.MsgTypeURL(msg)); blocks < minBlocks {
				minBlocks = blocks
			}
		}
		sendOpts.DeadlineBlock = m.getLatestBlockHeight() + minBlocks
	}

	if len(msgs) == 1 {
		_, err := m.SendTransactionAsyncWithRetry(msgs[0], sendOpts)
		return err
	}

	id := uuid.New().String()
	logging.Debug("SendBatchAsyncWithRetry: sending batch", types.Messages, "tx_id", id, "count", len(msgs))

	if halt, err := m.updateChainHalt(); err != nil || halt {
		logging.Error("chain is slowing down or couldn't fetch actual chain status", types.Messages, "latest_block_timestamp", m.blockTimeTracker.latestBlockTime)

		if err := m.putBatchOnRetry(id, msgs, "", time.Time{}, 0, false, sendOpts); err != nil {
			logging.Error("failed to put batch in queue", types.Messages, "tx_id", id, "resend_err", err)
			return fmt.Errorf("%w: tx_id=%s: %w", ErrTxRetryEnqueueFailed, id, err)
		}
		return nil
	}

	resp, timeout, broadcastErr := m.broadcastMessagesAtAttemptWithOpts(id, 0, msgs, sendOpts)
	if broadcastErr != nil {
		// Check if broadcast error is retryable
		if isRetryableBroadcastError(broadcastErr) {
			if err := m.putBatchOnRetry(id, msgs, "", timeout, 1, false, sendOpts); err != nil {
				logging.Error("batch failed to broadcast, failed to put in queue", types.Messages, "tx_id", id, "broadcast_err", broadcastErr, "resend_err", err)
				return fmt.Errorf("%w: tx_id=%s: broadcast_err=%v: %w", ErrTxRetryEnqueueFailed, id, broadcastErr, err)
			}
			return ErrTxQueuedForRetry
		}
		// Non-retryable broadcast error - fail immediately
		logging.Error("SendBatchAsyncWithRetry: non-retryable broadcast error", types.Messages, "tx_id", id, "err", broadcastErr)
		return broadcastErr
	}

	// Classify the response to determine action
	action := classifyBroadcastResponse(resp)
	switch action {
	case TxActionFail:
		logging.Warn("Non-retryable business error in batch, failing immediately", types.Messages,
			"tx_id", id, "code", resp.Code, "codespace", resp.Codespace, "rawLog", resp.RawLog)
		return NewTransactionErrorFromResponse(resp)
	case TxActionRetry:
		logging.Warn("Retryable response error in batch, queuing for retry", types.Messages,
			"tx_id", id, "code", resp.Code, "rawLog", resp.RawLog)
		if err := m.putBatchOnRetry(id, msgs, "", timeout, 1, false, sendOpts); err != nil {
			logging.Error("batch failed, failed to put in queue for retry", types.Messages, "tx_id", id, "err", err)
			return fmt.Errorf("%w: tx_id=%s: code=%d: %w", ErrTxRetryEnqueueFailed, id, resp.Code, err)
		}
		return ErrTxQueuedForRetry
	case TxActionObserve:
		// Success or tx-in-mempool - queue for observation
		if err := m.putBatchOnRetry(id, msgs, resp.TxHash, timeout, 1, true, sendOpts); err != nil {
			logging.Error("batch broadcast, but failed to put in queue", types.Messages, "tx_id", id, "err", err)
		}
		return nil
	}

	// Should never reach here, but fail safe
	logging.Error("Unexpected classification result for batch", types.Messages, "tx_id", id)
	return fmt.Errorf("unexpected broadcast classification result for batch tx_id %s", id)
}

func (m *manager) SendTransactionAsyncNoRetry(rawTx sdk.Msg, opts ...TxSendOptions) (*sdk.TxResponse, error) {
	id := uuid.New().String()
	logging.Debug("SendTransactionAsyncNoRetry: sending tx", types.Messages, "tx_id", id, "originalMsgType", sdk.MsgTypeURL(rawTx))
	_, err := m.updateChainHalt()
	if err != nil {
		return nil, err
	}
	sendOpts := firstTxSendOptions(opts)
	resp, _, broadcastErr := m.broadcastMessage(id, rawTx, sendOpts)
	return resp, errorFromCheckTx(resp, broadcastErr)
}

func (m *manager) SendTransactionSyncNoRetry(msg proto.Message) (*ctypes.ResultTx, error) {
	id := uuid.New().String()
	logging.Debug("SendTransactionSyncNoRetry: sending tx", types.Messages, "tx_id", id)
	_, err := m.updateChainHalt()
	if err != nil {
		return nil, err
	}
	resp, _, err := m.broadcastMessage(id, msg)
	if err != nil {
		return nil, err
	}

	logging.Debug("Transaction broadcast successful", types.Messages, "tx_id", id, "tx_hash", resp.TxHash)
	result, err := m.WaitForResponse(resp.TxHash)
	if err != nil {
		logging.Error("Failed to wait for transaction", types.Messages, "tx_id", id, "tx_hash", resp.TxHash, "error", err)
		return nil, err
	}
	return result, nil
}

func (m *manager) GetKeyring() *keyring.Keyring {
	return &m.client.AccountRegistry.Keyring
}

func (m *manager) putOnRetry(
	id,
	txHash string,
	timeout time.Time,
	rawTx sdk.Msg,
	attempts int,
	sent bool,
	opts TxSendOptions,
) error {
	logging.Debug("putOnRetry: tx with params", types.Messages,
		"tx_id", id,
		"tx_hash", txHash,
		"timeout", timeout.String(),
		"sent", sent,
		"deadlineBlock", opts.DeadlineBlock,
		"timeoutHeight", opts.TimeoutHeight,
	)

	if attempts >= maxAttempts {
		logging.Warn("tx reached max attempts", types.Messages, "tx_id", id)
		return nil
	}

	bz, err := m.client.Context().Codec.MarshalInterfaceJSON(rawTx)
	if err != nil {
		return err
	}

	if id == "" {
		id = uuid.New().String()
	}

	b, err := json.Marshal(&txToSend{
		TxInfo: txInfo{
			Id:            id,
			RawTx:         bz,
			TxHash:        txHash,
			Timeout:       timeout,
			DeadlineBlock: opts.DeadlineBlock,
			TimeoutHeight: opts.TimeoutHeight,
		},
		Sent:     sent,
		Attempts: attempts,
	})
	if err != nil {
		return err
	}
	msg := &nats.Msg{Subject: server.TxsToSendStream, Data: b, Header: nats.Header{}}
	msg.Header.Set(idHeader, id)
	msg.Header.Set(hashHeader, txHash)
	_, err = m.natsJetStream.PublishMsg(msg)
	return err
}

func (m *manager) putBatchOnRetry(
	id string,
	msgs []sdk.Msg,
	txHash string,
	timeout time.Time,
	attempts int,
	sent bool,
	opts TxSendOptions,
) error {
	logging.Debug("putBatchOnRetry: batch with params", types.Messages,
		"tx_id", id,
		"tx_hash", txHash,
		"timeout", timeout.String(),
		"sent", sent,
		"count", len(msgs),
		"deadlineBlock", opts.DeadlineBlock,
		"timeoutHeight", opts.TimeoutHeight,
	)

	if attempts >= maxAttempts {
		logging.Warn("batch tx reached max attempts", types.Messages, "tx_id", id)
		return nil
	}

	rawBatch := make([][]byte, len(msgs))
	for i, msg := range msgs {
		bz, err := m.client.Context().Codec.MarshalInterfaceJSON(msg)
		if err != nil {
			return err
		}
		rawBatch[i] = bz
	}

	if id == "" {
		id = uuid.New().String()
	}

	b, err := json.Marshal(&txToSend{
		TxInfo: txInfo{
			Id:            id,
			RawBatch:      rawBatch,
			TxHash:        txHash,
			Timeout:       timeout,
			DeadlineBlock: opts.DeadlineBlock,
			TimeoutHeight: opts.TimeoutHeight,
		},
		Sent:     sent,
		Attempts: attempts,
	})
	if err != nil {
		return err
	}
	msg := &nats.Msg{Subject: server.TxsToSendStream, Data: b, Header: nats.Header{}}
	msg.Header.Set(idHeader, id)
	msg.Header.Set(hashHeader, txHash)
	_, err = m.natsJetStream.PublishMsg(msg)
	return err
}

func (m *manager) putInfoToObserve(info txInfo) error {
	logging.Debug("putInfoToObserve: tx with params", types.Messages,
		"tx_id", info.Id,
		"tx_hash", info.TxHash,
		"timeout", info.Timeout.String(),
	)

	b, err := json.Marshal(&info)
	if err != nil {
		return err
	}
	msg := &nats.Msg{Subject: server.TxsToObserveStream, Data: b, Header: nats.Header{}}
	msg.Header.Set(idHeader, info.Id)
	msg.Header.Set(hashHeader, info.TxHash)
	_, err = m.natsJetStream.PublishMsg(msg)
	return err
}

func (m *manager) requeue(tx *txToSend) error {
	tx.Attempts++
	tx.RequeueTime = time.Now()
	if tx.Attempts >= maxAttempts {
		logging.Warn("tx max attempts reached", types.Messages, "id", tx.TxInfo.Id)
		return nil
	}
	b, err := json.Marshal(tx)
	if err != nil {
		return err
	}
	msg := &nats.Msg{Subject: server.TxsToSendStream, Data: b, Header: nats.Header{}}
	msg.Header.Set(idHeader, tx.TxInfo.Id)
	msg.Header.Set(hashHeader, tx.TxInfo.TxHash)
	_, err = m.natsJetStream.PublishMsg(msg)
	return err
}

func (m *manager) sendTxs() error {
	logging.Info("Tx manager: sending txs: run in background", types.Messages)

	_, err := m.natsJetStream.Subscribe(server.TxsToSendStream, func(msg *nats.Msg) {
		if halt, _ := m.updateChainHalt(); halt {
			logging.Warn("node paused, delaying tx", types.Messages,
				"latest_block_timestamp", m.blockTimeTracker.latestBlockTime)
			msg.NakWithDelay(getJitteredDelay(defaultSenderNackDelay))
			return
		}

		txId := msg.Header.Get(idHeader)
		txHash := msg.Header.Get(hashHeader)
		logging.Debug("sendTxs processing", types.Messages, "id", txId, "hash", txHash)

		var tx txToSend
		if err := json.Unmarshal(msg.Data, &tx); err != nil {
			logging.Error("error unmarshaling tx_to_send", types.Messages, "err", err, "id", txId, "hash", txHash)
			msg.Term() // malformed, drop it
			return
		}

		logging.Debug("SendTxs: got tx", types.Messages, "id", tx.TxInfo.Id, "attempts", tx.Attempts)

		if tx.Attempts >= maxAttempts {
			logging.Warn("tx max attempts reached", types.Messages, "id", tx.TxInfo.Id)
			msg.Term()
			return
		}

		if !tx.RequeueTime.IsZero() {
			elapsed := time.Since(tx.RequeueTime)
			jitteredDelay := getJitteredDelay(defaultSenderNackDelay)
			if elapsed < jitteredDelay {
				msg.NakWithDelay(jitteredDelay - elapsed)
				return
			}
		}

		currentHeight := m.getLatestBlockHeight()
		if tx.TxInfo.DeadlineBlock > 0 && currentHeight > tx.TxInfo.DeadlineBlock {
			logging.Warn("tx expired by block deadline, dropping", types.Messages,
				"id", tx.TxInfo.Id,
				"hash", tx.TxInfo.TxHash,
				"deadline", tx.TxInfo.DeadlineBlock,
				"currentHeight", currentHeight)
			msg.Term()
			return
		}

		var resp *sdk.TxResponse
		var timeout time.Time
		var broadcastErr error

		if tx.TxInfo.IsBatch() {
			msgs, err := m.unpackBatch(tx.TxInfo.RawBatch)
			if err != nil {
				logging.Error("error unpacking batch", types.Messages, "id", tx.TxInfo.Id, "err", err)
				msg.Term()
				return
			}

			if !tx.Sent {
				logging.Debug("start broadcast batch async", types.Messages, "id", tx.TxInfo.Id, "attempt", tx.TxInfo.Attempts)
				resp, timeout, broadcastErr = m.broadcastMessagesAtAttemptWithOpts(tx.TxInfo.Id, tx.TxInfo.Attempts, msgs, tx.TxInfo.sendOpts())
			}
		} else {
			rawTx, err := m.unpackTx(tx.TxInfo.RawTx)
			if err != nil {
				logging.Error("error unpacking raw tx", types.Messages, "id", tx.TxInfo.Id, "err", err)
				msg.Term() // malformed, drop it
				return
			}

			if !tx.Sent {
				logging.Debug("start broadcast tx async", types.Messages, "id", tx.TxInfo.Id, "attempt", tx.TxInfo.Attempts)
				resp, timeout, broadcastErr = m.broadcastMessagesAtAttemptWithOpts(tx.TxInfo.Id, tx.TxInfo.Attempts, []sdk.Msg{rawTx}, tx.TxInfo.sendOpts())
			}
		}

		if !tx.Sent {
			if broadcastErr != nil {
				// Check if broadcast error is retryable
				if isRetryableBroadcastError(broadcastErr) {
					logging.Warn("retryable broadcast error, requeuing", types.Messages, "id", tx.TxInfo.Id, "err", broadcastErr)
					if err := m.requeue(&tx); err != nil {
						logging.Error("requeue failed, dropping tx", types.Messages, "id", tx.TxInfo.Id, "err", err)
					}
					msg.Ack()
					return
				}
				// Non-retryable broadcast error - drop permanently
				logging.Error("non-retryable broadcast error in sendTxs, dropping", types.Messages, "id", tx.TxInfo.Id, "err", broadcastErr)
				msg.Term()
				return
			}

			// Classify the response to determine action
			action := classifyBroadcastResponse(resp)
			switch action {
			case TxActionFail:
				logging.Warn("Non-retryable business error in sendTxs, dropping", types.Messages,
					"id", tx.TxInfo.Id, "code", resp.Code, "codespace", resp.Codespace, "rawLog", resp.RawLog)
				msg.Term()
				return
			case TxActionRetry:
				logging.Warn("Retryable response error, requeuing", types.Messages,
					"id", tx.TxInfo.Id, "code", resp.Code, "rawLog", resp.RawLog)
				if err := m.requeue(&tx); err != nil {
					logging.Error("requeue failed, dropping tx", types.Messages, "id", tx.TxInfo.Id, "err", err)
				}
				msg.Ack()
				return
			case TxActionObserve:
				// Success or tx-in-mempool - continue to observer
				tx.TxInfo.Timeout = timeout
				tx.TxInfo.TxHash = resp.TxHash
				tx.Sent = true
			}
		}

		logging.Debug("tx broadcast, put to observe", types.Messages, "id", tx.TxInfo.Id, "tx_hash", tx.TxInfo.TxHash, "timeout", tx.TxInfo.Timeout.String())

		if err := m.putInfoToObserve(tx.TxInfo); err != nil {
			logging.Error("error pushing to observe queue, tx broadcast but untracked",
				types.Messages, "id", tx.TxInfo.Id, "txHash", tx.TxInfo.TxHash, "err", err)
		}
		msg.Ack()
	}, nats.Durable(txSenderConsumer), nats.ManualAck())
	return err
}

func (m *manager) observeTxs() error {
	logging.Info("Tx manager: observeTxs txs: run in background", types.Messages)
	_, err := m.natsJetStream.Subscribe(server.TxsToObserveStream, func(msg *nats.Msg) {
		if halt, _ := m.updateChainHalt(); halt {
			logging.Warn("node paused, delaying observe", types.Messages,
				"latest_block_timestamp", m.blockTimeTracker.latestBlockTime)
			msg.NakWithDelay(defaultObserverNackDelay)
			return
		}

		var tx txInfo
		if err := json.Unmarshal(msg.Data, &tx); err != nil {
			logging.Error("error unmarshaling tx_to_observe", types.Messages, "err", err)
			msg.Term()
			return
		}

		currentHeight := m.getLatestBlockHeight()
		if tx.DeadlineBlock > 0 && currentHeight > tx.DeadlineBlock {
			logging.Warn("tx expired by block deadline in observer, dropping", types.Messages,
				"id", tx.Id,
				"deadline", tx.DeadlineBlock,
				"currentHeight", currentHeight)
			msg.Term()
			return
		}

		var rawTx sdk.Msg
		var msgs []sdk.Msg
		var err error

		if tx.IsBatch() {
			msgs, err = m.unpackBatch(tx.RawBatch)
		} else {
			rawTx, err = m.unpackTx(tx.RawTx)
		}

		if err != nil {
			msg.Term()
			return
		}

		if tx.TxHash == "" {
			logging.Warn("tx hash is empty", types.Messages, "tx_id", tx.Id)

			tx.Attempts++
			var retryErr error
			if tx.IsBatch() {
				retryErr = m.putBatchOnRetry(tx.Id, msgs, "", time.Time{}, tx.Attempts, false, tx.sendOpts())
			} else {
				retryErr = m.putOnRetry(tx.Id, "", time.Time{}, rawTx, tx.Attempts, false, tx.sendOpts())
			}

			if retryErr != nil {
				msg.NakWithDelay(defaultObserverNackDelay)
				return
			}
			msg.Ack()
			return
		}

		found, err := m.checkTxStatus(tx.TxHash)
		if found {
			logging.Debug("tx found, remove tx from observer queue", types.Messages, "tx_id", tx.Id, "txHash", tx.TxHash)
			if err := msg.Ack(); err != nil {
				logging.Error("ack error", types.Messages, "tx_id", tx.Id, "err", err)
			}
			return
		}

		if errors.Is(err, ErrDecodingTxHash) {
			msg.Term()
			return
		}

		if errors.Is(err, ErrTxNotFound) {
			if m.blockTimeTracker.latestBlockTime.After(tx.Timeout) {
				logging.Debug("tx expired", types.Messages, "tx_id", tx.Id, "tx_hash", tx.TxHash, "tx_timestamp", tx.Timeout, "latest_block_timestamp", m.blockTimeTracker.latestBlockTime)
				tx.Attempts++

				var retryErr error
				if tx.IsBatch() {
					retryErr = m.putBatchOnRetry(tx.Id, msgs, "", time.Time{}, tx.Attempts, false, tx.sendOpts())
				} else {
					retryErr = m.putOnRetry(tx.Id, "", time.Time{}, rawTx, tx.Attempts, false, tx.sendOpts())
				}

				if retryErr != nil {
					msg.NakWithDelay(defaultObserverNackDelay)
					return
				}
				msg.Ack()
				return
			}
		}

		// Likely: The tx is not (yet) found, and the tx hasn't expired
		msg.NakWithDelay(defaultObserverNackDelay)
	}, nats.Durable(txObserverConsumer), nats.ManualAck())
	return err
}

func (m *manager) GetClientContext() client.Context {
	return m.client.Context()
}

func (m *manager) checkTxStatus(hash string) (bool, error) {
	bz, err := hex.DecodeString(hash)
	if err != nil {
		logging.Error("checkTxStatus: error decoding tx hash", types.Messages, "err", err)
		return false, ErrDecodingTxHash
	}

	resp, err := m.client.Context().Client.Tx(m.ctx, bz, false)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return false, ErrTxNotFound
		}
		return false, err
	}

	if resp.TxResult.Code != 0 {
		logging.Error("checkTxStatus: tx failed on-chain", types.Messages, "txHash", hash, "code", resp.TxResult.Code, "codespace", resp.TxResult.Codespace, "rawLog", resp.TxResult.Log)
	}
	logging.Debug("checkTxStatus: found tx result", types.Messages, "txHash", hash, "resp", resp)
	return true, nil
}

func (m *manager) WaitForResponse(txHash string) (*ctypes.ResultTx, error) {
	ctx, cancel := context.WithTimeout(m.ctx, time.Second*15)
	defer cancel()

	transactionAppliedResult, err := m.client.WaitForTx(ctx, txHash)
	if err != nil {
		logging.Error("Failed to wait for transaction", types.Messages, "error", err, "result", transactionAppliedResult)
		return nil, err
	}

	txResult := transactionAppliedResult.TxResult
	if txResult.Code != 0 {
		logging.Error("Transaction failed on-chain", types.Messages, "txHash", txHash, "code", txResult.Code, "codespace", txResult.Codespace, "rawLog", txResult.Log)
		return nil, NewTransactionErrorFromResult(transactionAppliedResult)
	}
	return transactionAppliedResult, nil
}

func (m *manager) BankBalances(ctx context.Context, address string) ([]sdk.Coin, error) {
	return m.client.BankBalances(ctx, address, nil)
}

func (m *manager) GetJetStream() nats.JetStreamContext {
	return m.natsJetStream
}

func (m *manager) RefreshFeeTree(fp *types.FeeParams) {
	if m.feeTree != nil {
		m.feeTree.Load(fp)
	}
}

func (m *manager) SetStoreCommitPrev(prev map[string]uint32) {
	if m.feeTree != nil {
		m.feeTree.SetStoreCommitPrev(prev)
	}
}

func (m *manager) SetHardwarePrev(nodes []*types.HardwareNode) {
	if m.feeTree != nil {
		m.feeTree.SetHardwarePrev(nodes)
	}
}

func (m *manager) SetStoreCommitIntrinsic(gas uint64, calibratedEntries uint) {
	if m.feeTree != nil {
		m.feeTree.SetStoreCommitIntrinsic(gas, calibratedEntries)
	}
}

func (m *manager) ClearStoreCommitIntrinsic() {
	if m.feeTree != nil {
		m.feeTree.ClearStoreCommitIntrinsic()
	}
}

func (m *manager) StoreCommitRawLeaf() (rate, base, gasPerNew uint64, loaded bool) {
	if m.feeTree == nil {
		return 0, 0, 0, false
	}
	return m.feeTree.RawStoreCommitLeaf()
}

func (m *manager) gasHints() GasHints {
	var h GasHints
	if m.feeTree != nil {
		h = m.feeTree.hints()
	}
	h.TxGasMultiplier = m.txGasMultiplier
	return h
}

func (m *manager) BroadcastMessages(id string, msgs ...sdk.Msg) (*sdk.TxResponse, time.Time, error) {
	return m.broadcastMessagesAtAttempt(id, 0, msgs)
}

// broadcastMessagesAtAttempt is the single broadcast path used by all
// callers (single-msg, batch, first attempt, retry). attempt=0 sizes
// gasWanted from the per-msg-type estimate; subsequent attempts bump
// gasWanted to escape OOG loops. See estimateBatchGas in gas_estimate.go.
func (m *manager) broadcastMessagesAtAttempt(id string, attempt int, msgs []sdk.Msg) (resp *sdk.TxResponse, timestamp time.Time, err error) {
	return m.broadcastMessagesAtAttemptWithOpts(id, attempt, msgs, TxSendOptions{})
}

func (m *manager) broadcastMessagesAtAttemptWithOpts(id string, attempt int, msgs []sdk.Msg, opts TxSendOptions) (resp *sdk.TxResponse, timestamp time.Time, err error) {
	if len(msgs) == 0 {
		return nil, time.Time{}, nil
	}

	batchSize := 0
	if len(msgs) > 1 {
		batchSize = len(msgs)
	}
	_, op := observability.Chain.StartTxBroadcast(context.Background(), sdk.MsgTypeURL(msgs[0]), batchSize)
	defer func() {
		if resp != nil {
			observability.Chain.SetTxResult(op, resp.TxHash, resp.Code)
		}
		op.FinishErr(&err)
	}()

	factory, err := m.getFactory(id)
	if err != nil {
		return nil, time.Time{}, err
	}

	finalMsgs, err := m.wrapAuthzIfNeeded(msgs)
	if err != nil {
		return nil, time.Time{}, err
	}

	unsignedTx, err := factory.BuildUnsignedTx(finalMsgs...)
	if err != nil {
		return nil, time.Time{}, err
	}
	// gasWanted is sized from the inner messages, not the authz wrapper.
	gasWanted := estimateBatchGas(msgs, attempt, m.gasHints())
	price := m.minGasPriceNgonka
	if m.feeTree != nil {
		if p := m.feeTree.PriceForMsgs(msgs); p > price {
			price = p
		}
	}
	if attempt == 0 && isHardwareDiffOnly(msgs) {
		used, err := m.simulateMsgsGas(factory, finalMsgs, price)
		if err != nil {
			logging.Warn("HardwareDiff simulate failed; using static gas estimate",
				types.Messages, "tx_id", id, "error", err, "gasWanted", gasWanted)
		} else {
			gasWanted = gasWantedFromSimulate(gasWanted, used, m.txGasMultiplier)
			logging.Debug("HardwareDiff gas from simulate", types.Messages,
				"tx_id", id, "simulated", used, "gasWanted", gasWanted,
				"tx_gas_multiplier", m.txGasMultiplier)
		}
	}
	if isBlsDkgSimGas(msgs) {
		used, simErr := m.simulateMsgsGas(factory, finalMsgs, price)
		if simErr != nil || used == 0 {
			if simErr == nil {
				simErr = errors.New("BLS simulate returned zero gas")
			}
			logging.Error("BLS gas simulate failed", types.Messages,
				"tx_id", id, "error", simErr, "attempt", attempt)
			return nil, time.Time{}, fmt.Errorf("BLS gas simulate failed: %w", simErr)
		}
		gasWanted = gasWantedFromSimulate(0, used, m.txGasMultiplier)
		for i := 0; i < attempt; i++ {
			gasWanted = uint64(float64(gasWanted) * gasRetryMultiplier)
			if gasWanted > BatchGasLimit {
				gasWanted = BatchGasLimit
				break
			}
		}
		logging.Debug("BLS gas from simulate", types.Messages,
			"tx_id", id, "simulated", used, "gasWanted", gasWanted,
			"attempt", attempt, "tx_gas_multiplier", m.txGasMultiplier)
	}
	txBytes, timestamp, err := m.getSignedBytes(id, unsignedTx, factory, gasWanted, msgs, opts.TimeoutHeight)
	if err != nil {
		return nil, time.Time{}, err
	}

	resp, err = m.client.Context().BroadcastTxSync(txBytes)
	if err != nil {
		return nil, time.Time{}, err
	}
	if resp.Code != 0 {
		logging.Error("Broadcast failed", types.Messages, "code", resp.Code, "rawLog", resp.RawLog,
			"tx_id", id, "msgCount", len(msgs), "attempt", attempt, "gasWanted", gasWanted)
		logFeeRelatedHint(resp)
	} else {
		// Surface OOG-retry recoveries so we can spot when the static gas
		// table needs re-tuning. attempt > 0 means a previous broadcast
		// hit an OOG (or other retryable error) and we doubled gas.
		if attempt > 0 {
			logging.Warn("Broadcast succeeded after retry; static gas estimate may be too low",
				types.Messages, "tx_id", id, "msgCount", len(msgs), "attempt", attempt, "gasWanted", gasWanted)
		} else {
			logging.Debug("Broadcast successful", types.Messages, "tx_id", id, "msgCount", len(msgs))
		}
	}
	return resp, timestamp, nil
}

const (
	feeGrantHint = "Fee-grant from cold to warm key is missing or expired. Run " +
		"'inferenced tx inference grant-ml-ops-permissions <cold-key> <warm-address> --from <cold-key>' " +
		"to refresh the authz grants AND the feegrant allowance in one transaction."
	feeGrantSpentHint = "Fee-grant from cold to warm key cannot cover this fee (spend limit used up). Run " +
		"'inferenced tx inference grant-ml-ops-permissions <cold-key> <warm-address> --from <cold-key>' " +
		"to refresh the feegrant allowance."
	insufficientFeeHint = "Transaction fees are below an enabled fee-group price. Inspect " +
		"FeeParams.enabled_fee_groups, the matching groups[].min_gas_price, DAPI fee-tree refresh, " +
		"and the cold-to-warm feegrant balance/expiration. Global min_gas_price_ngonka stays 0 and " +
		"is not a DAPI config knob."
	insufficientFundsHint = "Fee-payer spendable is below gasWanted × min_gas_price. Fund the paying " +
		"account (cold key if authz/feegrant). CheckTx rejected this broadcast."
)

// logFeeRelatedHint inspects a failed tx broadcast and logs an actionable
// hint when the failure is fee-related.
func logFeeRelatedHint(resp *sdk.TxResponse) {
	for _, hint := range feeRelatedHints(resp) {
		logging.Error(hint, types.Messages, "code", resp.Code, "codespace", resp.Codespace, "rawLog", resp.RawLog)
	}
}

// feeHintsByCode maps the SDK's registered (codespace, code) errors to hints.
var feeHintsByCode = []struct {
	err interface {
		Codespace() string
		ABCICode() uint32
	}
	hint string
}{
	{feegrant.ErrFeeLimitExpired, feeGrantHint},
	{feegrant.ErrNoAllowance, feeGrantHint},
	{feegrant.ErrFeeLimitExceeded, feeGrantSpentHint},
	{sdkerrors.ErrInsufficientFee, insufficientFeeHint},
	{sdkerrors.ErrInsufficientFunds, insufficientFundsHint},
}

// feeRelatedHints matches on codespace and code; the rawLog text match is
// only a fallback for codes without a fee-specific error: a missing grant is
// sdk ErrNotFound on SDK 0.53 and an unregistered collections error on 0.55.
func feeRelatedHints(resp *sdk.TxResponse) []string {
	if resp == nil || resp.Code == 0 {
		return nil
	}
	for _, c := range feeHintsByCode {
		if resp.Codespace == c.err.Codespace() && resp.Code == c.err.ABCICode() {
			return []string{c.hint}
		}
	}
	return feeHintsFromText(resp.RawLog)
}

func feeHintsFromText(rawLog string) []string {
	if rawLog == "" {
		return nil
	}
	var hints []string
	if containsAny(rawLog, "fee-grant not found", "fee allowance", "feegrant: not found", "feegrant.v1beta1.Grant") {
		hints = append(hints, feeGrantHint)
	}
	if containsAny(rawLog, "fee limit exceeded") {
		hints = append(hints, feeGrantSpentHint)
	}
	if containsAny(rawLog, "insufficient fee", "insufficient fees") {
		hints = append(hints, insufficientFeeHint)
	}
	if containsAny(rawLog, "insufficient funds") {
		hints = append(hints, insufficientFundsHint)
	}
	return hints
}

func containsAny(s string, substrs ...string) bool {
	for _, sub := range substrs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func (m *manager) broadcastMessage(id string, rawTx sdk.Msg, opts ...TxSendOptions) (*sdk.TxResponse, time.Time, error) {
	return m.broadcastMessagesAtAttemptWithOpts(id, 0, []sdk.Msg{rawTx}, firstTxSendOptions(opts))
}

func (m *manager) unpackTx(bz []byte) (sdk.Msg, error) {
	var unpackedAny codectypes.Any
	if err := m.client.Context().Codec.UnmarshalJSON(bz, &unpackedAny); err != nil {
		return nil, err
	}

	var rawTx sdk.Msg
	if err := m.client.Context().Codec.UnpackAny(&unpackedAny, &rawTx); err != nil {
		return nil, err
	}
	return rawTx, nil
}

func (m *manager) unpackBatch(rawBatch [][]byte) ([]sdk.Msg, error) {
	msgs := make([]sdk.Msg, 0, len(rawBatch))
	for i, bz := range rawBatch {
		msg, err := m.unpackTx(bz)
		if err != nil {
			logging.Error("skipping invalid message in batch", types.Messages, "index", i, "error", err)
			continue
		}
		msgs = append(msgs, msg)
	}
	if len(msgs) == 0 {
		return nil, errors.New("all messages in batch failed to unpack")
	}
	return msgs, nil
}

func (m *manager) getFactory(id string) (*tx.Factory, error) {
	// Now that we don't need the sequence, we only need to create the factory if it doesn't exist
	if m.txFactory != nil {
		return m.txFactory, nil
	}
	address, err := m.apiAccount.SignerAddress()
	if err != nil {
		logging.Error("Failed to get account address", types.Messages, "tx_id", id, "error", err)
		return nil, err
	}
	accountNumber, _, err := m.accountRetriever.GetAccountNumberSequence(m.client.Context(), address)
	if err != nil {
		logging.Error("Failed to get account number and sequence", types.Messages, "tx_id", id, "error", err)
		return nil, err
	}
	factory := m.client.TxFactory.
		WithAccountNumber(accountNumber).
		WithGasAdjustment(10).
		WithGasPrices(fmt.Sprintf("%dngonka", m.minGasPriceNgonka)).
		WithGas(0).
		WithUnordered(true).
		WithKeybase(*m.GetKeyring())
	m.txFactory = &factory
	return m.txFactory, nil
}

func (m *manager) timeoutTimestamp() (time.Time, error) {
	if err := m.refreshBlockTimeForTimeout(); err != nil {
		return time.Time{}, err
	}
	blockTs := m.blockTimeTracker.latestBlockTime
	return getTimestamp(blockTs.UnixNano(), m.defaultTimeout), nil
}

// refreshBlockTimeForTimeout pulls LatestBlockTime from node Status before
// stamping an unordered timeout. Simulate does not go through the send
// path, so a quiet stretch (typical before mid-epoch CPoC) left the cache
// minutes old and ante rejected the dummy as already timed out.
func (m *manager) refreshBlockTimeForTimeout() error {
	if m.client == nil {
		return nil
	}
	_, err := m.updateChainHalt()
	if err != nil && m.blockTimeTracker.latestBlockTime.IsZero() {
		return err
	}
	return nil
}

// simFactory copies the send factory and stamps the unordered timeout the
// live tx already sets in getSignedBytes. Without it, CalculateGas builds
// unordered=true / timeout=0 and ante rejects the sim. gas is the DeductFee
// ceiling for this attempt (must be ≤ spendable/price).
func simFactory(factory tx.Factory, name string, price int64, timeout time.Time, feeGranter sdk.AccAddress, gas uint64) tx.Factory {
	sim := factory.
		WithSimulateAndExecute(true).
		WithFromName(name).
		WithGas(gas).
		WithGasPrices(fmt.Sprintf("%dngonka", price)).
		WithGasAdjustment(1).
		WithTimeoutTimestamp(timeout)
	if feeGranter != nil {
		sim = sim.WithFeeGranter(feeGranter)
	}
	return sim
}

func (m *manager) wrapAuthzIfNeeded(msgs []sdk.Msg) ([]sdk.Msg, error) {
	if m.apiAccount == nil || m.apiAccount.IsSignerTheMainAccount() {
		return msgs, nil
	}
	granteeAddress, err := m.apiAccount.SignerAddress()
	if err != nil {
		return nil, fmt.Errorf("failed to get signer address: %w", err)
	}
	execMsg := authztypes.NewMsgExec(granteeAddress, msgs)
	logging.Debug("Using authz MsgExec", types.Messages, "grantee", granteeAddress.String(), "msgCount", len(msgs))
	return []sdk.Msg{&execMsg}, nil
}

func (m *manager) SimulateMsgs(msgs []sdk.Msg) (uint64, error) {
	if len(msgs) == 0 {
		return 0, errors.New("no messages to simulate")
	}
	factory, err := m.getFactory("simulate")
	if err != nil {
		return 0, err
	}
	finalMsgs, err := m.wrapAuthzIfNeeded(msgs)
	if err != nil {
		return 0, err
	}
	price := m.minGasPriceNgonka
	if m.feeTree != nil {
		if p := m.feeTree.PriceForMsgs(msgs); p > price {
			price = p
		}
	}
	return m.simulateMsgsGas(factory, finalMsgs, price)
}

func (m *manager) simulateMsgsGas(factory *tx.Factory, msgs []sdk.Msg, price int64) (uint64, error) {
	if factory == nil {
		return 0, errors.New("tx factory is nil")
	}
	if price < 0 {
		price = 0
	}
	timeout, err := m.timeoutTimestamp()
	if err != nil {
		return 0, err
	}
	name := ""
	if m.apiAccount != nil && m.apiAccount.SignerAccount != nil {
		name = m.apiAccount.SignerAccount.Name
	}
	var feeGranter sdk.AccAddress
	if m.apiAccount != nil && m.apiAccount.SignerAccount != nil && !m.apiAccount.IsSignerTheMainAccount() {
		if cold, err := m.apiAccount.AccountAddress(); err == nil {
			feeGranter = cold
		}
	}

	// Size the sim DeductFee ceiling to what the fee payer can actually
	// pay. A failed sim does not skip the real send; callers fall back
	// to static gasWanted and still broadcast.
	var spendable math.Int
	if price > 0 {
		spendable, err = m.feePayerSpendable(m.ctx)
		if err != nil {
			return 0, err
		}
	}
	limit := maxAffordableGas(spendable, price)
	if price > 0 && limit == 0 {
		return 0, ErrSimulateInsufficientSpendable
	}

	sim := simFactory(*factory, name, price, timeout, feeGranter, limit)
	simRes, _, err := tx.CalculateGas(m.client.Context(), sim, msgs...)
	if err != nil {
		if isInsufficientFundsErr(err) {
			return 0, fmt.Errorf("%w: %v", ErrSimulateInsufficientSpendable, err)
		}
		return 0, err
	}
	if simRes == nil {
		return 0, errors.New("simulate returned no result")
	}
	return simRes.GasInfo.GasUsed, nil
}

func (m *manager) feePayerBech32() (string, error) {
	if m.apiAccount == nil {
		return m.address, nil
	}
	if m.apiAccount.SignerAccount != nil && !m.apiAccount.IsSignerTheMainAccount() {
		return m.apiAccount.AccountAddressBech32()
	}
	if m.apiAccount.SignerAccount != nil {
		return m.apiAccount.SignerAddressBech32()
	}
	return m.apiAccount.AccountAddressBech32()
}

func (m *manager) feePayerSpendable(ctx context.Context) (math.Int, error) {
	addr, err := m.feePayerBech32()
	if err != nil {
		return math.ZeroInt(), err
	}
	signer := addr
	if m.apiAccount != nil && m.apiAccount.SignerAccount != nil && !m.apiAccount.IsSignerTheMainAccount() {
		signer, err = m.apiAccount.SignerAddressBech32()
		if err != nil {
			return math.ZeroInt(), err
		}
	}
	return FeePayerSpendable(ctx, m.client.Context(), addr, signer, time.Now(), m.BankBalances)
}

func (m *manager) getSignedBytes(id string, unsignedTx client.TxBuilder, factory *tx.Factory, gasWanted uint64, msgs []sdk.Msg, timeoutHeight uint64) ([]byte, time.Time, error) {
	timestamp, err := m.timeoutTimestamp()
	if err != nil {
		return nil, time.Time{}, err
	}

	// Fee amount = gasWanted × gas price. gasWanted is sized per-batch by
	// estimateBatchGas (see gas_estimate.go) instead of a constant, so
	// routine txs aren't billed at the worst-case PoC commit ceiling.
	// HardwareDiff additionally simulates on attempt 0; a working sim is
	// padded by txGasMultiplier (default 1.5×) and is not raised
	// back to the static 550k floor.
	// The four BLS DKG messages are sized only from Simulate. A failed
	// simulation does not fall back to a static ceiling.
	// StoreCommit sizes from the once-per-stage dummy Simulate cached on
	// the fee tree (fallback: static formula).
	price := m.minGasPriceNgonka
	if m.feeTree != nil {
		if p := m.feeTree.PriceForMsgs(msgs); p > price {
			price = p
		}
	}
	applyGasAndFee(unsignedTx, gasWanted, price)

	// When the warm key signs on behalf of the cold account (authz mode),
	// set the cold account as the fee granter so fees are deducted from the
	// cold account's balance instead of the warm key (which is unfunded).
	// This requires the host to have set up a feegrant allowance from cold
	// to warm during onboarding.
	if !m.apiAccount.IsSignerTheMainAccount() {
		coldAddr, err := m.apiAccount.AccountAddress()
		if err == nil {
			unsignedTx.SetFeeGranter(coldAddr)
		}
	}

	unsignedTx.SetUnordered(true)
	unsignedTx.SetTimeoutTimestamp(timestamp)
	if timeoutHeight > 0 {
		unsignedTx.SetTimeoutHeight(timeoutHeight)
	}
	name := m.apiAccount.SignerAccount.Name
	logging.Debug("Signing transaction", types.Messages, "tx_id", id, "timeout", timestamp.String(), "timeoutHeight", timeoutHeight, "name", name)

	err = tx.Sign(m.ctx, *factory, name, unsignedTx, false)
	if err != nil {
		logging.Error("Failed to sign transaction", types.Messages, "tx_id", id, "error", err)
		return nil, time.Time{}, err
	}
	txBytes, err := m.client.Context().TxConfig.TxEncoder()(unsignedTx.GetTx())
	if err != nil {
		logging.Error("Failed to encode transaction", types.Messages, "tx_id", id, "error", err)
		return nil, time.Time{}, err
	}
	return txBytes, timestamp, nil
}

func (m *manager) getLatestBlockHeight() int64 {
	return m.getHeightFunc()
}

func (m *manager) isNodeBehind(syncInfo ctypes.SyncInfo) bool {
	if syncInfo.CatchingUp {
		logging.Warn("node is catching up", types.Messages,
			"height", syncInfo.LatestBlockHeight)
		return true
	}

	drift := time.Since(syncInfo.LatestBlockTime)
	if drift > maxBlockTimeDrift {
		logging.Warn("node block time is stale", types.Messages,
			"latestBlockTime", syncInfo.LatestBlockTime,
			"drift", drift)
		return true
	}

	return false
}

func (m *manager) updateChainHalt() (bool, error) {
	m.blockTimeTracker.mtx.Lock()
	now := time.Now()
	if now.Sub(m.blockTimeTracker.lastUpdatedAt) < time.Second*3 {
		result := m.blockTimeTracker.pauseSending
		m.blockTimeTracker.mtx.Unlock()
		return result, nil
	}
	m.blockTimeTracker.mtx.Unlock()

	status, err := m.client.Status(m.ctx)
	if err != nil {
		logging.Error("error getting blockchain status", types.Messages, "err", err)
		return false, err
	}

	m.blockTimeTracker.mtx.Lock()
	defer m.blockTimeTracker.mtx.Unlock()

	// Priority 1: Chain halt detection (chain stopped producing blocks)
	if status.SyncInfo.LatestBlockTime.Equal(m.blockTimeTracker.latestBlockTime) &&
		!m.blockTimeTracker.lastUpdatedAt.IsZero() && now.Sub(m.blockTimeTracker.lastUpdatedAt) > m.blockTimeTracker.maxBlockTimeout {
		m.blockTimeTracker.pauseSending = true
		m.blockTimeTracker.lastUpdatedAt = now
		return true, nil
	}

	// Priority 2: Node behind (catching up or stale block time)
	if m.isNodeBehind(status.SyncInfo) {
		m.blockTimeTracker.latestBlockTime = status.SyncInfo.LatestBlockTime
		m.blockTimeTracker.pauseSending = true
		m.blockTimeTracker.lastUpdatedAt = now
		return true, nil
	}

	// Recovery: passed both checks, safe to send
	m.blockTimeTracker.pauseSending = false

	// Update block time for halt detection
	if status.SyncInfo.LatestBlockTime.After(m.blockTimeTracker.latestBlockTime) {
		m.blockTimeTracker.latestBlockTime = status.SyncInfo.LatestBlockTime
	}

	m.blockTimeTracker.lastUpdatedAt = now
	return m.blockTimeTracker.pauseSending, nil
}
