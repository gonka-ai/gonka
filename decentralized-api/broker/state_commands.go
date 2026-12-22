package broker

import (
	"common/logging"
	"decentralized-api/chainphase"
	"time"

	"github.com/productscience/inference/x/inference/types"
)

type StartPocCommand struct {
	Response chan bool
}

func NewStartPocCommand() StartPocCommand {
	return StartPocCommand{
		Response: make(chan bool, 2),
	}
}

func (c StartPocCommand) GetResponseChannelCapacity() int {
	return cap(c.Response)
}

// TODO: technically all 3 commands (StartPocCommand, InitValidateCommand, InferenceUpAllCommand)
// 	could be merged into a single command with a phase parameter
// 	for now we keep them separate for clarity and future extensibility

func (c StartPocCommand) Execute(b *Broker) {
	epochState := b.phaseTracker.GetCurrentEpochState()
	if epochState.IsNilOrNotSynced() {
		logging.Warn("StartPocCommand: skipping outdated command execution. epoch state is nil or not synced", types.PoC)
		return
	}

	// Check if we should run PoC (regular OR confirmation OR challenge generation)
	shouldRunPoC := epochState.CurrentPhase == types.PoCGeneratePhase
	if overlayGeneratingChallengeWork(epochState) != nil {
		shouldRunPoC = true
	}
	underChallenge := overlayNothingPreserved()

	// Confirmation PoC during inference phase
	if epochState.CurrentPhase == types.InferencePhase && epochState.ActiveConfirmationPoCEvent != nil {
		event := epochState.ActiveConfirmationPoCEvent
		epochParams := &epochState.LatestEpoch.EpochParams
		currentHeight := epochState.CurrentBlock.Height
		if currentHeight >= event.GenerationStartHeight && currentHeight <= event.GetGenerationEnd(epochParams) {
			shouldRunPoC = true
		}
	}

	if !shouldRunPoC {
		logging.Warn("StartPocCommand: skipping outdated command execution. current phase isn't PoCGeneratePhase and no active confirmation PoC", types.PoC,
			"current_phase", epochState.CurrentPhase,
			"current_block_height", epochState.CurrentBlock.Height,
			"epoch_index", epochState.LatestEpoch.EpochIndex,
			"epoch_start_block_height", epochState.LatestEpoch.PocStartBlockHeight)
		return
	}

	defer func() {
		logging.Info("StartPocCommand: completed, reconciliation triggered", types.PoC)
		b.TriggerReconciliation()
	}()

	if !c.shouldMutateState(b, epochState) {
		logging.Info("StartPocCommand: all nodes already have the desired intended status", types.PoC)
		return
	}

	b.mu.Lock()
	for _, node := range b.nodes {
		// Check if node should be operational based on admin state
		if !node.State.ShouldBeOperational(epochState.LatestEpoch.EpochIndex, epochState.CurrentPhase) {
			logging.Info("Skipping PoC for administratively disabled node. Defaulting to INFERENCE state", types.PoC,
				"node_id", node.Node.Id,
				"admin_enabled", node.State.AdminState.Enabled,
				"admin_epoch", node.State.AdminState.Epoch,
				"current_epoch", epochState,
				"current_phase", epochState.CurrentPhase)
			node.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
		} else if !underChallenge && node.State.ShouldContinueInference() {
			// Node should continue inference service based on POC_SLOT allocation
			// TODO: change logs to debug
			logging.Info("Keeping node in inference service mode due to POC_SLOT allocation", types.PoC,
				"node_id", node.Node.Id,
				"current_epoch", epochState,
				"current_phase", epochState.CurrentPhase)
			node.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
		} else {
			node.State.IntendedStatus = types.HardwareNodeStatus_POC
			node.State.PocIntendedStatus = PocStatusGenerating
		}
	}
	b.mu.Unlock()

	c.Response <- true
}

func (c StartPocCommand) shouldMutateState(b *Broker, epochState *chainphase.EpochState) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, node := range b.nodes {
		if !node.State.ShouldBeOperational(epochState.LatestEpoch.EpochIndex, epochState.CurrentPhase) &&
			node.State.IntendedStatus != types.HardwareNodeStatus_INFERENCE {

			return true
		}

		// Check if node should continue inference based on POC_SLOT
		if !overlayNothingPreserved() && node.State.ShouldContinueInference() {
			logging.Info("[StartPocCommand] Node should continue inference", types.PoC, "node_id", node.Node.Id)
			if node.State.IntendedStatus != types.HardwareNodeStatus_INFERENCE {
				return true
			}
		} else {
			if node.State.IntendedStatus != types.HardwareNodeStatus_POC ||
				node.State.PocIntendedStatus != PocStatusGenerating {
				return true
			}
		}
	}

	return false
}

type InitValidateCommand struct {
	Response chan bool
}

