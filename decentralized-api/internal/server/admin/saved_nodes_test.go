package admin

import (
	"bytes"
	"context"
	"decentralized-api/apiconfig"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	registeredModel   = "test-model"
	unregisteredModel = "unregistered-model"
	savedHeight       = int64(4321)
)

func openSavedConfig(t *testing.T, dir string) *apiconfig.ConfigManager {
	t.Helper()
	t.Setenv("NODE_CONFIG_PATH", "")
	configPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("nodes: []"), 0o644))
	configManager, err := apiconfig.LoadConfigManagerWithPaths(configPath, filepath.Join(dir, "config.db"), "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = configManager.SqlDb().GetDb().Close() })
	return configManager
}

func startServer(t *testing.T, dir string, registeredModelIDs ...string) (*Server, *apiconfig.ConfigManager) {
	t.Helper()
	configManager := openSavedConfig(t, dir)
	server, _ := newTestServerWithConfig(configManager, registeredModelIDs...)
	for _, node := range configManager.GetNodes() {
		<-server.nodeBroker.LoadNodeToBroker(&node)
	}
	return server, configManager
}

func startServerWithSavedNodes(t *testing.T, dir string, nodes ...apiconfig.InferenceNodeConfig) (*Server, *apiconfig.ConfigManager) {
	t.Helper()
	previousRun := openSavedConfig(t, dir)
	require.NoError(t, previousRun.SetNodes(nodes))
	require.NoError(t, previousRun.FlushNow(context.Background()))
	return startServer(t, dir, registeredModel)
}

func savedNode(id string, inferencePort int, models ...string) apiconfig.InferenceNodeConfig {
	node := apiconfig.InferenceNodeConfig{
		Id:            id,
		Host:          "localhost",
		InferencePort: inferencePort,
		PoCPort:       inferencePort + 1,
		MaxConcurrent: 3,
		Models:        map[string]apiconfig.ModelConfig{},
	}
	for _, model := range models {
		node.Models[model] = apiconfig.ModelConfig{Args: []string{"--max-model-len", "1000"}}
	}
	return node
}

func sendNodeRequest(t *testing.T, server *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	request := httptest.NewRequest(method, path, bytes.NewReader(encoded))
	request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recorder := httptest.NewRecorder()
	server.e.ServeHTTP(recorder, request)
	return recorder
}

func requireSavedNodes(t *testing.T, dir string, expected ...apiconfig.InferenceNodeConfig) {
	t.Helper()
	require.Equal(t, expected, openSavedConfig(t, dir).GetNodes())
}

// Test flow:
// 1. Save three nodes: every model registered, one of two registered, none registered.
// 2. Start a broker from the saved config and assert it runs the first two with the registered model only.
// 3. Flush, reopen the config and assert all three nodes are saved as they were.
func TestSavedNodesSurviveLoadWithUnregisteredModel(t *testing.T) {
	dir := t.TempDir()
	saved := []apiconfig.InferenceNodeConfig{
		savedNode("node-1", 8080, registeredModel),
		savedNode("node-2", 8090, registeredModel, unregisteredModel),
		savedNode("node-3", 8100, unregisteredModel),
	}
	server, configManager := startServerWithSavedNodes(t, dir, saved...)

	running, err := server.nodeBroker.GetNodes()
	require.NoError(t, err)
	require.Len(t, running, 2)
	for _, node := range running {
		require.Len(t, node.Node.Models, 1)
		require.Contains(t, node.Node.Models, registeredModel)
	}

	require.NoError(t, configManager.FlushNow(context.Background()))
	requireSavedNodes(t, dir, saved...)
}

// Test flow:
// 1. Start a server whose saved node was skipped because its model is not registered, and flush.
// 2. Start a second server from the same config after the model was registered.
// 3. Assert the node runs with the saved model and arguments.
func TestSkippedNodeRunsAfterItsModelIsRegistered(t *testing.T) {
	dir := t.TempDir()
	node := savedNode("node-1", 8080, unregisteredModel)
	_, configManager := startServerWithSavedNodes(t, dir, node)
	require.NoError(t, configManager.FlushNow(context.Background()))

	server, _ := startServer(t, dir, registeredModel, unregisteredModel)
	running, err := server.nodeBroker.GetNodes()
	require.NoError(t, err)
	require.Len(t, running, 1)
	require.Equal(t, node.Models[unregisteredModel].Args, running[0].Node.Models[unregisteredModel].Args)
}

// Test flow:
// 1. Start a server whose saved node was skipped, because its model is not registered or its models are empty.
// 2. Post a node with a registered model under the same id, or under a new id on the same endpoint, and assert 200.
// 3. Save a new height, reopen the config and assert it has the height and only the posted node.
func TestAddingSkippedNodeAgainReplacesSavedEntry(t *testing.T) {
	for name, test := range map[string]struct {
		skipped  apiconfig.InferenceNodeConfig
		postedID string
	}{
		"same id":                  {savedNode("node-1", 8080, unregisteredModel), "node-1"},
		"same id, no saved models": {savedNode("node-1", 8080), "node-1"},
		"new id, same endpoint":    {savedNode("node-1", 8080, unregisteredModel), "node-2"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			server, configManager := startServerWithSavedNodes(t, dir, test.skipped)

			posted := savedNode(test.postedID, 8080, registeredModel)
			response := sendNodeRequest(t, server, http.MethodPost, "/admin/v1/nodes", posted)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())

			require.NoError(t, configManager.SetHeight(savedHeight))
			require.NoError(t, configManager.FlushNow(context.Background()))
			requireSavedNodes(t, dir, posted)
			require.Equal(t, savedHeight, openSavedConfig(t, dir).GetHeight())
		})
	}
}

