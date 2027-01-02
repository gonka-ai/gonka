package modelmanager

import (
	"context"
	"decentralized-api/apiconfig"
	"decentralized-api/mlnodeclient"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// heldGPUClient reports each GPU request on requested and answers it once release is closed, like a slow ML node.
type heldGPUClient struct {
	*mlnodeclient.MockClient
	requested chan struct{}
	release   chan struct{}
}

func (c *heldGPUClient) GetGPUDevices(ctx context.Context) (*mlnodeclient.GPUDevicesResponse, error) {
	c.requested <- struct{}{}
	<-c.release
	return c.MockClient.GetGPUDevices(ctx)
}

// Test flow:
// 1. Save two nodes and start a GPU refresh whose first request is held.
// 2. Add, delete or update a node in the saved config, then release the request and wait for the refresh to end.
// 3. Assert the saved config has that change, and the first node has the fetched hardware.
func TestGPURefreshKeepsConcurrentNodeChanges(t *testing.T) {
	savedNode := func(id string, pocPort int) apiconfig.InferenceNodeConfig {
		return apiconfig.InferenceNodeConfig{Id: id, Host: "localhost", InferencePort: pocPort + 1000, PoCPort: pocPort}
	}
	for name, test := range map[string]struct {
		change           func(*apiconfig.ConfigManager)
		expectedPoCPorts map[string]int
	}{
		"add": {
			func(configManager *apiconfig.ConfigManager) { configManager.UpsertNode(savedNode("node-3", 5003)) },
			map[string]int{"node-1": 5001, "node-2": 5002, "node-3": 5003},
		},
		"delete": {
			func(configManager *apiconfig.ConfigManager) { configManager.DeleteNode("node-2") },
			map[string]int{"node-1": 5001},
		},
		"update": {
			func(configManager *apiconfig.ConfigManager) { configManager.UpsertNode(savedNode("node-2", 5009)) },
			map[string]int{"node-1": 5001, "node-2": 5009},
		},
	} {
		t.Run(name, func(t *testing.T) {
			savedNodes := []apiconfig.InferenceNodeConfig{savedNode("node-1", 5001), savedNode("node-2", 5002)}
			configManager := &apiconfig.ConfigManager{}
			require.NoError(t, configManager.SetNodes(savedNodes))
			totalMemoryMB := 24576
			client := &heldGPUClient{
				MockClient: &mlnodeclient.MockClient{GPUDevices: []mlnodeclient.GPUDevice{{Name: "NVIDIA RTX 3090", TotalMemoryMB: &totalMemoryMB, IsAvailable: true}}},
				requested:  make(chan struct{}, len(savedNodes)),
				release:    make(chan struct{}),
			}
			manager := NewMLNodeBackgroundManager(configManager, nil, &mockBroker{}, &mockClientFactory{client: client}, time.Minute)

			refreshed := make(chan struct{})
			go func() {
				defer close(refreshed)
				manager.checkAndUpdateGPUs(context.Background())
			}()
			<-client.requested
			test.change(configManager)
			close(client.release)
			<-refreshed

			pocPorts := map[string]int{}
			for _, node := range configManager.GetNodes() {
				pocPorts[node.Id] = node.PoCPort
				if node.Id == "node-1" {
					require.Equal(t, []apiconfig.Hardware{{Type: "NVIDIA RTX 3090 | 24GB", Count: 1}}, node.Hardware)
				}
			}
			require.Equal(t, test.expectedPoCPorts, pocPorts)
		})
	}
}
