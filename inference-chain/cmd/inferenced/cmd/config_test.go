package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInitCometBFTConfig_SubscriptionRoom(t *testing.T) {
	cfg := initCometBFTConfig()
	if cfg.RPC.MaxSubscriptionsPerClient != 10 {
		t.Fatalf("max_subscriptions_per_client = %d, want 10", cfg.RPC.MaxSubscriptionsPerClient)
	}
}

func TestInitCometBFTConfigMempoolMaxTxBytes(t *testing.T) {
	cfg := initCometBFTConfig()
	require.Equal(t, 1<<20, cfg.Mempool.MaxTxBytes)
	require.NoError(t, cfg.Mempool.ValidateBasic())
}
