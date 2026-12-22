package broker

import (
	"common/logging"
	"context"
	"decentralized-api/apiconfig"
	"maps"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"github.com/productscience/inference/x/inference/types"
)

type Command interface {
	GetResponseChannelCapacity() int
}

type LockAvailableNode struct {
	Model       string
	Response    chan *Node
	SkipNodeIDs []string
	// SessionKey, when non-empty, ranks nodes per key and takes the best-ranked one within affinityMaxLead locks of the least busy.
	SessionKey string
	// PrefixHashes, when non-empty, ranks nodes within the lead bound by how many leading hashes they already served, ahead of SessionKey.
	PrefixHashes []uint64
}

func (g LockAvailableNode) GetResponseChannelCapacity() int {
	return cap(g.Response)
}

// ReleaseNode frees one lock; PrefixHashes are added to the node's prefix index only when Outcome is a success.
type ReleaseNode struct {
	NodeId          string
	RegistrationSeq uint64
	Outcome         InferenceResult
	PrefixHashes    []uint64
	Response        chan bool
}

func (r ReleaseNode) GetResponseChannelCapacity() int {
	return cap(r.Response)
}

// GetNodesCommand retrieves all nodes from the broker and returns them as copies
type GetNodesCommand struct {
	Response chan []NodeResponse
}

func NewGetNodesCommand() GetNodesCommand {
	return GetNodesCommand{
		Response: make(chan []NodeResponse, 2),
	}
}

func (c GetNodesCommand) GetResponseChannelCapacity() int {
	return cap(c.Response)
}

func (c GetNodesCommand) Execute(b *Broker) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	nodeResponses := make([]NodeResponse, 0, len(b.nodes))
	for _, nodeWithState := range b.nodes {
		// --- Deep copy Node ---
		nodeCopy := nodeWithState.Node // Start with a shallow copy

		// Deep copy Models map
		if nodeWithState.Node.Models != nil {
			nodeCopy.Models = make(map[string]ModelArgs, len(nodeWithState.Node.Models))
			for model, modelArgs := range nodeWithState.Node.Models {
				newArgs := make([]string, len(modelArgs.Args))
				copy(newArgs, modelArgs.Args)
				nodeCopy.Models[model] = ModelArgs{
					Args:          newArgs,
					ModelOverride: copyModelOverride(modelArgs.ModelOverride),
				}
			}
		}

		// Deep copy Hardware slice
		if nodeWithState.Node.Hardware != nil {
			nodeCopy.Hardware = make([]apiconfig.Hardware, len(nodeWithState.Node.Hardware))
			copy(nodeCopy.Hardware, nodeWithState.Node.Hardware)
		}

		// --- Deep copy NodeState ---
		stateCopy := nodeWithState.State // Start with a shallow copy
		stateCopy.EpochModels = maps.Clone(nodeWithState.State.EpochModels)
		for id, model := range stateCopy.EpochModels {
			stateCopy.EpochModels[id] = *proto.Clone(&model).(*types.Model)
		}
		stateCopy.EpochMLNodes = maps.Clone(nodeWithState.State.EpochMLNodes)
		for id, node := range stateCopy.EpochMLNodes {
			stateCopy.EpochMLNodes[id] = *proto.Clone(&node).(*types.MLNodeInfo)
		}
		stateCopy.PreservedModels = maps.Clone(nodeWithState.State.PreservedModels)

		// Nil out internal-only fields
		stateCopy.cancelInFlightTask = nil

		stateCopy.EpochModels = maps.Clone(nodeWithState.State.EpochModels)
		stateCopy.EpochMLNodes = maps.Clone(nodeWithState.State.EpochMLNodes)

		// Deep copy pointer fields
		if nodeWithState.State.ReconcileInfo != nil {
			reconcileInfoCopy := *nodeWithState.State.ReconcileInfo
			stateCopy.ReconcileInfo = &reconcileInfoCopy
		}

		nodeCopy.RegistrationSeq = nodeWithState.State.RegistrationSeq

		nodeResponses = append(nodeResponses, NodeResponse{
			Node:  nodeCopy,
			State: stateCopy,
		})
	}
	logging.Debug("Got nodes", types.Nodes, "size", len(nodeResponses))
	c.Response <- nodeResponses
}

