package apiconfig_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"decentralized-api/apiconfig"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openNodesConfig(t *testing.T) *apiconfig.ConfigManager {
	t.Helper()
	t.Setenv("NODE_CONFIG_PATH", "")
	dir := t.TempDir()
	configPath := writeTempFile(t, dir, "config.yaml", "nodes: []")
	configManager, err := apiconfig.LoadConfigManagerWithPaths(configPath, filepath.Join(dir, "config.db"), "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = configManager.SqlDb().GetDb().Close() })
	return configManager
}

func nodeAt(id, host string, inferencePort, pocPort int) apiconfig.InferenceNodeConfig {
	return apiconfig.InferenceNodeConfig{Id: id, Host: host, InferencePort: inferencePort, PoCPort: pocPort}
}

func nodeIDs(nodes []apiconfig.InferenceNodeConfig) []string {
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.Id)
	}
	return ids
}

// Test flow:
// 1. Save node-1 and node-2, then upsert a node that shares an id, one port or nothing with them.
// 2. Assert the saved ids: entries with the same id or endpoint are replaced, the others stay.
func TestUpsertNodeReplacesSameIDOrEndpoint(t *testing.T) {
	for name, test := range map[string]struct {
		node     apiconfig.InferenceNodeConfig
		expected []string
	}{
		"same id, new endpoint":      {nodeAt("node-1", "host-c", 1, 2), []string{"node-2", "node-1"}},
		"same inference port":        {nodeAt("node-3", "host-a", 8080, 2), []string{"node-2", "node-3"}},
		"same PoC port":              {nodeAt("node-3", "host-a", 1, 5000), []string{"node-2", "node-3"}},
		"same ports on another host": {nodeAt("node-3", "host-c", 8080, 5000), []string{"node-1", "node-2", "node-3"}},
		"id of one, endpoint of two": {nodeAt("node-1", "host-b", 8080, 5000), []string{"node-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			configManager := &apiconfig.ConfigManager{}
			require.NoError(t, configManager.SetNodes([]apiconfig.InferenceNodeConfig{
				nodeAt("node-1", "host-a", 8080, 5000),
				nodeAt("node-2", "host-b", 8080, 5000),
			}))
			configManager.UpsertNode(test.node)
			require.Equal(t, test.expected, nodeIDs(configManager.GetNodes()))
		})
	}
}

// Test flow:
// 1. Save two nodes, set the hardware of one and assert only that node changed.
// 2. Set the hardware of an unknown node and assert an error and the same saved list.
func TestSetNodeHardwareChangesOneSavedNode(t *testing.T) {
	configManager := &apiconfig.ConfigManager{}
	hardware := []apiconfig.Hardware{{Type: "NVIDIA RTX 3090 | 24GB", Count: 2}}
	first, second := nodeAt("node-1", "host-a", 8080, 5000), nodeAt("node-2", "host-b", 8080, 5000)
	require.NoError(t, configManager.SetNodes([]apiconfig.InferenceNodeConfig{first, second}))

	require.NoError(t, configManager.SetNodeHardware("node-2", hardware))
	second.Hardware = hardware
	expected := []apiconfig.InferenceNodeConfig{first, second}
	require.Equal(t, expected, configManager.GetNodes())

	require.ErrorContains(t, configManager.SetNodeHardware("unknown", hardware), "unknown")
	require.Equal(t, expected, configManager.GetNodes())
}

// Test flow:
// 1. From eight goroutines save a hundred nodes each, set the hardware of every node and delete every second one.
// 2. Assert exactly the nodes that were not deleted are saved, each with its hardware.
func TestConcurrentNodeChangesAreAllSaved(t *testing.T) {
	const goroutineCount, nodesPerGoroutine = 8, 100
	configManager := &apiconfig.ConfigManager{}
	hardware := []apiconfig.Hardware{{Type: "NVIDIA RTX 3090 | 24GB", Count: 2}}
	var changes sync.WaitGroup
	expectedIDs := []string{}
	for goroutine := range goroutineCount {
		for i := 1; i < nodesPerGoroutine; i += 2 {
			expectedIDs = append(expectedIDs, fmt.Sprintf("node-%d-%d", goroutine, i))
		}
		changes.Go(func() {
			for i := range nodesPerGoroutine {
				id := fmt.Sprintf("node-%d-%d", goroutine, i)
				configManager.UpsertNode(nodeAt(id, id, 8080, 5000))
				assert.NoError(t, configManager.SetNodeHardware(id, hardware))
				if i%2 == 0 {
					configManager.DeleteNode(id)
				}
			}
		})
	}
	changes.Wait()
	savedNodes := configManager.GetNodes()
	require.ElementsMatch(t, expectedIDs, nodeIDs(savedNodes))
	for _, node := range savedNodes {
		require.Equal(t, hardware, node.Hardware, "hardware of %s", node.Id)
	}
}

// Test flow:
// 1. Start auto flush with a saved list the database rejects, two entries with one id, and let one interval pass.
// 2. Assert the log has one error that names the constraint.
// 3. Repair the list and the height, let another interval pass and assert the database has the height and no new error was logged.
func TestAutoFlushLogsErrorAndKeepsRunning(t *testing.T) {
	const flushInterval = time.Minute
	const savedHeight = int64(4321)
	configManager := openNodesConfig(t)
	var output bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelError})))
	defer slog.SetDefault(previousLogger)

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		require.NoError(t, configManager.SetNodes([]apiconfig.InferenceNodeConfig{
			nodeAt("node-1", "host-a", 8080, 5000),
			nodeAt("node-1", "host-b", 8080, 5000),
		}))
		configManager.StartAutoFlush(ctx, flushInterval)
		time.Sleep(flushInterval)
		synctest.Wait()
		require.Equal(t, 1, strings.Count(output.String(), "Failed to flush dynamic config to DB"), output.String())
		require.Contains(t, output.String(), "UNIQUE constraint failed")

		require.NoError(t, configManager.SetNodes(nil))
		require.NoError(t, configManager.SetHeight(savedHeight))
		time.Sleep(flushInterval)
		synctest.Wait()
		height, isSaved, err := apiconfig.KVGetInt64(ctx, configManager.SqlDb().GetDb(), "current_height")
		require.NoError(t, err)
		require.True(t, isSaved)
		require.Equal(t, savedHeight, height)
		require.Equal(t, 1, strings.Count(output.String(), "Failed to flush dynamic config to DB"), output.String())
	})
}