func NewInitValidateCommand() InitValidateCommand {
	return InitValidateCommand{
		Response: make(chan bool, 2),
	}
}

func (c InitValidateCommand) GetResponseChannelCapacity() int {
	return cap(c.Response)
}

func (c InitValidateCommand) Execute(b *Broker) {
	epochState := b.phaseTracker.GetCurrentEpochState()
	if epochState.IsNilOrNotSynced() {
		logging.Warn("InitValidateCommand: skipping outdated command execution. epoch state is nil or not synced", types.PoC)
		return
	}

	shouldValidate := epochState.CurrentPhase == types.PoCValidatePhase
	if epochState.CurrentPhase == types.PoCGenerateWindDownPhase {
		shouldValidate = epochState.CurrentBlock.Height >= epochState.LatestEpoch.EndOfPoCGeneration()
	}
	if epochState.CurrentPhase == types.InferencePhase && epochState.ActiveConfirmationPoCEvent != nil {
		event := epochState.ActiveConfirmationPoCEvent
		epochParams := &epochState.LatestEpoch.EpochParams
		shouldValidate = event.IsInValidationWindow(epochState.CurrentBlock.Height, epochParams)
	}
	underChallenge := overlayNothingPreserved()

	if !shouldValidate {
		logging.Warn("InitValidateCommand: skipping outdated command execution. current phase isn't PoCValidatePhase and no active confirmation PoC", types.PoC,
			"current_phase", epochState.CurrentPhase,
			"current_block_height", epochState.CurrentBlock.Height,
			"epoch_index", epochState.LatestEpoch.EpochIndex,
			"epoch_start_block_height", epochState.LatestEpoch.PocStartBlockHeight)
		return
	}

	defer func() {
		logging.Info("InitValidateCommand: completed, reconciliation triggered for PoC validation", types.PoC)
		b.TriggerReconciliation()
	}()

	if !c.shouldMutateState(b, epochState) {
		logging.Info("InitValidateCommand: all nodes already have the desired intended status", types.PoC)
		return
	}

	b.mu.Lock()
	for _, node := range b.nodes {
		// Check if node should be operational based on admin state
		if !node.State.ShouldBeOperational(epochState.LatestEpoch.EpochIndex, epochState.CurrentPhase) {
			logging.Info("Skipping PoC for administratively disabled node. Defaulting to INFERENCE state", types.PoC,
				"node_id", node.Node.Id,
				"admin_enabled", node.State.AdminState.Enabled,
				"admin_epoch", node.State.AdminState.Epoch,
				"current_epoch", epochState,
				"current_phase", epochState.CurrentPhase)
			node.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
		} else if !underChallenge && node.State.ShouldContinueInference() {
			// Node should continue inference service based on POC_SLOT allocation
			logging.Info("Keeping node in inference service mode due to POC_SLOT allocation", types.PoC,
				"node_id", node.Node.Id,
				"current_epoch", epochState,
				"current_phase", epochState.CurrentPhase)
			node.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
		} else {
			node.State.IntendedStatus = types.HardwareNodeStatus_POC
			node.State.PocIntendedStatus = PocStatusValidating
		}
	}
	b.mu.Unlock()

	c.Response <- true
}

func (c InitValidateCommand) shouldMutateState(b *Broker, epochState *chainphase.EpochState) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, node := range b.nodes {
		if !node.State.ShouldBeOperational(epochState.LatestEpoch.EpochIndex, epochState.CurrentPhase) &&
			node.State.IntendedStatus != types.HardwareNodeStatus_INFERENCE {
			return true
		}

		// Check if node should continue inference based on POC_SLOT
		if !overlayNothingPreserved() && node.State.ShouldContinueInference() {
			logging.Info("[InitValidateCommand] Node should continue inference", types.PoC, "node_id", node.Node.Id)
			if node.State.IntendedStatus != types.HardwareNodeStatus_INFERENCE {
				return true
			}
		} else {
			if node.State.IntendedStatus != types.HardwareNodeStatus_POC ||
				node.State.PocIntendedStatus != PocStatusValidating {
				return true
			}
		}
	}

	return false
}

type InferenceUpAllCommand struct {
	Response chan bool
}

func NewInferenceUpAllCommand() InferenceUpAllCommand {
	return InferenceUpAllCommand{
		Response: make(chan bool, 2),
	}
}

func (c InferenceUpAllCommand) GetResponseChannelCapacity() int {
	return cap(c.Response)
}