type InferenceResult interface {
	IsSuccess() bool
	GetMessage() string
}

type InferenceSuccess struct {
}

type InferenceError struct {
	Message string
}

func (i InferenceSuccess) IsSuccess() bool {
	return true
}

func (i InferenceSuccess) GetMessage() string {
	return "Success"
}

func (i InferenceError) IsSuccess() bool {
	return false
}

func (i InferenceError) GetMessage() string {
	return i.Message
}

type SyncNodesCommand struct {
	Response chan bool
}

func NewSyncNodesCommand() SyncNodesCommand {
	return SyncNodesCommand{
		Response: make(chan bool, 2),
	}
}

func (s SyncNodesCommand) GetResponseChannelCapacity() int {
	return cap(s.Response)
}

type PocStatus string

const (
	PocStatusIdle       PocStatus = "IDLE"
	PocStatusGenerating PocStatus = "GENERATING"
	PocStatusValidating PocStatus = "VALIDATING"
)

type NodeResult struct {
	Succeeded              bool
	FinalStatus            types.HardwareNodeStatus // The status the node ended up in
	OriginalTarget         types.HardwareNodeStatus // The status it was trying to achieve
	FinalPocStatus         PocStatus
	OriginalPocTarget      PocStatus
	Error                  string
	DeploymentApplied      bool
	DeploymentDeferred     bool
	DeploymentRetryAfter   time.Time
	DeploymentFingerprint  string
	DeploymentModelID      string
	DeploymentUsesOverride bool
	DeploymentGeneration   uint64
	RegistrationSeq        uint64
	PocV2BlockHeight       int64
	PocV2BlockHash         string
	PocV2Updated           bool
}

type UpdateNodeResultCommand struct {
	NodeId   string
	Result   NodeResult
	Response chan bool
}

func NewUpdateNodeResultCommand(nodeId string, result NodeResult) UpdateNodeResultCommand {
	return UpdateNodeResultCommand{
		NodeId:   nodeId,
		Result:   result,
		Response: make(chan bool, 2),
	}
}

func (c UpdateNodeResultCommand) GetResponseChannelCapacity() int {
	return cap(c.Response)
}

