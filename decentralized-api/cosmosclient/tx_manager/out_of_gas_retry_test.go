package tx_manager

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"decentralized-api/internal/nats/server"

	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/ignite/cli/v28/ignite/pkg/cosmosclient/mocks"
	"github.com/nats-io/nats.go"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Only an out-of-gas failure may raise gasWanted on the next broadcast.
func TestRetry_RaisesGasOnlyAfterOutOfGas(t *testing.T) {
	failures := []struct {
		name  string
		resp  *ctypes.ResultBroadcastTx
		err   error
		added int
	}{
		{name: "out of gas", resp: &ctypes.ResultBroadcastTx{Code: 11, Codespace: "sdk", Log: "out of gas in location: ReadFlat"}, added: 1},
		{name: "mempool full", resp: &ctypes.ResultBroadcastTx{Code: 20, Codespace: "sdk", Log: "mempool is full"}},
		{name: "connection error", err: errors.New("post failed: connection refused")},
	}

	setup := func(t *testing.T, resp *ctypes.ResultBroadcastTx, err error) (*manager, sdk.Msg, *nats.Subscription, *uint64) {
		_, js, _ := startTestNatsServerForTxManager(t)
		rpc := mocks.NewRPCClient(t)
		m := newSigningManagerWithRPC(t, rpc, false)
		m.natsJetStream = js
		m.getHeightFunc = func() int64 { return 1 }

		var gas uint64
		rpc.EXPECT().BroadcastTxSync(mock.Anything, mock.Anything).
			Run(func(_ context.Context, tx cmttypes.Tx) {
				decoded, decodeErr := m.client.Context().TxConfig.TxDecoder()(tx)
				require.NoError(t, decodeErr)
				gas = decoded.(sdk.FeeTx).GetGas()
			}).Return(resp, err).Once()

		signer, addrErr := m.apiAccount.SignerAddress()
		require.NoError(t, addrErr)
		sub, subErr := js.SubscribeSync(server.TxsToSendStream)
		require.NoError(t, subErr)
		return m, &types.MsgClaimRewards{Creator: signer.String(), Seed: 1, EpochIndex: 7}, sub, &gas
	}
	next := func(t *testing.T, sub *nats.Subscription) txToSend {
		msg, err := sub.NextMsg(5 * time.Second)
		require.NoError(t, err)
		var tx txToSend
		require.NoError(t, json.Unmarshal(msg.Data, &tx))
		return tx
	}

	for _, f := range failures {
		t.Run("first send/"+f.name, func(t *testing.T) {
			m, msg, sub, gas := setup(t, f.resp, f.err)

			_, err := m.SendTransactionAsyncWithRetry(msg)
			require.ErrorIs(t, err, ErrTxQueuedForRetry)

			queued := next(t, sub)
			require.Equal(t, 1, queued.TxInfo.Attempts)
			require.Equal(t, f.added, queued.TxInfo.OutOfGasRetries)
			require.Equal(t, estimateBatchGas([]sdk.Msg{msg}, 0, m.gasHints()), *gas)
		})

		t.Run("first batch send/"+f.name, func(t *testing.T) {
			m, msg, sub, _ := setup(t, f.resp, f.err)

			require.ErrorIs(t, m.SendBatchAsyncWithRetry([]sdk.Msg{msg, msg}), ErrTxQueuedForRetry)
			require.Equal(t, f.added, next(t, sub).TxInfo.OutOfGasRetries)
		})

		t.Run("queued retry/"+f.name, func(t *testing.T) {
			m, msg, sub, gas := setup(t, f.resp, f.err)

			// Five attempts so far, one of them out of gas.
			require.NoError(t, m.putOnRetry("tx", "", time.Time{}, msg, 5, 1, false, TxSendOptions{}))
			next(t, sub)
			require.NoError(t, m.sendTxs())

			requeued := next(t, sub)
			require.Equal(t, 6, requeued.TxInfo.Attempts)
			require.Equal(t, 1+f.added, requeued.TxInfo.OutOfGasRetries)
			require.Equal(t, 2*estimateBatchGas([]sdk.Msg{msg}, 0, m.gasHints()), *gas)
		})
	}
}