func (c InferenceUpAllCommand) Execute(b *Broker) {
	epochState := b.phaseTracker.GetCurrentEpochState()
	if epochState.IsNilOrNotSynced() {
		logging.Warn("InferenceUpAllCommand: skipping outdated command execution. epoch state is nil or not synced", types.Nodes)
		return
	}

	if overlayGeneratingChallengeWork(epochState) != nil {
		logging.Info("InferenceUpAllCommand: no-op while generating challenge work", types.PoC,
			"current_block_height", epochState.CurrentBlock.Height)
		return
	}

	if epochState.CurrentPhase != types.InferencePhase &&
		// FIXME: same as in InitValidateCommand, ideally we should check based on block height
		epochState.CurrentPhase != types.PoCValidateWindDownPhase {
		logging.Warn("InferenceUpAllCommand: skipping outdated command execution. current phase isn't InferencePhase", types.Nodes,
			"current_phase", epochState.CurrentPhase,
			"current_block_height", epochState.CurrentBlock.Height,
			"epoch_index", epochState.LatestEpoch.EpochIndex,
			"epoch_start_block_height", epochState.LatestEpoch.PocStartBlockHeight)
		return
	}

	defer func() {
		logging.Info("InferenceUpAllCommand: completed, reconciliation triggered", types.Nodes)
		b.TriggerReconciliation()
	}()

	if !c.shouldMutateState(b, epochState) {
		logging.Info("InferenceUpAllCommand: all nodes already have the desired intended status", types.Nodes)
		return
	}

	b.mu.Lock()
	for _, node := range b.nodes {
		if node.State.IntendedStatus != types.HardwareNodeStatus_INFERENCE {
			logging.Info("Setting node status to Inference", types.PoC,
				"node_id", node.Node.Id,
				"current_epoch", epochState,
				"current_phase", epochState.CurrentPhase,
				"current_intended_status", node.State.IntendedStatus)
		}

		node.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
	}
	b.mu.Unlock()

	c.Response <- true
}

func (c InferenceUpAllCommand) shouldMutateState(b *Broker, epochState *chainphase.EpochState) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, node := range b.nodes {
		if node.State.IntendedStatus != types.HardwareNodeStatus_INFERENCE {
			return true
		}
	}

	return false
}

type SetNodesActualStatusCommand struct {
	StatusUpdates []StatusUpdate
	Response      chan bool
}

func NewSetNodesActualStatusCommand(statusUpdates []StatusUpdate) SetNodesActualStatusCommand {
	return SetNodesActualStatusCommand{
		StatusUpdates: statusUpdates,
		Response:      make(chan bool, 2),
	}
}

// StatusUpdate is the outcome of a status query; with KeepStatusTimestamp only InferenceHealth is recorded, so the next status scan is not postponed.
type StatusUpdate struct {
	NodeId                 string
	RegistrationSeq        uint64
	PrevStatus             types.HardwareNodeStatus
	NewStatus              types.HardwareNodeStatus
	Timestamp              time.Time
	MlNodeVersion          string
	PoCValidationInference bool
	InferenceHealth        inferenceHealthStreak
	KeepStatusTimestamp    bool
}

func (c SetNodesActualStatusCommand) GetResponseChannelCapacity() int {
	return cap(c.Response)
}

func (c SetNodesActualStatusCommand) Execute(b *Broker) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, update := range c.StatusUpdates {
		nodeId := update.NodeId
		node, exists := b.nodes[nodeId]
		if !exists {
			logging.Error("Cannot set status: node not found", types.Nodes, "node_id", nodeId)
			continue
		}

		if node.State.RegistrationSeq != update.RegistrationSeq {
			logging.Info("Skipping status update: registration seq mismatch", types.Nodes,
				"node_id", nodeId,
				"update_registration_seq", update.RegistrationSeq,
				"current_registration_seq", node.State.RegistrationSeq)
			continue
		}

		// The poll read PrevStatus, then the query ran. Reconciliation can
		// move the node in that gap. A STOPPED result from UNKNOWN must not
		// replace a POC transition that already landed.
		if node.State.CurrentStatus != update.PrevStatus {
			logging.Info("Skipping status update: node left the observed status", types.Nodes,
				"node_id", nodeId,
				"update.prev_status", update.PrevStatus.String(),
				"node.State.CurrentStatus", node.State.CurrentStatus)
			continue
		}

		if node.State.StatusTimestamp.After(update.Timestamp) {
			logging.Info("Skipping status update: older than current", types.Nodes, "node_id", nodeId)
			continue
		}

		node.State.inferenceHealth = update.InferenceHealth
		if update.KeepStatusTimestamp {
			continue
		}

		logging.Info("Setting actual status for node", types.Nodes,
			"node_id", nodeId,
			"update.status", update.NewStatus.String(),
			"update.prev_status", update.PrevStatus.String(),
			"update.timestamp", update.Timestamp,
			"node.State.CurrentStatus", node.State.CurrentStatus,
			"node.State.StatusTimestamp", node.State.StatusTimestamp)

		node.State.UpdateStatusAt(update.Timestamp, update.NewStatus)
		node.State.MlNodeVersion = update.MlNodeVersion
		node.State.PoCValidationInference = update.PoCValidationInference
	}

	c.Response <- true
}