func (c UpdateNodeResultCommand) Execute(b *Broker) {
	b.mu.Lock()
	defer b.mu.Unlock()

	node, exists := b.nodes[c.NodeId]
	if !exists {
		logging.Warn("Received result for unknown node", types.Nodes, "node_id", c.NodeId)
		c.Response <- false
		return
	}

	// For logging and debugging purposes
	var blockHeight int64
	epochState := b.phaseTracker.GetCurrentEpochState()
	if epochState != nil {
		blockHeight = epochState.CurrentBlock.Height
	} else {
		logging.Warn("UpdateNodeResultCommand: epochState is nil!", types.Nodes, "node_id", c.NodeId)
	}

	// Critical safety check
	if node.State.RegistrationSeq != c.Result.RegistrationSeq {
		logging.Info("Ignoring stale result for node. registration seq mismatch", types.Nodes,
			"node_id", c.NodeId,
			"result_registration_seq", c.Result.RegistrationSeq,
			"current_registration_seq", node.State.RegistrationSeq,
			"blockHeight", blockHeight)
		c.Response <- false
		return
	}

	if node.State.ReconcileInfo == nil {
		logging.Info("Ignoring stale result for node. node.State.ReconcileInfo is already nil", types.Nodes,
			"node_id", c.NodeId,
			"original_target", c.Result.OriginalTarget,
			"original_poc_target", c.Result.OriginalPocTarget,
			"blockHeight", blockHeight)
		c.Response <- false
		return
	}

	if node.State.ReconcileInfo.Status != c.Result.OriginalTarget ||
		(node.State.ReconcileInfo.Status == types.HardwareNodeStatus_POC && node.State.ReconcileInfo.PocStatus != c.Result.OriginalPocTarget) {
		logging.Info("Ignoring stale result for node", types.Nodes,
			"node_id", c.NodeId,
			"original_target", c.Result.OriginalTarget,
			"original_poc_target", c.Result.OriginalPocTarget,
			"current_reconciling_target", node.State.ReconcileInfo.Status,
			"current_reconciling_poc_target", node.State.ReconcileInfo.PocStatus,
			"blockHeight", blockHeight)
		c.Response <- false
		return
	}

	if node.State.ReconcileInfo.Generation != c.Result.DeploymentGeneration {
		logging.Info("Ignoring stale result for node. deployment generation mismatch", types.Nodes,
			"node_id", c.NodeId,
			"original_target", c.Result.OriginalTarget,
			"result_generation", c.Result.DeploymentGeneration,
			"current_generation", node.State.ReconcileInfo.Generation,
			"blockHeight", blockHeight)
		c.Response <- false
		return
	}

	// Update state
	logging.Info("Finalizing state transition for node", types.Nodes,
		"node_id", c.NodeId,
		"from_status", node.State.CurrentStatus,
		"to_status", c.Result.FinalStatus,
		"from_poc_status", node.State.PocCurrentStatus,
		"to_poc_status", c.Result.FinalPocStatus,
		"succeeded", c.Result.Succeeded,
		"blockHeight", blockHeight)

	node.State.UpdateStatusWithPocStatusNow(c.Result.FinalStatus, c.Result.FinalPocStatus)
	node.State.ReconcileInfo = nil
	node.State.cancelInFlightTask = nil
	if c.Result.DeploymentDeferred {
		node.State.DeploymentUpdatePending = true
		node.State.DeploymentRetryAfter = c.Result.DeploymentRetryAfter
	} else if c.Result.DeploymentApplied {
		node.State.DeploymentRetryAfter = time.Time{}
		if c.Result.DeploymentModelID != "" && c.Result.DeploymentFingerprint != "" && b.configManager != nil {
			err := b.configManager.SetAppliedDeployment(
				context.Background(),
				c.NodeId,
				apiconfig.AppliedDeploymentState{
					ModelID:     c.Result.DeploymentModelID,
					Fingerprint: c.Result.DeploymentFingerprint,
				},
			)
			if err != nil {
				node.State.DeploymentUpdatePending = true
				logging.Warn("Failed to persist applied model deployment state", types.Config,
					"node_id", c.NodeId, "model_id", c.Result.DeploymentModelID, "error", err)
			} else {
				node.State.DeploymentUpdatePending = false
				logging.Info("Persisted applied model deployment state", types.Config,
					"node_id", c.NodeId, "model_id", c.Result.DeploymentModelID)
			}
		} else {
			node.State.DeploymentUpdatePending = false
			logging.Warn("Skipping applied model deployment persist", types.Config,
				"node_id", c.NodeId,
				"model_id", c.Result.DeploymentModelID,
				"has_fingerprint", c.Result.DeploymentFingerprint != "",
				"has_config_manager", b.configManager != nil)
		}
	}
	if !c.Result.Succeeded {
		node.State.FailureReason = c.Result.Error
	} else {
		// Clear failure reason on success
		node.State.FailureReason = ""
	}

	if c.Result.PocV2Updated {
		node.State.LastPocV2BlockHeight = c.Result.PocV2BlockHeight
		node.State.LastPocV2BlockHash = c.Result.PocV2BlockHash
	}

	// Reset POC fields when moving away from POC status
	if c.Result.FinalStatus != types.HardwareNodeStatus_POC {
		node.State.PocIntendedStatus = PocStatusIdle
		node.State.PocCurrentStatus = PocStatusIdle
	}

	c.Response <- true
}
