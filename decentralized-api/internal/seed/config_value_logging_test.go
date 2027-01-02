package seed

import (
	"bytes"
	"log"
	"log/slog"
	"testing"

	"decentralized-api/apiconfig"
	"decentralized-api/cosmosclient"

	"github.com/productscience/inference/api/inference/inference"
	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Store a previous seed for the epoch being claimed.
// 2. Capture the log and request the money for that epoch.
// 3. The claim carries the real seed, and the log line names the epoch without the seed.
func TestRequestMoneyDoesNotLogSeed(t *testing.T) {
	manager := &apiconfig.ConfigManager{}
	require.NoError(t, manager.SetPreviousSeed(apiconfig.SeedInfo{Seed: 6666666666666666666, EpochIndex: 7006, Signature: "test-signature"}))
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("ClaimRewards", &inference.MsgClaimRewards{Seed: 6666666666666666666, EpochIndex: 7006}).Return(nil)

	logs := captureLogs(t)
	NewRandomSeedManager(recorder, manager).RequestMoney(7006)

	recorder.AssertExpectations(t)
	require.Contains(t, logs.String(), "sending ClaimRewards transaction")
	require.NotContains(t, logs.String(), "6666666666666666666")
	require.Contains(t, logs.String(), "epochIndex=7006")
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
