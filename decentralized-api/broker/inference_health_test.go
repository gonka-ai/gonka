package broker

import (
	"decentralized-api/apiconfig"
	"decentralized-api/mlnodeclient"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func newHealthCheckedNode(t *testing.T, status types.HardwareNodeStatus) (*Broker, *NodeWithState, *mlnodeclient.MockClient) {
	t.Helper()
	node := &NodeWithState{
		Node:  Node{Id: "node-1", Host: "mlnode", InferencePort: 5000, PoCPort: 8080},
		State: NodeState{CurrentStatus: status, StatusTimestamp: time.Unix(0, 0), RegistrationSeq: 1},
	}
	b := &Broker{nodes: map[string]*NodeWithState{node.Node.Id: node}, mlNodeClientFactory: mlnodeclient.NewMockClientFactory(), configManager: &apiconfig.ConfigManager{}}
	client := b.NewNodeClient(&node.Node).(*mlnodeclient.MockClient)
	client.CurrentState = mlnodeclient.MlNodeState_INFERENCE
	return b, node, client
}

func scanStatus(t *testing.T, b *Broker) {
	t.Helper()
	getNodes := NewGetNodesCommand()
	getNodes.Execute(b)
	for _, nodeResp := range <-getNodes.Response {
		result, err := b.queryNodeStatus(nodeResp.Node, nodeResp.State)
		require.NoError(t, err)
		if update, changed := statusUpdateFor(nodeResp, result, time.Now()); changed {
			NewSetNodesActualStatusCommand([]StatusUpdate{update}).Execute(b)
		}
	}
}

// Test flow:
// 1. Serve a node whose inference health request fails.
// 2. Scan it until one failure short of the limit, waiting the failure spacing after each scan.
// 3. Check it stays in INFERENCE and keeps its status timestamp, so the next scan is not postponed.
// 4. Scan once more and check it is FAILED.
func TestServingNodeFailsOnlyAfterConsecutiveHealthFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, node, client := newHealthCheckedNode(t, types.HardwareNodeStatus_INFERENCE)
		client.InferenceHealthError = errors.New("context deadline exceeded")

		for failure := 1; failure < inferenceHealthFailureLimit; failure++ {
			scanStatus(t, b)
			require.Equal(t, types.HardwareNodeStatus_INFERENCE, node.State.CurrentStatus)
			require.Equal(t, time.Unix(0, 0), node.State.StatusTimestamp)
			time.Sleep(inferenceHealthFailureSpacing)
		}
		scanStatus(t, b)

		require.Equal(t, types.HardwareNodeStatus_FAILED, node.State.CurrentStatus)
	})
}

// Test flow:
// 1. Serve a node that reports poc_validation_inference, then drop the flag together with its first failed health check.
// 2. Check the new flag is stored while the node stays in INFERENCE and keeps its status timestamp.
// 3. Let the failure spacing pass between further scans and check the node is FAILED at the limit.
func TestDroppedPocValidationInferenceDoesNotPostponeHealthChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, node, client := newHealthCheckedNode(t, types.HardwareNodeStatus_INFERENCE)
		node.State.PoCValidationInference = true
		client.PoCValidationInference = false
		client.InferenceIsHealthy = false

		scanStatus(t, b)

		require.False(t, node.State.PoCValidationInference)
		require.Equal(t, types.HardwareNodeStatus_INFERENCE, node.State.CurrentStatus)
		require.Equal(t, time.Unix(0, 0), node.State.StatusTimestamp)

		for failure := 2; failure <= inferenceHealthFailureLimit; failure++ {
			time.Sleep(inferenceHealthFailureSpacing)
			scanStatus(t, b)
		}
		require.Equal(t, types.HardwareNodeStatus_FAILED, node.State.CurrentStatus)
	})
}