// Test flow:
// 1. Start a server with one skipped node and one running node.
// 2. Update, delete or add another node and assert 200.
// 3. Reopen the config and assert it has that change and the skipped node as it was.
func TestChangingAnotherNodeKeepsSkippedNode(t *testing.T) {
	skipped := savedNode("node-1", 8080, unregisteredModel)
	running := savedNode("node-2", 8090, registeredModel)
	updated := savedNode("node-2", 8095, registeredModel)
	added := savedNode("node-3", 8100, registeredModel)
	for name, test := range map[string]struct {
		method   string
		path     string
		body     any
		expected []apiconfig.InferenceNodeConfig
	}{
		"update": {http.MethodPut, "/admin/v1/nodes/node-2", updated, []apiconfig.InferenceNodeConfig{skipped, updated}},
		"delete": {http.MethodDelete, "/admin/v1/nodes/node-2", nil, []apiconfig.InferenceNodeConfig{skipped}},
		"add":    {http.MethodPost, "/admin/v1/nodes", added, []apiconfig.InferenceNodeConfig{skipped, running, added}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			server, _ := startServerWithSavedNodes(t, dir, skipped, running)

			response := sendNodeRequest(t, server, test.method, test.path, test.body)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			requireSavedNodes(t, dir, test.expected...)
		})
	}
}

// Test flow:
// 1. Start a server with one skipped node and one running node.
// 2. Delete an unknown node and assert the saved config keeps both nodes.
// 3. Delete the skipped node and assert the saved config keeps only the running one.
func TestDeletingSkippedNodeRemovesSavedEntry(t *testing.T) {
	dir := t.TempDir()
	skipped := savedNode("node-1", 8080, unregisteredModel)
	running := savedNode("node-2", 8090, registeredModel)
	server, _ := startServerWithSavedNodes(t, dir, skipped, running)

	response := sendNodeRequest(t, server, http.MethodDelete, "/admin/v1/nodes/unknown", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	requireSavedNodes(t, dir, skipped, running)

	response = sendNodeRequest(t, server, http.MethodDelete, "/admin/v1/nodes/node-1", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	requireSavedNodes(t, dir, running)
}

// Test flow:
// 1. Post a new node with one registered and one unregistered model.
// 2. Assert the response and the saved config have the registered model only.
func TestPostedNodeIsSavedWithRegisteredModelsOnly(t *testing.T) {
	dir := t.TempDir()
	server, _ := startServerWithSavedNodes(t, dir)

	response := sendNodeRequest(t, server, http.MethodPost, "/admin/v1/nodes", savedNode("node-1", 8080, registeredModel, unregisteredModel))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	expected := savedNode("node-1", 8080, registeredModel)
	var created apiconfig.InferenceNodeConfig
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &created))
	require.Equal(t, expected, created)
	requireSavedNodes(t, dir, expected)
}

func maxConcurrents(nodes []apiconfig.InferenceNodeConfig) []int {
	values := make([]int, 0, len(nodes))
	for _, node := range nodes {
		values = append(values, node.MaxConcurrent)
	}
	return values
}

// Test flow:
// 1. On two processors, so that requests interrupt each other, send eight requests for one node at once: updates, or deletes and adds, each with its own MaxConcurrent.
// 2. Assert the saved config and the database have the version the broker runs, or no node when it runs none.
// 3. Repeat 100 times.
func TestConcurrentRequestsSaveTheRunningNode(t *testing.T) {
	const processorCount, roundCount, requestCount = 2, 100, 8
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(processorCount))
	update := func(t *testing.T, server *Server, node apiconfig.InferenceNodeConfig) {
		assert.Equal(t, http.StatusOK, sendNodeRequest(t, server, http.MethodPut, "/admin/v1/nodes/node-1", node).Code)
	}
	add := func(t *testing.T, server *Server, node apiconfig.InferenceNodeConfig) {
		sendNodeRequest(t, server, http.MethodPost, "/admin/v1/nodes/batch", []apiconfig.InferenceNodeConfig{node})
	}
	remove := func(t *testing.T, server *Server, _ apiconfig.InferenceNodeConfig) {
		sendNodeRequest(t, server, http.MethodDelete, "/admin/v1/nodes/node-1", nil)
	}
	for name, requests := range map[string][]func(*testing.T, *Server, apiconfig.InferenceNodeConfig){
		"updates":          {update},
		"deletes and adds": {remove, add},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			server, configManager := startServerWithSavedNodes(t, dir, savedNode("node-1", 8080, registeredModel))
			database := openSavedConfig(t, dir).SqlDb().GetDb()
			for range roundCount {
				var sent sync.WaitGroup
				for i := range requestCount {
					node := savedNode("node-1", 8080, registeredModel)
					node.MaxConcurrent = i + 1
					sent.Go(func() { requests[i%len(requests)](t, server, node) })
				}
				sent.Wait()
				running, err := server.nodeBroker.GetNodes()
				require.NoError(t, err)
				expected := make([]int, 0, len(running))
				for _, node := range running {
					expected = append(expected, node.Node.MaxConcurrent)
				}
				stored, err := apiconfig.ReadNodes(context.Background(), database)
				require.NoError(t, err)
				require.Equal(t, expected, maxConcurrents(configManager.GetNodes()))
				require.Equal(t, expected, maxConcurrents(stored))
			}
		})
	}
}
