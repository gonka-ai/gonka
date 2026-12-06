package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInitCometBFTConfigMempoolMaxTxBytes(t *testing.T) {
	cfg := initCometBFTConfig()
	require.Equal(t, 1<<20, cfg.Mempool.MaxTxBytes)
	require.NoError(t, cfg.Mempool.ValidateBasic())
}
