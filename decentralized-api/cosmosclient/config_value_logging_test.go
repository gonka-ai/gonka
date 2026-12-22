package cosmosclient

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"decentralized-api/apiconfig"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Load a config that holds a keyring password, a private worker key and a seed.
// 2. Capture the log and call the connect function with zero attempts, so it logs and never dials.
// 3. The connect line is written with the height and without any of the three values.
func TestConnectDoesNotLogConfigValues(t *testing.T) {
	t.Setenv("KEYRING_PASSWORD", "test-keyring-password")
	directory := t.TempDir()
	configPath := filepath.Join(directory, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("ml_node_key_config:\n  worker_private: test-worker-private\n"), 0o600))
	manager, err := apiconfig.LoadConfigManagerWithPaths(configPath, filepath.Join(directory, "test.db"), "")
	require.NoError(t, err)
	require.NoError(t, manager.SetCurrentSeed(apiconfig.SeedInfo{Seed: 5555555555555555555, EpochIndex: 7005}))
	require.Equal(t, "test-keyring-password", manager.GetChainNodeConfig().KeyringPassword)
	require.Equal(t, "test-worker-private", manager.GetConfig().MLNodeKeyConfig.WorkerPrivateKey)

	logs := captureLogs(t)
	_, err = NewInferenceCosmosClientWithRetry(context.Background(), "gonka", 0, 0, manager)
	require.Error(t, err)

	output := logs.String()
	require.Contains(t, output, "Connecting to cosmos sdk node")
	require.Contains(t, output, "height=")
	for _, value := range []string{"test-keyring-password", "test-worker-private", "5555555555555555555"} {
		if strings.Contains(output, value) {
			t.Errorf("the connect line logs %q", value)
		}
	}
}

// captureLogs sends slog output to a buffer until the test ends. slog.SetDefault also redirects the standard log package, so that is restored as well.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	return &logs
}