// Test flow:
// 1. Fail the health check of a serving node more times than the limit without any time passing between the scans.
// 2. Check the node stays in INFERENCE.
// 3. Let the failure spacing pass between further scans and check the node is FAILED only at the limit.
func TestBurstOfStatusScansCountsOneHealthFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, node, client := newHealthCheckedNode(t, types.HardwareNodeStatus_INFERENCE)
		client.InferenceIsHealthy = false

		for range inferenceHealthFailureLimit + 1 {
			scanStatus(t, b)
		}
		require.Equal(t, types.HardwareNodeStatus_INFERENCE, node.State.CurrentStatus)

		for failure := 2; failure <= inferenceHealthFailureLimit; failure++ {
			require.Equal(t, types.HardwareNodeStatus_INFERENCE, node.State.CurrentStatus)
			time.Sleep(inferenceHealthFailureSpacing)
			scanStatus(t, b)
		}
		require.Equal(t, types.HardwareNodeStatus_FAILED, node.State.CurrentStatus)
	})
}

// Test flow:
// 1. Fail a serving node one time short of the limit, let one check pass, then fail it as often again.
// 2. Check it is still in INFERENCE, because the passing check ended the run of failures.
// 3. Finish a reconciliation, fail it as often again and check it is still in INFERENCE.
func TestHealthFailureRunEndsOnSuccessAndOnReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, node, client := newHealthCheckedNode(t, types.HardwareNodeStatus_INFERENCE)
		failOneShortOfLimit := func() {
			client.InferenceIsHealthy = false
			for failure := 1; failure < inferenceHealthFailureLimit; failure++ {
				scanStatus(t, b)
				time.Sleep(inferenceHealthFailureSpacing)
			}
			require.Equal(t, types.HardwareNodeStatus_INFERENCE, node.State.CurrentStatus)
		}

		failOneShortOfLimit()
		client.InferenceIsHealthy = true
		scanStatus(t, b)
		failOneShortOfLimit()

		node.State.UpdateStatusWithPocStatusNow(types.HardwareNodeStatus_INFERENCE, PocStatusIdle)
		failOneShortOfLimit()
	})
}

// Test flow:
// 1. Take a node that is not serving yet and whose health request fails.
// 2. Scan it once and check it is FAILED at once.
func TestNodeNotYetServingFailsOnFirstHealthFailure(t *testing.T) {
	b, node, client := newHealthCheckedNode(t, types.HardwareNodeStatus_UNKNOWN)
	client.InferenceIsHealthy = false

	scanStatus(t, b)

	require.Equal(t, types.HardwareNodeStatus_FAILED, node.State.CurrentStatus)
}

// assignEpochModel gives the node an epoch model, so that the status scan runs the model checks.
func assignEpochModel(node *NodeWithState, modelID string) {
	node.Node.Models = map[string]ModelArgs{modelID: {}}
	node.State.EpochMLNodes = map[string]types.MLNodeInfo{modelID: {NodeId: node.Node.Id}}
	node.State.EpochModels = map[string]types.Model{modelID: {Id: modelID}}
}

// Test flow:
// 1. Serve a node that has its epoch model loaded and whose health request fails.
// 2. Scan it once and check the failure is counted while the node stays in INFERENCE.
func TestToleratedHealthFailureWithMatchingModelStaysInInference(t *testing.T) {
	b, node, client := newHealthCheckedNode(t, types.HardwareNodeStatus_INFERENCE)
	assignEpochModel(node, "model-a")
	client.LastInferenceModel = "model-a"
	client.InferenceIsHealthy = false

	scanStatus(t, b)

	require.Equal(t, 1, node.State.inferenceHealth.failures)
	require.Equal(t, types.HardwareNodeStatus_INFERENCE, node.State.CurrentStatus)
}

// Test flow:
// 1. Serve a node that has another model than its epoch model loaded and whose health request fails.
// 2. Scan it once and check the model check marks it FAILED although the health failure alone is tolerated.
func TestToleratedHealthFailureWithMismatchedModelFails(t *testing.T) {
	b, node, client := newHealthCheckedNode(t, types.HardwareNodeStatus_INFERENCE)
	assignEpochModel(node, "model-a")
	client.LastInferenceModel = "model-b"
	client.InferenceIsHealthy = false

	scanStatus(t, b)

	require.Equal(t, types.HardwareNodeStatus_FAILED, node.State.CurrentStatus)
}
