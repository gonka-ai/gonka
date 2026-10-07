package broker

import (
	"common/logging"
	"context"
	"crypto/sha256"
	"decentralized-api/apiconfig"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/mlnodeclient"
	"decentralized-api/participant"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/productscience/inference/x/inference/types"
)

/*
enum HardwareNodeStatus {
UNKNOWN = 0;
INFERENCE = 1;
POC = 2;
TRAINING = 3;
}
*/

// BrokerChainBridge defines the interface for the broker to interact with the blockchain.
// This abstraction allows for easier testing and isolates the broker from the specifics
// of the cosmos client implementation.
type BrokerChainBridge interface {
	GetHardwareNodes() (*types.QueryHardwareNodesResponse, error)
	SubmitHardwareDiff(diff *types.MsgSubmitHardwareDiff) error
	GetBlockHash(height int64) (string, error)
	GetGovernanceModels() (*types.QueryModelsAllResponse, error)
	GetCurrentEpochGroupData() (*types.QueryCurrentEpochGroupDataResponse, error)
	GetEpochGroupDataByModelId(pocHeight uint64, modelId string) (*types.QueryGetEpochGroupDataResponse, error)
	GetPreservedNodesSnapshot() (*types.QueryPreservedNodesSnapshotResponse, error)
	GetParams() (*types.QueryParamsResponse, error)
	GetPocStageRecipe(stageHeight int64) (*types.QueryPocStageRecipeResponse, error)
	GetEpochPocRecipe(epochIndex uint64) (*types.QueryPocStageRecipeResponse, error)
}

type BrokerChainBridgeImpl struct {
	client       cosmosclient.CosmosMessageClient
	chainNodeUrl string
}

func NewBrokerChainBridgeImpl(client cosmosclient.CosmosMessageClient, chainNodeUrl string) BrokerChainBridge {
	return &BrokerChainBridgeImpl{client: client, chainNodeUrl: chainNodeUrl}
}

func (b *BrokerChainBridgeImpl) GetHardwareNodes() (*types.QueryHardwareNodesResponse, error) {
	queryClient := b.client.NewInferenceQueryClient()
	req := &types.QueryHardwareNodesRequest{
		Participant: b.client.GetAccountAddress(),
	}
	resp, err := queryClient.HardwareNodes(b.client.GetContext(), req)
	if err == nil && resp != nil && resp.Nodes != nil {
		if setter, ok := b.client.(interface {
			SetHardwarePrev([]*types.HardwareNode)
		}); ok {
			setter.SetHardwarePrev(resp.Nodes.HardwareNodes)
		}
	}
	return resp, err
}

func (b *BrokerChainBridgeImpl) SubmitHardwareDiff(diff *types.MsgSubmitHardwareDiff) error {
	_, err := b.client.SendTransactionAsyncWithRetry(diff)
	return err
}

func (b *BrokerChainBridgeImpl) GetBlockHash(height int64) (string, error) {
	client, err := cosmosclient.NewRpcClient(b.chainNodeUrl)
	if err != nil {
		return "", err
	}

	// Header, not Block: the hash comes from the header alone, and /block makes
	// the node load and send every transaction in it.
	res, err := client.Header(context.Background(), &height)
	if err != nil {
		return "", err
	}

	return res.Header.Hash().String(), nil
}

func (b *BrokerChainBridgeImpl) GetGovernanceModels() (*types.QueryModelsAllResponse, error) {
	queryClient := b.client.NewInferenceQueryClient()
	req := &types.QueryModelsAllRequest{}
	return queryClient.ModelsAll(b.client.GetContext(), req)
}

func (b *BrokerChainBridgeImpl) GetCurrentEpochGroupData() (*types.QueryCurrentEpochGroupDataResponse, error) {
	queryClient := b.client.NewInferenceQueryClient()
	req := &types.QueryCurrentEpochGroupDataRequest{}
	return queryClient.CurrentEpochGroupData(b.client.GetContext(), req)
}

func (b *BrokerChainBridgeImpl) GetEpochGroupDataByModelId(epochIndex uint64, modelId string) (*types.QueryGetEpochGroupDataResponse, error) {
	queryClient := b.client.NewInferenceQueryClient()
	req := &types.QueryGetEpochGroupDataRequest{
		EpochIndex: epochIndex,
		ModelId:    modelId,
	}
	return queryClient.EpochGroupData(b.client.GetContext(), req)
}

func (b *BrokerChainBridgeImpl) GetPreservedNodesSnapshot() (*types.QueryPreservedNodesSnapshotResponse, error) {
	queryClient := b.client.NewInferenceQueryClient()
	return queryClient.PreservedNodesSnapshot(b.client.GetContext(), &types.QueryPreservedNodesSnapshotRequest{})
}

func (b *BrokerChainBridgeImpl) GetParams() (*types.QueryParamsResponse, error) {
	queryClient := b.client.NewInferenceQueryClient()
	return queryClient.Params(b.client.GetContext(), &types.QueryParamsRequest{})
}

func (b *BrokerChainBridgeImpl) GetPocStageRecipe(stageHeight int64) (*types.QueryPocStageRecipeResponse, error) {
	queryClient := b.client.NewInferenceQueryClient()
	return queryClient.PocStageRecipe(b.client.GetContext(), &types.QueryPocStageRecipeRequest{Lookup: &types.QueryPocStageRecipeRequest_StageHeight{StageHeight: stageHeight}})
}

func (b *BrokerChainBridgeImpl) GetEpochPocRecipe(epochIndex uint64) (*types.QueryPocStageRecipeResponse, error) {
	return b.client.NewInferenceQueryClient().PocStageRecipe(b.client.GetContext(), &types.QueryPocStageRecipeRequest{Lookup: &types.QueryPocStageRecipeRequest_EpochIndex{EpochIndex: epochIndex}})
}

type Broker struct {
	highPriorityCommands chan Command
	lowPriorityCommands  chan Command
	nodes                map[string]*NodeWithState
	mu                   sync.RWMutex
	curMaxNodesNum       atomic.Uint64
	pocNodeNumbersMu     sync.Mutex
	pocNodeNumbers       *pocNodeNumbers
	nextRegistrationSeq  atomic.Uint64
	chainBridge          BrokerChainBridge
	nodeWorkGroup        *NodeWorkGroup
	phaseTracker         *chainphase.ChainPhaseTracker
	participantInfo      participant.CurrenParticipantInfo
	callbackUrl          string
	mlNodeClientFactory  mlnodeclient.ClientFactory
	reconcileTrigger     chan struct{}
	lastEpochIndex       uint64
	lastEpochPhase       types.EpochPhase
	statusQueryTrigger   chan statusQuerySignal
	configManager        *apiconfig.ConfigManager
	lockMap              map[string]lockEntry
	lockMapMu            sync.Mutex
	afterSnapshot        func()
	staleApplied         map[string]struct{}
	ownEpochModels       map[string]bool
	prefixCapacity       int
	statusHold           map[string]statusHold
}

// statusHold counts consecutive syncs in which a node differed from the chain only by status.
type statusHold struct {
	status types.HardwareNodeStatus
	syncs  int
}

// hardwareStatusHoldSyncs: no chain logic reads HardwareNode.Status, so a status-only change is
// submitted once it persists this many syncs; a flapping node no longer costs a tx per flip.
const hardwareStatusHoldSyncs = 3

type lockEntry struct {
	nodeID          string
	registrationSeq uint64
	createdAt       time.Time
	prefixHashes    []uint64
}

// GetParticipantAddress returns the current participant's address if available.
func (b *Broker) GetParticipantAddress() string {
	if b == nil || b.participantInfo == nil {
		return ""
	}
	return b.participantInfo.GetAddress()
}

func hexEncodeSeed(seed []byte) string {
	if len(seed) == 0 {
		return ""
	}
	return hex.EncodeToString(seed)
}

func challengeGenerateNeedsDispatch(node *NodeWithState, epochState chainphase.EpochState) bool {
	if node == nil {
		return false
	}
	if node.State.IntendedStatus != types.HardwareNodeStatus_POC ||
		node.State.PocIntendedStatus != PocStatusGenerating {
		return false
	}
	ch := overlayGeneratingChallengeWork(&epochState)
	if ch == nil {
		return false
	}
	if node.State.LastPocV2BlockHeight != ch.StartHeight() ||
		node.State.LastPocV2BlockHash != hexEncodeSeed(ch.Seed()) {
		return true
	}
	return overlayInCommitLead(&epochState)
}

type ModelArgs struct {
	Args          []string                 `json:"args"`
	ModelOverride *apiconfig.ModelOverride `json:"model_override,omitempty"`
}

type Node struct {
	Host             string               `json:"host"`
	InferenceSegment string               `json:"inference_segment"`
	InferencePort    int                  `json:"inference_port"`
	PoCSegment       string               `json:"poc_segment"`
	PoCPort          int                  `json:"poc_port"`
	Models           map[string]ModelArgs `json:"models"`
	Id               string               `json:"id"`
	MaxConcurrent    int                  `json:"max_concurrent"`
	NodeNum          uint64               `json:"node_num"`
	Hardware         []apiconfig.Hardware `json:"hardware"`
	RegistrationSeq  uint64               `json:"registration_seq,omitempty"`
}

func (n *Node) InferenceUrl() string {
	return fmt.Sprintf("http://%s:%d%s", n.Host, n.InferencePort, n.InferenceSegment)
}

func (n *Node) InferenceUrlWithVersion(version string) string {
	if version == "" {
		return n.InferenceUrl()
	}
	return fmt.Sprintf("http://%s:%d/%s%s", n.Host, n.InferencePort, version, n.InferenceSegment)
}

func (n *Node) PoCUrl() string {
	return fmt.Sprintf("http://%s:%d%s", n.Host, n.PoCPort, n.PoCSegment)
}

func (n *Node) PoCUrlWithVersion(version string) string {
	if version == "" {
		return n.PoCUrl()
	}
	return fmt.Sprintf("http://%s:%d/%s%s", n.Host, n.PoCPort, version, n.PoCSegment)
}

type NodeWithState struct {
	Node  Node
	State NodeState
	// prefixes is created on the first successful release that carried prefix hashes and dies with the node entry. Guarded by b.mu: read in getLeastBusyNode, written in releaseNode.
	prefixes *prefixIndex
}

// AdminState tracks administrative enable/disable status
type AdminState struct {
	Enabled bool   `json:"enabled"`
	Epoch   uint64 `json:"epoch"`
}

type NodeState struct {
	IntendedStatus     types.HardwareNodeStatus `json:"intended_status"`
	CurrentStatus      types.HardwareNodeStatus `json:"current_status"`
	ReconcileInfo      *ReconcileInfo           `json:"reconcile_info,omitempty"`
	cancelInFlightTask func()

	PocIntendedStatus PocStatus `json:"poc_intended_status"`
	PocCurrentStatus  PocStatus `json:"poc_current_status"`

	LockCount       int        `json:"lock_count"`
	FailureReason   string     `json:"failure_reason"`
	StatusTimestamp time.Time  `json:"status_timestamp"`
	AdminState      AdminState `json:"admin_state"`
	// Self-reported by the node. Informational only — do not use for authorization or capability gating.
	MlNodeVersion string `json:"ml_node_version"`
	// Self-reported by the node. Informational only - can serve inference while PoC validation runs inside vLLM.
	PoCValidationInference  bool      `json:"poc_validation_inference"`
	DeploymentUpdatePending bool      `json:"deployment_update_pending"`
	DeploymentRetryAfter    time.Time `json:"deployment_retry_after,omitempty"`
	// DeploymentGeneration increments for each dispatched reconciliation so
	// late results from a cancelled attempt cannot be applied to a newer one.
	DeploymentGeneration uint64 `json:"deployment_generation,omitempty"`
	// RegistrationSeq is assigned once at RegisterNode. It does not
	// reset across reconciles; re-registering the same id gets a new value.
	RegistrationSeq uint64 `json:"registration_seq,omitempty"`

	// Epoch data for this node, keyed by model_id.
	// We currently expect one item in each map.
	// EpochMLNodes stores this node's own MLNodeInfo, not all epoch ML nodes.
	EpochModels     map[string]types.Model      `json:"epoch_models"`
	EpochMLNodes    map[string]types.MLNodeInfo `json:"epoch_ml_nodes"`
	PreservedModels map[string]bool             `json:"preserved_models"`

	// Last dispatched PoC v2 generate params. StartPoCNodeCommandV2 skips
	// InitGenerateV2 only when the node is already GENERATING with these values.
	LastPocV2BlockHeight int64  `json:"last_poc_v2_block_height,omitempty"`
	LastPocV2BlockHash   string `json:"last_poc_v2_block_hash,omitempty"`
}

func (s NodeState) MarshalJSON() ([]byte, error) {
	type Alias NodeState
	return json.Marshal(&struct {
		IntendedStatus string `json:"intended_status"`
		CurrentStatus  string `json:"current_status"`
		Alias
	}{
		IntendedStatus: s.IntendedStatus.String(),
		CurrentStatus:  s.CurrentStatus.String(),
		Alias:          (Alias)(s),
	})
}

type ReconcileInfo struct {
	Status     types.HardwareNodeStatus `json:"status"`
	PocStatus  PocStatus                `json:"poc_status"`
	Generation uint64                   `json:"generation,omitempty"`
}

func (s *NodeState) UpdateStatusAt(time time.Time, status types.HardwareNodeStatus) {
	s.CurrentStatus = status
	s.StatusTimestamp = time
}

func (s *NodeState) UpdateStatusWithPocStatusNow(status types.HardwareNodeStatus, pocStatus PocStatus) {
	s.UpdateStatusWithPocStatusAt(time.Now(), status, pocStatus)
}

func (s *NodeState) UpdateStatusWithPocStatusAt(time time.Time, status types.HardwareNodeStatus, pocStatus PocStatus) {
	s.CurrentStatus = status
	s.PocCurrentStatus = pocStatus
	s.StatusTimestamp = time
}

func (s *NodeState) UpdateStatusNow(status types.HardwareNodeStatus) {
	s.CurrentStatus = status
	s.StatusTimestamp = time.Now()
}

func (s *NodeState) Failure(reason string) {
	s.FailureReason = reason
	s.UpdateStatusNow(types.HardwareNodeStatus_FAILED)
}

func (s *NodeState) IsOperational() bool {
	return s.CurrentStatus != types.HardwareNodeStatus_FAILED
}

// ShouldBeOperational checks if node should be operational based on admin state and current epoch
func (s *NodeState) ShouldBeOperational(latestEpoch uint64, currentPhase types.EpochPhase) bool {
	return ShouldBeOperational(s.AdminState, latestEpoch, currentPhase)
}

// ShouldContinueInference reports whether this node is in the active preserved
// snapshot for any of its models and should keep serving inference.
func (s *NodeState) ShouldContinueInference() bool {
	return len(s.PreservedModels) > 0
}

// ServesInferenceDuringValidation reports whether a node can take inference while
// running PoC validation: capable nodes run PoC v2 inside vLLM, so it stays up.
func (s *NodeState) ServesInferenceDuringValidation() bool {
	return s.PoCValidationInference &&
		s.IntendedStatus == types.HardwareNodeStatus_POC &&
		s.PocIntendedStatus == PocStatusValidating
}

func ShouldBeOperational(adminState AdminState, latestEpoch uint64, currentPhase types.EpochPhase) bool {
	if adminState.Enabled {
		if latestEpoch > adminState.Epoch {
			return true
		} else { // latestEpoch == adminState.Epoch
			return currentPhase == types.InferencePhase
		}
	} else {
		return adminState.Epoch >= latestEpoch
	}
}

type NodeResponse struct {
	Node  Node      `json:"node"`
	State NodeState `json:"state"`
}

func NewBroker(chainBridge BrokerChainBridge, phaseTracker *chainphase.ChainPhaseTracker, participantInfo participant.CurrenParticipantInfo, callbackUrl string, clientFactory mlnodeclient.ClientFactory, configManager *apiconfig.ConfigManager) *Broker {
	broker := &Broker{
		highPriorityCommands: make(chan Command, 100),
		lowPriorityCommands:  make(chan Command, 10000),
		nodes:                make(map[string]*NodeWithState),
		chainBridge:          chainBridge,
		phaseTracker:         phaseTracker,
		participantInfo:      participantInfo,
		callbackUrl:          callbackUrl,
		mlNodeClientFactory:  clientFactory,
		reconcileTrigger:     make(chan struct{}, 1),
		statusQueryTrigger:   make(chan statusQuerySignal, 1),
		configManager:        configManager,
		lockMap:              make(map[string]lockEntry),
		prefixCapacity:       prefixIndexCapacityFromEnv(),
	}

	// Initialize NodeWorkGroup
	broker.nodeWorkGroup = NewNodeWorkGroup()

	go broker.processCommands()
	go nodeSyncWorker(broker)
	// Reconciliation is now triggered by OnNewBlockDispatcher
	// go nodeReconciliationWorker(broker)
	go nodeStatusQueryWorker(broker)
	go broker.reconcilerLoop()
	return broker
}

type statusQuerySignal struct {
	BypassDebounce bool
}

func (b *Broker) TriggerStatusQuery(bypassDebounce bool) {
	select {
	case b.statusQueryTrigger <- statusQuerySignal{BypassDebounce: bypassDebounce}:
	default: // Non-blocking send
	}
}

func (b *Broker) GetChainBridge() BrokerChainBridge {
	return b.chainBridge
}

func (b *Broker) GetPhaseTracker() *chainphase.ChainPhaseTracker {
	return b.phaseTracker
}

func (b *Broker) EpochRecipe(epochIndex uint64) (*types.PocStageRecipe, error) {
	if b.chainBridge == nil {
		return nil, fmt.Errorf("missing PoC recipe for epoch %d", epochIndex)
	}
	resp, err := b.chainBridge.GetEpochPocRecipe(epochIndex)
	if err != nil {
		return nil, err
	}
	if resp == nil || !resp.Found || resp.Recipe == nil {
		return nil, fmt.Errorf("missing PoC recipe for epoch %d", epochIndex)
	}
	return resp.Recipe, nil
}

func (b *Broker) StageRecipe(stageHeight int64) (*types.PocStageRecipe, error) {
	var event *types.ConfirmationPoCEvent
	if b.phaseTracker != nil {
		if st := b.phaseTracker.GetCurrentEpochState(); st != nil {
			event = st.ActiveConfirmationPoCEvent
		}
	}
	if event != nil && event.Recipe != nil && event.TriggerHeight == stageHeight {
		return event.Recipe, nil
	}
	if b.chainBridge == nil {
		return nil, fmt.Errorf("missing PocStageRecipe for height %d", stageHeight)
	}
	resp, err := b.chainBridge.GetPocStageRecipe(stageHeight)
	if err != nil {
		return nil, err
	}
	if resp == nil || !resp.Found || resp.Recipe == nil {
		return nil, fmt.Errorf("missing PocStageRecipe for height %d", stageHeight)
	}
	return resp.Recipe, nil
}

func (b *Broker) LoadNodeToBroker(node *apiconfig.InferenceNodeConfig) chan NodeCommandResponse {
	if node == nil {
		return nil
	}

	cmd := NewRegisterNodeCommand(*node)
	err := b.QueueMessage(cmd)
	if err != nil {
		logging.Error("Error loading node to broker", types.Nodes, "error", err)
		panic(err)
		// return nil
	}
	return cmd.Response
}

func nodeSyncWorker(broker *Broker) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		logging.Debug("Syncing nodes", types.Nodes)
		if err := broker.QueueMessage(NewSyncNodesCommand()); err != nil {
			logging.Error("Error syncing nodes", types.Nodes, "error", err)
		}
	}
}

func (b *Broker) processCommands() {
	for {
		select {
		case command := <-b.highPriorityCommands:
			b.executeCommand(command)
		default:
			select {
			case command := <-b.highPriorityCommands:
				b.executeCommand(command)
			case command := <-b.lowPriorityCommands:
				b.executeCommand(command)
			}
		}
	}
}

func (b *Broker) executeCommand(command Command) {
	logging.Debug("Processing command", types.Nodes, "type", reflect.TypeOf(command).String())
	switch command := command.(type) {
	case LockAvailableNode:
		b.lockAvailableNode(command)
	case ReleaseNode:
		b.releaseNode(command)
	case RegisterNode:
		command.Execute(b)
	case RemoveNode:
		command.Execute(b)
	case UpdateNode:
		command.Execute(b)
	case GetNodesCommand:
		command.Execute(b)
	case SyncNodesCommand:
		b.syncNodes()
	case SetNodesActualStatusCommand:
		command.Execute(b)
	case SetNodeAdminStateCommand:
		command.Execute(b)
	case UpdateNodeHardwareCommand:
		command.Execute(b)
	case InferenceUpAllCommand:
		command.Execute(b)
	case StartPocCommand:
		command.Execute(b)
	case InitValidateCommand:
		command.Execute(b)
	case UpdateNodeResultCommand:
		command.Execute(b)
	default:
		logging.Error("Unregistered command type", types.Nodes, "type", reflect.TypeOf(command).String())
	}
}

type InvalidCommandError struct {
	Message string
}

func (b *Broker) QueueMessage(command Command) error {
	queue, err := b.commandQueue(command)
	if err != nil {
		return err
	}
	queue <- command
	return nil
}

var errWorkerStopping = errors.New("worker stopping")

func (b *Broker) commandQueue(command Command) (chan Command, error) {
	// Check validity of command. Primarily check all `Response` channels to make sure they
	// support buffering, or else we could end up blocking the broker.
	if command.GetResponseChannelCapacity() == 0 {
		logging.Error("Message queued with unbuffered channel", types.Nodes, "command", reflect.TypeOf(command).String())
		return nil, errors.New("response channel must support buffering")
	}

	switch command.(type) {
	case StartPocCommand, InitValidateCommand, InferenceUpAllCommand, UpdateNodeResultCommand, SetNodesActualStatusCommand, SetNodeAdminStateCommand, RegisterNode, RemoveNode, SyncNodesCommand:
		return b.highPriorityCommands, nil
	default:
		return b.lowPriorityCommands, nil
	}
}

func (b *Broker) queueMessageUntil(command Command, stop <-chan struct{}) error {
	queue, err := b.commandQueue(command)
	if err != nil {
		return err
	}
	select {
	case queue <- command:
		return nil
	case <-stop:
		return errWorkerStopping
	}
}

func (b *Broker) NewNodeClient(node *Node) mlnodeclient.MLNodeClient {
	version := b.configManager.GetCurrentNodeVersion()
	return b.mlNodeClientFactory.CreateClient(node.PoCUrlWithVersion(version), node.InferenceUrlWithVersion(version))
}

func (b *Broker) lockAvailableNode(command LockAvailableNode) {
	leastBusyNode := b.getLeastBusyNode(command)

	if leastBusyNode != nil {
		b.mu.Lock()
		leastBusyNode.State.LockCount++
		b.mu.Unlock()
	}
	logging.Debug("Locked node", types.Nodes, "node", leastBusyNode)
	if leastBusyNode == nil {
		command.Response <- nil
	} else {
		command.Response <- nodeWithLease(leastBusyNode)
	}
}

func nodeWithLease(nws *NodeWithState) *Node {
	n := nws.Node
	n.RegistrationSeq = nws.State.RegistrationSeq
	return &n
}

func (b *Broker) getLeastBusyNode(command LockAvailableNode) *NodeWithState {
	epochState := b.phaseTracker.GetCurrentEpochState()
	if epochState.IsNilOrNotSynced() {
		logging.Error("getLeastBusyNode. Cannot get least busy node, epoch state is empty", types.Nodes)
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	// Build skip set
	skip := make(map[string]struct{}, len(command.SkipNodeIDs))
	for _, id := range command.SkipNodeIDs {
		if id != "" {
			skip[id] = struct{}{}
		}
	}

	ranked := command.SessionKey != "" || len(command.PrefixHashes) > 0
	var leastBusyNode *NodeWithState = nil
	var candidates []rankedNode
	for _, node := range b.nodes {
		if _, shouldSkip := skip[node.Node.Id]; shouldSkip {
			logging.Info("Node skipped by LockAvailableNode skip list", types.Nodes, "node_id", node.Node.Id)
			continue
		}
		// TODO: log some kind of a reason as to why the node is not available
		eligible, reason := b.nodeEligible(node, command.Model, epochState.LatestEpoch.EpochIndex, epochState.CurrentPhase)
		if !eligible {
			logging.Info("Node not available", types.Nodes, "node_id", node.Node.Id, "reason", reason)
			continue
		}
		if reason := nodeCapacityReason(node); reason != "" {
			logging.Info("Node not available", types.Nodes, "node_id", node.Node.Id, "reason", reason)
			continue
		}
		if leastBusyNode == nil || node.State.LockCount < leastBusyNode.State.LockCount {
			leastBusyNode = node
		}
		if ranked {
			var score uint64
			if command.SessionKey != "" {
				score = rendezvousScore(command.SessionKey, node.Node.Id)
			}
			candidates = append(candidates, rankedNode{node, node.prefixes.matchedPrefix(command.PrefixHashes), score})
		}
	}

	if !ranked || leastBusyNode == nil {
		return leastBusyNode
	}
	best := highestRankedWithinLead(candidates, leastBusyNode.State.LockCount+affinityMaxLead)
	if command.SessionKey == "" && best.matched == 0 {
		return leastBusyNode
	}
	return best.node
}

// affinityMaxLead is how many locks a key's chosen node may hold above the least busy node. Without
// it a hot key would fill one node up to MaxConcurrent (500 in shipped configs) while others idle.
const affinityMaxLead = 8

// maxPrefixHashes is the most hashes a request may carry, a longer list is ignored.
const maxPrefixHashes = 512

type rankedNode struct {
	node    *NodeWithState
	matched int
	score   uint64
}

// highestRankedWithinLead returns the best candidate whose lock count is at most maxLockCount: longest matched prefix, then highest score, then fewer locks, then smaller node id.
// Without a session key every score is 0. The least busy node is always a candidate, so the result is never nil.
func highestRankedWithinLead(candidates []rankedNode, maxLockCount int) *rankedNode {
	var best *rankedNode
	for i := range candidates {
		c := &candidates[i]
		if c.node.State.LockCount > maxLockCount {
			continue
		}
		if best == nil || outranks(c, best) {
			best = c
		}
	}
	return best
}

func outranks(a, b *rankedNode) bool {
	if a.matched != b.matched {
		return a.matched > b.matched
	}
	if a.score != b.score {
		return a.score > b.score
	}
	if a.node.State.LockCount != b.node.State.LockCount {
		return a.node.State.LockCount < b.node.State.LockCount
	}
	return a.node.Node.Id < b.node.Node.Id
}

// rendezvousScore ranks a node for a session key (highest random weight hashing). It is
// stateless, so the same key ranks the same eligible nodes the same way after a restart.
func rendezvousScore(sessionKey, nodeID string) uint64 {
	h := sha256.New()
	h.Write([]byte(sessionKey))
	h.Write([]byte{0})
	h.Write([]byte(nodeID))
	return binary.BigEndian.Uint64(h.Sum(nil))
}

type NodeNotAvailableReason = string

// nodeCapacityReason is empty when the node has a free lock slot.
func nodeCapacityReason(node *NodeWithState) NodeNotAvailableReason {
	if node.State.LockCount >= node.Node.MaxConcurrent {
		return fmt.Sprintf("Node is locked too many times: lockCount=%d, maxConcurrent=%d", node.State.LockCount, node.Node.MaxConcurrent)
	}
	return ""
}

// nodeEligible reports whether the node can serve the model now, ignoring its lock count.
func (b *Broker) nodeEligible(node *NodeWithState, neededModel string, currentEpoch uint64, currentPhase types.EpochPhase) (bool, NodeNotAvailableReason) {
	servesInferenceDuringValidation := node.State.ServesInferenceDuringValidation()
	if servesInferenceDuringValidation {
		logging.Info("nodeAvailable. Node can serve INFERENCE during PoC validation", types.Nodes, "nodeId", node.Node.Id, "intendedStatus", node.State.IntendedStatus, "PoCValidationInference", node.State.PoCValidationInference)
	}

	if node.State.IntendedStatus != types.HardwareNodeStatus_INFERENCE && !servesInferenceDuringValidation {
		return false, fmt.Sprintf("Node is not intended for INFERENCE at the moment: %s", node.State.IntendedStatus)
	}
	logging.Info("nodeAvailable. Node is intended for INFERENCE", types.Nodes, "nodeId", node.Node.Id, "intendedStatus", node.State.IntendedStatus)

	if node.State.CurrentStatus != types.HardwareNodeStatus_INFERENCE && !servesInferenceDuringValidation {
		return false, fmt.Sprintf("Node is not in INFERENCE state: %s", node.State.CurrentStatus)
	}
	logging.Info("nodeAvailable. Node is in INFERENCE state", types.Nodes, "nodeId", node.Node.Id)

	if node.State.ReconcileInfo != nil {
		return false, fmt.Sprintf("Node is currently reconciling: %s", node.State.ReconcileInfo.Status)
	}
	logging.Info("nodeAvailable. Node is not being reconciled, ReconcileInfo == nil", types.Nodes, "nodeId", node.Node.Id)

	// Check admin state using provided epoch and phase
	if !node.State.ShouldBeOperational(currentEpoch, currentPhase) {
		return false, fmt.Sprintf("Node is administratively disabled: currentEpoch=%v, currentPhase=%s, adminState = %v", currentEpoch, currentPhase, node.State.AdminState)
	}
	logging.Info("nodeAvailable. Node is not administratively enabled", types.Nodes, "nodeId", node.Node.Id, "adminState", node.State.AdminState)

	_, found := node.State.EpochModels[neededModel]
	if !found {
		logging.Info("Node does not have neededModel", types.Nodes, "node_id", node.Node.Id, "neededModel", neededModel)
		return false, fmt.Sprintf("Node does not have model %s", neededModel)
	} else {
		logging.Info("Node has neededModel", types.Nodes, "node_id", node.Node.Id, "neededModel", neededModel)
		return true, ""
	}
}

func (b *Broker) releaseNode(command ReleaseNode) {
	b.mu.Lock()
	node, ok := b.nodes[command.NodeId]
	released := false
	if ok {
		if node.State.RegistrationSeq != command.RegistrationSeq {
			logging.Info("Ignoring release for node. registration seq mismatch", types.Nodes,
				"node_id", command.NodeId,
				"release_registration_seq", command.RegistrationSeq,
				"current_registration_seq", node.State.RegistrationSeq)
		} else if node.State.LockCount <= 0 {
			logging.Info("Ignoring release for node. lock count already 0", types.Nodes,
				"node_id", command.NodeId)
		} else {
			node.State.LockCount--
			released = true
			if command.Outcome.IsSuccess() && len(command.PrefixHashes) > 0 {
				if node.prefixes == nil {
					node.prefixes = newPrefixIndex(b.prefixCapacity)
				}
				node.prefixes.add(command.PrefixHashes)
			}
		}
	}
	b.mu.Unlock()

	if !ok {
		command.Response <- false
		return
	}
	if released && !command.Outcome.IsSuccess() {
		logging.Error("Node failed", types.Nodes, "node_id", command.NodeId, "reason", command.Outcome.GetMessage())
	}
	if released {
		logging.Debug("Released node", types.Nodes, "node_id", command.NodeId)
	}
	command.Response <- released
}

var ErrNoNodesAvailable = errors.New("no nodes available for inference")

func LockNode[T any](
	b *Broker,
	model string,
	action func(node *Node) (T, error),
) (T, error) {
	var zero T

	nodeChan := make(chan *Node, 2)
	err := b.QueueMessage(LockAvailableNode{
		Model:    model,
		Response: nodeChan,
	})
	if err != nil {
		return zero, err
	}
	node := <-nodeChan
	if node == nil {
		return zero, ErrNoNodesAvailable
	}

	defer func() {
		queueError := b.QueueMessage(ReleaseNode{
			NodeId:          node.Id,
			RegistrationSeq: node.RegistrationSeq,
			Outcome:         InferenceSuccess{},
			Response:        make(chan bool, 2),
		})

		if queueError != nil {
			logging.Error("Error releasing node", types.Nodes, "error", queueError)
		}
	}()

	return action(node)
}

// FIXME: Should return a copy! To avoid modifying state outside of the broker
func (b *Broker) GetNodes() ([]NodeResponse, error) {
	command := NewGetNodesCommand()
	err := b.QueueMessage(command)
	if err != nil {
		return nil, err
	}
	nodes := <-command.Response

	if nodes == nil {
		return nil, errors.New("Error getting nodes")
	}
	logging.Debug("Got nodes", types.Nodes, "size", len(nodes))
	return nodes, nil
}

func (b *Broker) GetNodeByNodeNum(nodeNum uint64) (*Node, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, nodeWithState := range b.nodes {
		if nodeWithState.Node.NodeNum == nodeNum {
			return &nodeWithState.Node, true
		}
	}

	return nil, false
}

func (b *Broker) syncNodes() {
	resp, err := b.chainBridge.GetHardwareNodes()
	if err != nil {
		logging.Error("[sync nodes]. Error getting nodes", types.Nodes, "error", err)
		return
	}
	logging.Info("[sync nodes] Fetched chain nodes", types.Nodes, "size", len(resp.Nodes.HardwareNodes))

	chainNodesMap := make(map[string]*types.HardwareNode)
	for _, node := range resp.Nodes.HardwareNodes {
		chainNodesMap[node.LocalId] = node
	}

	b.mu.RLock()
	nodesCopy := make(map[string]*NodeWithState, len(b.nodes))
	for id, node := range b.nodes {
		nodesCopy[id] = node
	}
	b.mu.RUnlock()

	logging.Info("[sync nodes] Local nodes", types.Nodes, "size", len(nodesCopy))

	diff := b.calculateNodesDiff(chainNodesMap, nodesCopy)

	logging.Info("[sync nodes] Hardware diff computed", types.Nodes, "diff", diff)

	if len(diff.Removed) == 0 && len(diff.NewOrModified) == 0 {
		logging.Info("[sync nodes] No diff to submit", types.Nodes)
	} else {
		logging.Info("[sync nodes] Submitting diff", types.Nodes)
		if err = b.chainBridge.SubmitHardwareDiff(&diff); err != nil {
			logging.Error("[sync nodes] Error submitting diff", types.Nodes, "error", err)
		}
	}
}

func (b *Broker) calculateNodesDiff(chainNodesMap map[string]*types.HardwareNode, localNodes map[string]*NodeWithState) types.MsgSubmitHardwareDiff {
	var diff types.MsgSubmitHardwareDiff
	diff.Creator = b.participantInfo.GetAddress()

	for id, localNode := range localNodes {
		localHWNode := convertInferenceNodeToHardwareNode(localNode, b.supportedNodeModels(localNode.Node.Models))

		chainNode, exists := chainNodesMap[id]
		if !exists {
			delete(b.statusHold, id)
			diff.NewOrModified = append(diff.NewOrModified, localHWNode)
		} else if !areHardwareNodesEqual(localHWNode, chainNode) {
			if b.statusChangeSettled(id, localHWNode, chainNode) {
				diff.NewOrModified = append(diff.NewOrModified, localHWNode)
			}
		} else {
			delete(b.statusHold, id)
		}
	}
	for id := range b.statusHold {
		if _, ok := localNodes[id]; !ok {
			delete(b.statusHold, id)
		}
	}

	for id, chainNode := range chainNodesMap {
		if _, exists := localNodes[id]; !exists {
			diff.Removed = append(diff.Removed, chainNode)
		}
	}
	return diff
}

// statusChangeSettled reports whether a node that differs from its chain record should be
// submitted now: at once if anything besides status changed, else after hardwareStatusHoldSyncs.
func (b *Broker) statusChangeSettled(id string, local, chain *types.HardwareNode) bool {
	asChain := *local
	asChain.Status = chain.Status
	if !areHardwareNodesEqual(&asChain, chain) {
		delete(b.statusHold, id)
		return true
	}
	if b.statusHold == nil {
		b.statusHold = make(map[string]statusHold)
	}
	h := b.statusHold[id]
	if h.status != local.Status {
		h = statusHold{status: local.Status}
	}
	h.syncs++
	if h.syncs >= hardwareStatusHoldSyncs {
		delete(b.statusHold, id)
		return true
	}
	b.statusHold[id] = h
	return false
}

// convertInferenceNodeToHardwareNode converts a local InferenceNode into a HardwareNode.
func convertInferenceNodeToHardwareNode(in *NodeWithState, nodeModels map[string]ModelArgs) *types.HardwareNode {
	node := in.Node
	hardware := make([]*types.Hardware, 0, len(node.Hardware))
	for _, hw := range node.Hardware {
		hardware = append(hardware, &types.Hardware{
			Type:  hw.Type,
			Count: hw.Count,
		})
	}

	modelNames := make([]string, 0)
	for model := range nodeModels {
		modelNames = append(modelNames, model)
	}

	// sort models names to make sure they will be in same order every time
	sort.Strings(modelNames)

	return &types.HardwareNode{
		LocalId:  node.Id,
		Status:   in.State.CurrentStatus,
		Hardware: hardware,
		Models:   modelNames,
		Host:     node.Host,
		Port:     strconv.Itoa(node.PoCPort),
		Version:  in.State.MlNodeVersion,
	}
}

// areHardwareNodesEqual performs a field-by-field comparison between two HardwareNodes.
func areHardwareNodesEqual(a, b *types.HardwareNode) bool {
	// Compare each field that determines whether the node has changed.
	if a.LocalId != b.LocalId {
		return false
	}
	if a.Status != b.Status {
		return false
	}
	if len(a.Hardware) != len(b.Hardware) {
		return false
	}

	if !hardwareEquals(a, b) {
		return false
	}

	if a.Version != b.Version {
		return false
	}
	if a.Host != b.Host {
		return false
	}
	if a.Port != b.Port {
		return false
	}

	return true
}

func hardwareEquals(a *types.HardwareNode, b *types.HardwareNode) bool {
	if len(a.Models) != len(b.Models) {
		return false
	}

	aModels := make([]string, len(a.Models))
	bModels := make([]string, len(b.Models))
	copy(aModels, a.Models)
	copy(bModels, b.Models)
	sort.Strings(aModels)
	sort.Strings(bModels)

	for i := range aModels {
		if aModels[i] != bModels[i] {
			return false
		}
	}

	aHardware := make([]*types.Hardware, len(a.Hardware))
	bHardware := make([]*types.Hardware, len(b.Hardware))
	copy(aHardware, a.Hardware)
	copy(bHardware, b.Hardware)

	sort.Slice(aHardware, func(i, j int) bool {
		if aHardware[i].Type == aHardware[j].Type {
			return aHardware[i].Count < aHardware[j].Count
		}
		return aHardware[i].Type < aHardware[j].Type
	})
	sort.Slice(bHardware, func(i, j int) bool {
		if bHardware[i].Type == bHardware[j].Type {
			return bHardware[i].Count < bHardware[j].Count
		}
		return bHardware[i].Type < bHardware[j].Type
	})

	for i := range aHardware {
		if aHardware[i].Type != bHardware[i].Type || aHardware[i].Count != bHardware[i].Count {
			return false
		}
	}

	return true
}

type pocParams struct {
	startPoCBlockHeight int64
	startPoCBlockHash   string
	models              map[string]apiconfig.PoCModelConfigCache
	pocStrongerRng      bool
	scheme              types.PocScheme
	epochModelsOnly     bool
}

const reconciliationInterval = 30 * time.Second

// Timeouts for node health checks used in queryNodeStatus
const (
	nodeStatusRequestTimeout      = 5 * time.Second
	inferenceHealthRequestTimeout = 5 * time.Second
	// statusScanMinInterval enforces a minimal delay between consecutive full scans
	// in nodeStatusQueryWorker, covering both manual and timer triggers.
	statusScanMinInterval = 2 * time.Second
)

func (b *Broker) TriggerReconciliation() {
	select {
	case b.reconcileTrigger <- struct{}{}:
	default:
	}
}

func (b *Broker) reconcilerLoop() {
	ticker := time.NewTicker(reconciliationInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.reconcileTrigger:
			b.reconcileIfSynced("Reconciliation triggered manually")
		case <-ticker.C:
			b.reconcileIfSynced("Reconciliation triggered by timer")
			// Check for version changes and refresh clients if needed
			b.checkAndRefreshClientsIfNeeded()
			b.evictExpiredLocks()
		}
	}
}

type VersionHealthReport struct {
	IsAlive bool   `json:"is_alive"`
	Error   string `json:"error,omitempty"`
}

func (b *Broker) CheckVersionHealth(version string) map[string]VersionHealthReport {
	b.mu.RLock()
	nodeIds := make([]string, 0, len(b.nodes))
	for nodeId := range b.nodes {
		nodeIds = append(nodeIds, nodeId)
	}
	b.mu.RUnlock()

	reports := make(map[string]VersionHealthReport)
	var wg sync.WaitGroup
	var reportsMu sync.Mutex

	for _, nodeId := range nodeIds {
		wg.Add(1)
		go func(nodeId string) {
			defer wg.Done()
			worker, exists := b.nodeWorkGroup.GetWorker(nodeId)
			report := VersionHealthReport{}

			if !exists {
				report.Error = "worker not found"
			} else {
				alive, err := worker.CheckClientVersionAlive(version, b.mlNodeClientFactory)
				report.IsAlive = alive
				if err != nil {
					report.Error = err.Error()
				}
			}

			reportsMu.Lock()
			reports[nodeId] = report
			reportsMu.Unlock()
		}(nodeId)
	}

	wg.Wait()
	return reports
}

// checkAndRefreshClientsIfNeeded checks if the MLNode version has changed and refreshes all clients if needed
func (b *Broker) checkAndRefreshClientsIfNeeded() {
	if b.configManager.ShouldRefreshClients() {
		currentVersion := b.configManager.GetCurrentNodeVersion()
		lastUsedVersion := b.configManager.GetLastUsedVersion()

		logging.Info("MLNode version change detected - immediately refreshing all clients", types.Nodes,
			"oldVersion", lastUsedVersion, "newVersion", currentVersion)

		// Immediately refresh all worker clients (no queuing delay)
		b.mu.RLock()
		workerIds := make([]string, 0, len(b.nodes))
		for nodeId := range b.nodes {
			workerIds = append(workerIds, nodeId)
		}
		b.mu.RUnlock()

		// Immediately refresh all workers
		refreshedCount := 0
		for _, nodeId := range workerIds {
			worker, exists := b.nodeWorkGroup.GetWorker(nodeId)
			if exists {
				worker.RefreshClientImmediate(lastUsedVersion, currentVersion)
				refreshedCount++
			}
		}

		logging.Info("Immediately refreshed all MLNode clients", types.Nodes,
			"oldVersion", lastUsedVersion, "newVersion", currentVersion, "count", refreshedCount)

		// Update last used version (fire and forget - if this fails, we'll retry next cycle)
		if err := b.configManager.SetLastUsedVersion(currentVersion); err != nil {
			logging.Warn("Failed to update last used version", types.Config, "error", err)
		}
	} else {
		// Ensure lastUsedVersion is set if it's empty (first time initialization)
		if b.configManager.GetLastUsedVersion() == "" {
			currentVersion := b.configManager.GetCurrentNodeVersion()
			if currentVersion != "" {
				if err := b.configManager.SetLastUsedVersion(currentVersion); err != nil {
					logging.Warn("Failed to initialize last used version", types.Config, "error", err)
				}
			}
		}
	}
	upgradeVersion := b.configManager.GetUpgradePlan().NodeVersion
	if upgradeVersion != "" {
		reports := b.CheckVersionHealth(upgradeVersion)
		for nodeId, report := range reports {
			if report.Error != "" {
				logging.Warn("Failed to check MLNode version in upgrade plan", types.Nodes, "node_id", nodeId, "error", report.Error)
			} else if !report.IsAlive {
				logging.Warn("MLNode version in upgrade plan is not alive", types.Nodes, "node_id", nodeId)
			} else {
				logging.Debug("MLNode version in upgrade plan is alive", types.Nodes, "node_id", nodeId)
			}
		}
	}
}

func (b *Broker) reconcileIfSynced(triggerMsg string) {
	epochPhaseInfo := b.phaseTracker.GetCurrentEpochState()
	if epochPhaseInfo.IsNilOrNotSynced() {
		logging.Warn("Reconciliation triggered while epoch phase info is not synced. Skipping", types.Nodes)
		return
	}

	logging.Info(triggerMsg, types.Nodes, "blockHeight", epochPhaseInfo.CurrentBlock.Height)
	b.reconcile(*epochPhaseInfo)
}

func (b *Broker) reconcile(epochState chainphase.EpochState) {
	blockHeight := epochState.CurrentBlock.Height
	if err := b.preparePoCNodeNumberingRollout(context.Background(), &epochState); err != nil {
		logging.Error("Cannot prepare PoC node numbering rollout", types.PoC, "error", err, "blockHeight", blockHeight)
	}

	// Phase 1: Cancel outdated tasks
	type capturedCancel struct {
		fn  func()
		seq uint64
	}
	nodesToCancel := make(map[string]capturedCancel)
	b.mu.RLock()
	for id, node := range b.nodes {
		if node.State.ReconcileInfo != nil &&
			(node.State.ReconcileInfo.Status != node.State.IntendedStatus ||
				node.State.ReconcileInfo.PocStatus != node.State.PocIntendedStatus) {
			if node.State.cancelInFlightTask != nil {
				nodesToCancel[id] = capturedCancel{
					fn:  node.State.cancelInFlightTask,
					seq: node.State.RegistrationSeq,
				}
			}
		}
	}
	b.mu.RUnlock()

	for id, captured := range nodesToCancel {
		logging.Info("Cancelling outdated task for node", types.Nodes, "node_id", id, "blockHeight", blockHeight)
		captured.fn()
		b.clearReconcileIfSeq(id, captured.seq)
	}

	nodesToDispatch := make(map[string]*NodeWithState)
	now := time.Now()
	b.mu.RLock()
	for id, node := range b.nodes {
		isStable := node.State.ReconcileInfo == nil
		if !isStable {
			continue
		}

		// Condition: The primary or PoC intended state does not match the current state.
		if node.State.IntendedStatus != node.State.CurrentStatus ||
			node.State.PocIntendedStatus != node.State.PocCurrentStatus ||
			deploymentUpdateReady(node, now) ||
			challengeGenerateNeedsDispatch(node, epochState) {
			nodeCopy := *node
			nodesToDispatch[id] = &nodeCopy
		}
	}
	b.mu.RUnlock()

	if b.afterSnapshot != nil {
		b.afterSnapshot()
	}

	currentPoCParams, pocParamsErr := b.prefetchPocParams(epochState, nodesToDispatch, blockHeight)

	for id, node := range nodesToDispatch {
		capturedSeq := node.State.RegistrationSeq
		// Re-check conditions under write lock to prevent races
		b.mu.Lock()
		currentNode, ok := b.nodes[id]
		if !ok ||
			!sameRegistration(currentNode, capturedSeq) ||
			(currentNode.State.IntendedStatus == currentNode.State.CurrentStatus &&
				(currentNode.State.CurrentStatus != types.HardwareNodeStatus_POC || currentNode.State.PocIntendedStatus == currentNode.State.PocCurrentStatus) &&
				!deploymentUpdateReady(currentNode, time.Now()) &&
				!challengeGenerateNeedsDispatch(currentNode, epochState)) ||
			currentNode.State.ReconcileInfo != nil {
			b.mu.Unlock()
			continue
		}

		ctx, cancel := context.WithCancel(context.Background())
		intendedStatusCopy := currentNode.State.IntendedStatus
		pocIntendedStatusCopy := currentNode.State.PocIntendedStatus
		currentNode.State.DeploymentGeneration++
		generation := currentNode.State.DeploymentGeneration
		currentNode.State.ReconcileInfo = &ReconcileInfo{
			Status:     intendedStatusCopy,
			PocStatus:  pocIntendedStatusCopy,
			Generation: generation,
		}
		currentNode.State.cancelInFlightTask = cancel
		stateForCmd := currentNode.State
		modelsForCmd := currentNode.Node.Models

		worker, exists := b.nodeWorkGroup.GetWorker(id)
		b.mu.Unlock()

		if !exists {
			logging.Error("Worker not found for reconciliation", types.Nodes, "node_id", id, "blockHeight", blockHeight)
			cancel()
			b.clearReconcileIfSeq(id, capturedSeq)
			continue
		}

		// Retain global numbering for the first stage after installing the hotfix.
		totalNumNodes := b.curMaxNodesNum.Load() + 1
		// Create and dispatch the command from the node that passed the seq check,
		// not the pre-recheck snapshot (that snapshot can be a deleted registration).
		cmd := b.getCommandForState(
			id,
			&stateForCmd,
			modelsForCmd,
			currentPoCParams,
			pocParamsErr,
			int(totalNumNodes),
			epochState.ActiveConfirmationPoCEvent,
		)
		if start, ok := cmd.(StartPoCNodeCommandV2); ok && !start.WindDown {
			if err := b.assignPoCNodeNumber(ctx, id, currentPoCParams, &start); err != nil {
				if errors.Is(err, errPoCNodeNumberRolloutStage) {
					logging.Info("Deferring PoC start during node-numbering rollout stage", types.PoC,
						"node_id", id, "height", currentPoCParams.startPoCBlockHeight)
					cancel()
					b.clearReconcileIfSeq(id, capturedSeq)
					continue
				}
				logging.Error("Cannot allocate PoC node number", types.PoC, "node_id", id, "error", err)
				cancel()
				b.clearReconcileIfSeq(id, capturedSeq)
				continue
			}
			cmd = start
		}
		if cmd != nil {
			logging.Info("Dispatching reconciliation command", types.Nodes,
				"node_id", id, "target_status", stateForCmd.IntendedStatus, "target_poc_status", stateForCmd.PocIntendedStatus, "blockHeight", blockHeight)
			if !worker.submit(ctx, cmd, generation) {
				logging.Error("Failed to submit reconciliation command", types.Nodes, "node_id", id, "blockHeight", blockHeight)
				cancel()
				b.clearReconcileIfSeq(id, capturedSeq)
			}
		} else {
			logging.Info("No valid command for reconciliation, cleaning up", types.Nodes, "node_id", id)
			cancel()
			b.clearReconcileIfSeq(id, capturedSeq)
		}
	}
}

func (b *Broker) clearReconcileIfSeq(nodeId string, seq uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if node, ok := b.nodes[nodeId]; ok && sameRegistration(node, seq) {
		node.State.ReconcileInfo = nil
		node.State.cancelInFlightTask = nil
	}
}

func sameRegistration(node *NodeWithState, seq uint64) bool {
	return node != nil && node.State.RegistrationSeq == seq
}

func deploymentUpdateReady(node *NodeWithState, now time.Time) bool {
	return node.State.DeploymentUpdatePending &&
		node.State.IntendedStatus == types.HardwareNodeStatus_INFERENCE &&
		(node.State.DeploymentRetryAfter.IsZero() || !node.State.DeploymentRetryAfter.After(now))
}

func (b *Broker) prefetchPocParams(epochState chainphase.EpochState, nodesToDispatch map[string]*NodeWithState, blockHeight int64) (*pocParams, error) {
	needsPocParams := false
	for _, node := range nodesToDispatch {
		if node.State.IntendedStatus == types.HardwareNodeStatus_POC {
			if node.State.PocIntendedStatus == PocStatusGenerating || node.State.PocIntendedStatus == PocStatusValidating {
				needsPocParams = true
			}
		}
	}

	if needsPocParams {
		if ch := overlayGeneratingChallengeWork(&epochState); ch != nil {
			params := &pocParams{
				startPoCBlockHeight: ch.StartHeight(),
				startPoCBlockHash:   hexEncodeSeed(ch.Seed()),
				epochModelsOnly:     true,
			}
			recipe, err := b.EpochRecipe(ch.Challenge.EpochIndex)
			if err != nil {
				return nil, err
			}
			applyStageRecipe(params, recipe)
			return params, nil
		}

		// CONFIRMATION PoC - use hash from event (populated by chain at generation_start_height)
		if epochState.CurrentPhase == types.InferencePhase && epochState.ActiveConfirmationPoCEvent != nil {
			event := epochState.ActiveConfirmationPoCEvent
			params := &pocParams{
				startPoCBlockHeight: event.TriggerHeight,
				startPoCBlockHash:   event.PocSeedBlockHash,
				epochModelsOnly:     true,
			}
			if err := b.applyFrozenRecipe(params); err != nil {
				logging.Error("Failed to load frozen confirmation PoC recipe", types.PoC, "error", err, "height", event.TriggerHeight)
				return nil, err
			}
			return params, nil
		}

		// REGULAR PoC - query hash as usual
		currentPoCParams, pocParamsErr := b.queryCurrentPoCParams(epochState.LatestEpoch.PocStartBlockHeight)
		if pocParamsErr != nil {
			logging.Error("Failed to query PoC Generation parameters, skipping PoC reconciliation", types.Nodes, "error", pocParamsErr, "blockHeight", blockHeight)
		}
		return currentPoCParams, pocParamsErr
	} else {
		return nil, nil
	}
}

func (b *Broker) resolvePoCModelForNode(
	nodeState *NodeState,
	nodeModels map[string]ModelArgs,
	params *pocParams,
) (apiconfig.PoCModelConfigCache, bool) {
	return resolvePoCModelForNodeWithFilter(nodeState, nodeModels, params, b.pocModelFilter(params))
}

func resolvePoCModelForNodeWithFilter(
	nodeState *NodeState,
	nodeModels map[string]ModelArgs,
	params *pocParams,
	allowed map[string]bool,
) (apiconfig.PoCModelConfigCache, bool) {
	if nodeState == nil || params == nil || len(params.models) == 0 {
		return apiconfig.PoCModelConfigCache{}, false
	}

	if len(nodeState.EpochMLNodes) == 1 {
		for modelID := range nodeState.EpochMLNodes {
			if allowed != nil && !allowed[modelID] {
				return apiconfig.PoCModelConfigCache{}, false
			}
			modelConfig, ok := params.models[modelID]
			if ok {
				return modelConfig, true
			}
		}
		return apiconfig.PoCModelConfigCache{}, false
	}

	if len(nodeState.EpochMLNodes) > 1 {
		return apiconfig.PoCModelConfigCache{}, false
	}
	if params.epochModelsOnly && allowed == nil {
		return apiconfig.PoCModelConfigCache{}, false
	}

	modelIDs := make([]string, 0, len(nodeModels))
	for modelID := range nodeModels {
		modelIDs = append(modelIDs, modelID)
	}
	slices.Sort(modelIDs)
	for _, modelID := range modelIDs {
		if allowed != nil && !allowed[modelID] {
			continue
		}
		modelConfig, ok := params.models[modelID]
		if ok {
			return modelConfig, true
		}
	}
	return apiconfig.PoCModelConfigCache{}, false
}

func (b *Broker) pocModelFilter(params *pocParams) map[string]bool {
	if !params.epochModelsOnly {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.ownEpochModels
}

func filterNodeModelsByPoCParams(nodeModels map[string]ModelArgs, pocParams apiconfig.PoCParamsCache) map[string]ModelArgs {
	if len(nodeModels) == 0 || len(pocParams.Models) == 0 {
		return nodeModels
	}

	filtered := make(map[string]ModelArgs, len(nodeModels))
	for modelID, modelArgs := range nodeModels {
		if _, ok := pocParams.GetModelConfig(modelID); ok {
			filtered[modelID] = modelArgs
		}
	}
	return filtered
}

func (b *Broker) supportedNodeModels(nodeModels map[string]ModelArgs) map[string]ModelArgs {
	if b == nil || b.configManager == nil {
		return nodeModels
	}
	return filterNodeModelsByPoCParams(nodeModels, b.configManager.GetPoCParams())
}

func (b *Broker) resolveSupportedNodeModelID(epochMLNodes map[string]types.MLNodeInfo, nodeModels map[string]ModelArgs) (string, bool) {
	if len(epochMLNodes) == 1 {
		// Chain assignment is authoritative; do not PoC-filter it away.
		return ResolveNodeModelID(epochMLNodes, nodeModels)
	}
	return ResolveNodeModelID(epochMLNodes, b.supportedNodeModels(nodeModels))
}

func ResolveNodeModelID(epochMLNodes map[string]types.MLNodeInfo, nodeModels map[string]ModelArgs) (string, bool) {
	if len(epochMLNodes) == 1 {
		for modelID := range epochMLNodes {
			if _, supported := nodeModels[modelID]; !supported {
				return "", false
			}
			return modelID, true
		}
	}
	if len(epochMLNodes) > 1 {
		return "", false
	}
	// Fresh node, no epoch assignment -- fallback to first model supported by this node.
	// Used by inference deployment and model-check paths.
	modelIDs := make([]string, 0, len(nodeModels))
	for modelID := range nodeModels {
		modelIDs = append(modelIDs, modelID)
	}
	slices.Sort(modelIDs)
	if len(modelIDs) == 0 {
		return "", false
	}
	return modelIDs[0], true
}

func (b *Broker) getCommandForState(
	nodeId string,
	nodeState *NodeState,
	nodeModels map[string]ModelArgs,
	pocGenParams *pocParams,
	pocGenErr error,
	totalNodes int,
	confirmationEvent *types.ConfirmationPoCEvent,
) NodeWorkerCommand {
	switch nodeState.IntendedStatus {
	case types.HardwareNodeStatus_INFERENCE:
		return InferenceUpNodeCommand{}
	case types.HardwareNodeStatus_POC:
		switch nodeState.PocIntendedStatus {
		case PocStatusGenerating:
			if pocGenParams != nil && pocGenParams.startPoCBlockHeight > 0 {
				modelConfig, ok := b.resolvePoCModelForNode(nodeState, nodeModels, pocGenParams)
				if !ok {
					logging.Warn("Skipping PoC scheduling without resolvable model", types.PoC, "node_id", nodeId)
					return nil
				}
				windDown := false
				if b.phaseTracker != nil {
					windDown = overlayInCommitLead(b.phaseTracker.GetCurrentEpochState())
				}
				return StartPoCNodeCommandV2{
					BlockHeight:          pocGenParams.startPoCBlockHeight,
					BlockHash:            pocGenParams.startPoCBlockHash,
					PubKey:               b.participantInfo.GetPubKey(),
					CallbackUrl:          mlnodeclient.PoCCallbackBase(b.callbackUrl, pocGenParams.scheme),
					TotalNodes:           totalNodes,
					Model:                modelConfig.ModelId,
					SeqLen:               modelConfig.SeqLen,
					PocStrongerRng:       pocGenParams.pocStrongerRng,
					DecodeSteps:          modelConfig.DecodeSteps,
					Scheme:               pocGenParams.scheme,
					WindDown:             windDown,
					LastPocV2BlockHeight: nodeState.LastPocV2BlockHeight,
					LastPocV2BlockHash:   nodeState.LastPocV2BlockHash,
				}
			}
			logging.Error("Cannot create StartPoCNodeCommand: missing PoC parameters", types.Nodes, "error", pocGenErr)
			return nil
		case PocStatusValidating:
			return TransitionPoCToValidatingCommandV2{}
		default:
			return nil // No action for other phases if status is POC
		}
	case types.HardwareNodeStatus_STOPPED:
		return StopNodeCommand{}
	default:
		logging.Info("Reconciliation for state not yet implemented", types.Nodes,
			"intended_state", nodeState.IntendedStatus.String())
		return nil
	}
}

func (b *Broker) queryCurrentPoCParams(epochPoCStartHeight int64) (*pocParams, error) {
	hash, err := b.chainBridge.GetBlockHash(epochPoCStartHeight)
	if err != nil {
		logging.Error("Failed to query PoC start block hash", types.Nodes, "height", epochPoCStartHeight, "error", err)
		return nil, err
	}

	params := &pocParams{
		startPoCBlockHeight: epochPoCStartHeight,
		startPoCBlockHash:   hash,
	}
	if err := b.applyFrozenRecipe(params); err != nil {
		return nil, err
	}
	return params, nil
}

func stagePromptAndSteps(model *types.PoCModelConfig, scheme types.PocScheme) (int64, int64) {
	if block, ok := model.SchemeParams(scheme); ok && block != nil {
		if scheme == types.PocScheme_POC_SCHEME_DECODE {
			return block.SeqLen, block.DecodeSteps
		}
		return block.SeqLen, 0
	}
	if scheme == types.PocScheme_POC_SCHEME_DECODE {
		return 0, 0
	}
	return model.SeqLen, 0
}

func applyStageRecipe(params *pocParams, recipe *types.PocStageRecipe) {
	params.scheme = recipe.Scheme
	params.pocStrongerRng = recipe.PocStrongerRngEnabled
	params.models = make(map[string]apiconfig.PoCModelConfigCache, len(recipe.Models))
	for _, modelConfig := range recipe.Models {
		if modelConfig == nil {
			continue
		}
		seqLen, decodeSteps := stagePromptAndSteps(modelConfig, recipe.Scheme)
		params.models[modelConfig.ModelId] = apiconfig.PoCModelConfigCache{
			ModelId:     modelConfig.ModelId,
			SeqLen:      seqLen,
			DecodeSteps: decodeSteps,
		}
	}
}

func (b *Broker) applyFrozenRecipe(params *pocParams) error {
	recipe, err := b.StageRecipe(params.startPoCBlockHeight)
	if err != nil {
		return err
	}
	applyStageRecipe(params, recipe)
	return nil
}

func nodeStatusQueryWorker(broker *Broker) {
	checkInterval := 60 * time.Second
	// Track when an actual scan starts to enforce a minimal interval between scans
	var lastScanStart time.Time
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		bypassDebounce := false
		select {
		case <-ticker.C:
			logging.Debug("nodeStatusQueryWorker triggered by ticker", types.Nodes)
		case sig := <-broker.statusQueryTrigger:
			logging.Debug("nodeStatusQueryWorker triggered manually", types.Nodes)
			bypassDebounce = sig.BypassDebounce
		}

		// Enforce minimal interval between scans unless bypass requested
		if !bypassDebounce && !lastScanStart.IsZero() {
			elapsed := time.Since(lastScanStart)
			if elapsed < statusScanMinInterval {
				logging.Debug("nodeStatusQueryWorker skipping scan due to min interval", types.Nodes, "elapsed", elapsed)
				continue
			}
		}
		// Mark the start of an actual scan
		lastScanStart = time.Now()

		nodes, err := broker.GetNodes()
		if err != nil {
			logging.Error("nodeStatusQueryWorker. Failed to get nodes for status query", types.Nodes, "error", err)
			continue
		}

		statusUpdates := make([]StatusUpdate, 0)

		for _, nodeResp := range nodes {
			// Only check nodes that are UNKNOWN or haven't been checked in a while.
			sinceLastStatusCheck := time.Since(nodeResp.State.StatusTimestamp)
			if nodeResp.State.CurrentStatus != types.HardwareNodeStatus_UNKNOWN && sinceLastStatusCheck < checkInterval {
				logging.Info("nodeStatusQueryWorker skipping status query for node", types.Nodes,
					"nodeId", nodeResp.Node.Id,
					"currentStatus", nodeResp.State.CurrentStatus.String(),
					"sinceLastStatusCheck", sinceLastStatusCheck)
				continue
			}

			queryStatusResult, err := broker.queryNodeStatus(nodeResp.Node, nodeResp.State)
			timestamp := time.Now()
			if err != nil {
				logging.Error("nodeStatusQueryWorker. Failed to queue status query command", types.Nodes,
					"nodeId", nodeResp.Node.Id, "error", err)
				continue
			}

			if queryStatusResult.PrevStatus != queryStatusResult.CurrentStatus {
				logging.Info("nodeStatusQueryWorker. Node status changed", types.Nodes,
					"nodeId", nodeResp.Node.Id,
					"prevStatus", queryStatusResult.PrevStatus.String(),
					"currentStatus", queryStatusResult.CurrentStatus.String())
			}

			if queryStatusResult.PrevStatus != queryStatusResult.CurrentStatus ||
				nodeResp.State.MlNodeVersion != queryStatusResult.MlNodeVersion ||
				nodeResp.State.PoCValidationInference != queryStatusResult.PoCValidationInference {
				statusUpdates = append(statusUpdates, StatusUpdate{
					NodeId:                 nodeResp.Node.Id,
					RegistrationSeq:        nodeResp.State.RegistrationSeq,
					PrevStatus:             queryStatusResult.PrevStatus,
					NewStatus:              queryStatusResult.CurrentStatus,
					Timestamp:              timestamp,
					MlNodeVersion:          queryStatusResult.MlNodeVersion,
					PoCValidationInference: queryStatusResult.PoCValidationInference,
				})
			}
		}

		if len(statusUpdates) > 0 {
			err = broker.QueueMessage(NewSetNodesActualStatusCommand(statusUpdates))
			logging.Info("nodeStatusQueryWorker. Queued status updates submitted", types.Nodes,
				"len(statusUpdates)", len(statusUpdates))
			if err != nil {
				logging.Error("nodeStatusQueryWorker. Failed to queue status update command", types.Nodes, "error", err)
				continue
			}
		}
	}
}

type statusQueryResult struct {
	PrevStatus             types.HardwareNodeStatus
	CurrentStatus          types.HardwareNodeStatus
	MlNodeVersion          string
	PoCValidationInference bool
}

// Pass by value, because this is supposed to be a readonly function
func (b *Broker) queryNodeStatus(node Node, state NodeState) (*statusQueryResult, error) {
	client := b.NewNodeClient(&node)

	ctx, cancel := context.WithTimeout(context.Background(), nodeStatusRequestTimeout)
	defer cancel()
	status, err := client.NodeState(ctx)

	nodeId := node.Id
	prevStatus := state.CurrentStatus
	var currentStatus types.HardwareNodeStatus
	mlNodeVersion := state.MlNodeVersion
	pocValidationInference := false
	if err != nil {
		logging.Error("queryNodeStatus. Failed to query node status. Assuming currentStatus = FAILED", types.Nodes,
			"nodeId", nodeId, "error", err)
		currentStatus = types.HardwareNodeStatus_FAILED
	} else {
		currentStatus = toStatus(*status)
		mlNodeVersion = status.Version
		pocValidationInference = status.PoCValidationInference
	}

	logging.Info("queryNodeStatus. Queried node status", types.Nodes, "nodeId", nodeId, "currentStatus", currentStatus.String(), "prevStatus", prevStatus.String())

	if currentStatus == types.HardwareNodeStatus_INFERENCE {
		// Check if PoC V2 is running inside inference (V2 runs within vLLM)
		pctx, pcancel := context.WithTimeout(context.Background(), nodeStatusRequestTimeout)
		defer pcancel()
		if pocStatus, err := client.GetPowStatusV2(pctx); err != nil {
			logging.Debug("queryNodeStatus. GetPowStatusV2 failed", types.Nodes, "nodeId", nodeId, "error", err)
		} else if pocStatus != nil && (pocStatus.Status == "GENERATING" || pocStatus.Status == "VALIDATING") {
			logging.Debug("queryNodeStatus. PoC V2 running inside inference, reporting POC status",
				types.Nodes, "nodeId", nodeId, "pocStatus", pocStatus.Status)
			currentStatus = types.HardwareNodeStatus_POC
		}
		// Health check only if still INFERENCE (not overridden to POC)
		if currentStatus == types.HardwareNodeStatus_INFERENCE {
			hctx, hcancel := context.WithTimeout(context.Background(), inferenceHealthRequestTimeout)
			defer hcancel()
			ok, err := client.InferenceHealth(hctx)
			if !ok || err != nil {
				currentStatus = types.HardwareNodeStatus_FAILED
				logging.Info("queryNodeStatus. Node inference health check failed", types.Nodes, "nodeId", nodeId, "currentStatus", currentStatus.String(), "prevStatus", prevStatus.String(), "err", err)
			}
		}
		// Model check only if still INFERENCE (healthy)
		if currentStatus == types.HardwareNodeStatus_INFERENCE {
			expectedModel, ok := b.resolveSupportedNodeModelID(state.EpochMLNodes, node.Models)
			if ok && expectedModel != "" {
				deployment := b.ResolveModelDeployment(
					types.Model{Id: expectedModel},
					node.Models[expectedModel],
				)
				if model, exists := state.EpochModels[expectedModel]; exists {
					deployment = b.ResolveModelDeployment(model, node.Models[expectedModel])
				}
				if !state.DeploymentUpdatePending &&
					status.LoadedModel != "" &&
					status.LoadedModel != deployment.LoadModel {
					currentStatus = types.HardwareNodeStatus_FAILED
					logging.Info("queryNodeStatus. Loaded model source mismatch detected", types.Nodes,
						"nodeId", nodeId, "loaded", status.LoadedModel, "expected", deployment.LoadModel)
				}
				mctx, mcancel := context.WithTimeout(context.Background(), nodeStatusRequestTimeout)
				defer mcancel()
				if loadedModels, err := client.GetLoadedModels(mctx); err != nil {
					logging.Debug("queryNodeStatus. GetLoadedModels failed", types.Nodes, "nodeId", nodeId, "error", err)
				} else if len(loadedModels) > 0 && !loadedModelsContain(loadedModels, deployment.GovernanceID) {
					currentStatus = types.HardwareNodeStatus_FAILED
					logging.Info("queryNodeStatus. Served model mismatch detected", types.Nodes,
						"nodeId", nodeId, "loaded", loadedModels, "expected", deployment.GovernanceID)
				}
			}
		}
	}

	return &statusQueryResult{
		PrevStatus:             prevStatus,
		CurrentStatus:          currentStatus,
		MlNodeVersion:          mlNodeVersion,
		PoCValidationInference: pocValidationInference,
	}, nil
}

func toStatus(response mlnodeclient.StateResponse) types.HardwareNodeStatus {
	switch response.State {
	case mlnodeclient.MlNodeState_POW:
		return types.HardwareNodeStatus_POC
	case mlnodeclient.MlNodeState_INFERENCE:
		return types.HardwareNodeStatus_INFERENCE
	case mlnodeclient.MlNodeState_STOPPED:
		return types.HardwareNodeStatus_STOPPED
	default:
		return types.HardwareNodeStatus_UNKNOWN
	}
}

// UpdateNodeWithEpochData queries the current epoch group data from the chain
// and populates the NodeState with the epoch-specific model and MLNode info.
// It only performs the update if the epoch index or phase has changed.
func (b *Broker) UpdateNodeWithEpochData(epochState *chainphase.EpochState) error {
	if epochState.LatestEpoch.EpochIndex <= b.lastEpochIndex && epochState.CurrentPhase == b.lastEpochPhase {
		return nil // No change, no need to update
	}

	logging.Info("Epoch or phase change detected, updating node data with epoch info.", types.Nodes,
		"old_epoch", b.lastEpochIndex, "new_epoch", epochState.LatestEpoch.EpochIndex,
		"old_phase", b.lastEpochPhase, "new_phase", epochState.CurrentPhase)

	// 1. Get the parent epoch group to find all subgroup models
	parentGroupResp, err := b.chainBridge.GetEpochGroupDataByModelId(epochState.LatestEpoch.EpochIndex, "")
	if err != nil {
		logging.Error("Failed to get parent epoch group", types.Nodes, "error", err)
		return err
	}
	if parentGroupResp == nil {
		logging.Error("Parent epoch group data is nil", types.Nodes, "epoch_index", epochState.LatestEpoch.EpochIndex, "epoch_poc_start_block_height", epochState.LatestEpoch.PocStartBlockHeight, "epoch_group_data_poc_start_block_height")
		return nil
	}
	if len(parentGroupResp.EpochGroupData.SubGroupModels) == 0 || parentGroupResp.EpochGroupData.TotalWeight == 0 {
		logging.Warn("Parent epoch group SubGroupModels are empty", types.Nodes, "epoch_index", epochState.LatestEpoch.EpochIndex, "epoch_poc_start_block_height", epochState.LatestEpoch.PocStartBlockHeight, "epoch_group_data_poc_start_block_height", parentGroupResp.EpochGroupData.PocStartBlockHeight)
		return nil
	}

	parentEpochData := parentGroupResp.GetEpochGroupData()

	b.clearNodeEpochData()

	// 2. Track which nodes are found in epoch data
	nodesInEpoch := make(map[string]bool)
	ownModels := make(map[string]bool)
	ownModelsComplete := true

	// 3. Iterate through each model subgroup
	for _, modelId := range parentEpochData.SubGroupModels {
		subgroupResp, err := b.chainBridge.GetEpochGroupDataByModelId(parentEpochData.EpochIndex, modelId)
		if err != nil {
			logging.Error("Failed to get subgroup epoch data", types.Nodes, "model_id", modelId, "error", err)
			ownModelsComplete = false
			continue
		}
		if subgroupResp == nil {
			logging.Warn("Subgroup epoch data response is nil", types.Nodes, "model_id", modelId)
			ownModelsComplete = false
			continue
		}

		subgroup := subgroupResp.EpochGroupData
		if subgroup.ModelSnapshot == nil {
			logging.Error("ModelSnapshot is nil in subgroup", types.Nodes, "model_id", modelId)
			ownModelsComplete = false
			continue
		}

		// 4. Iterate through participants in the subgroup
		for _, weightInfo := range subgroup.ValidationWeights {
			// Check if the participant is the one this broker is managing
			if strings.EqualFold(weightInfo.MemberAddress, b.participantInfo.GetAddress()) {
				ownModels[modelId] = true
				// 5. Iterate through the ML nodes for this participant in the epoch data
				b.UpdateNodeEpochData(weightInfo.MlNodes, modelId, *subgroup.ModelSnapshot)
				// Mark these nodes as found in epoch
				for _, mlNodeInfo := range weightInfo.MlNodes {
					nodesInEpoch[mlNodeInfo.NodeId] = true
				}
			}
		}
	}

	if ownModelsComplete {
		b.mu.Lock()
		b.ownEpochModels = ownModels
		b.mu.Unlock()
	}

	// 6. Populate governance models for nodes not in epoch data (disabled nodes)
	b.mu.RLock()
	nodeIds := make([]string, 0, len(b.nodes))
	for nodeId := range b.nodes {
		if !nodesInEpoch[nodeId] {
			nodeIds = append(nodeIds, nodeId)
		}
	}
	b.mu.RUnlock()

	for _, nodeId := range nodeIds {
		if err := b.populateNodeWithConfiguredModel(nodeId); err != nil {
			logging.Warn("Failed to populate configured model for node not in epoch", types.Nodes, "node_id", nodeId, "error", err)
		}
	}

	if ownModelsComplete {
		b.lastEpochIndex = epochState.LatestEpoch.EpochIndex
		b.lastEpochPhase = epochState.CurrentPhase
	}
	b.mu.RLock()
	allNodeIDs := make([]string, 0, len(b.nodes))
	for nodeID := range b.nodes {
		allNodeIDs = append(allNodeIDs, nodeID)
	}
	b.mu.RUnlock()
	for _, nodeID := range allNodeIDs {
		b.refreshDeploymentUpdatePendingFromApplied(nodeID)
	}

	return nil
}

func (b *Broker) clearNodeEpochData() {
	b.mu.Lock()
	defer b.mu.Unlock()

	logging.Info("Clearing node epoch data", types.Nodes)
	b.ownEpochModels = nil
	for _, node := range b.nodes {
		node.State.EpochModels = make(map[string]types.Model)
		node.State.EpochMLNodes = make(map[string]types.MLNodeInfo)
		node.State.PreservedModels = make(map[string]bool)
	}
}

func (b *Broker) clearSingleNodeEpochData(nodeId string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	node, ok := b.nodes[nodeId]
	if !ok {
		return
	}
	node.State.EpochModels = make(map[string]types.Model)
	node.State.EpochMLNodes = make(map[string]types.MLNodeInfo)
	node.State.PreservedModels = make(map[string]bool)
}

func (b *Broker) UpdateNodeEpochData(mlNodes []*types.MLNodeInfo, modelId string, modelSnapshot types.Model) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, mlNodeInfo := range mlNodes {
		if node, ok := b.nodes[mlNodeInfo.NodeId]; ok {
			node.State.EpochModels[modelId] = modelSnapshot
			node.State.EpochMLNodes[modelId] = *mlNodeInfo
			logging.Info("Updated epoch data for node", types.Nodes, "node_id", node.Node.Id, "model_id", modelId)
		}
	}
}

func (b *Broker) EnsurePreservedMembershipCached(epochState *chainphase.EpochState) error {
	if epochState == nil || epochState.IsNilOrNotSynced() {
		return nil
	}

	snapshotResp, err := b.chainBridge.GetPreservedNodesSnapshot()
	if err != nil {
		return err
	}

	participantAddr := b.GetParticipantAddress()
	if snapshotResp != nil && snapshotResp.Found && snapshotResp.Snapshot != nil && participantAddr == "" {
		return fmt.Errorf("participant address unavailable for preserved snapshot refresh")
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	for _, node := range b.nodes {
		node.State.PreservedModels = make(map[string]bool)
	}

	if snapshotResp == nil || !snapshotResp.Found || snapshotResp.Snapshot == nil {
		return nil
	}

	for _, modelNodes := range snapshotResp.Snapshot.ModelPreservedNodes {
		for _, p := range modelNodes.Participants {
			if p == nil || p.ParticipantId != participantAddr {
				continue
			}
			for _, nodeID := range p.NodeIds {
				node, ok := b.nodes[nodeID]
				if !ok {
					continue
				}
				if !node.State.ShouldBeOperational(epochState.LatestEpoch.EpochIndex, epochState.CurrentPhase) {
					continue
				}
				node.State.PreservedModels[modelNodes.ModelId] = true
			}
		}
	}
	return nil
}

// PopulateSingleNodeEpochData populates epoch data for a specific node.
// If the node is found in current epoch data, it uses that data.
// Otherwise it falls back to the node's deterministic configured model, but only
// if that model exists in the current epoch subgroup set.
func (b *Broker) PopulateSingleNodeEpochData(nodeId string) error {
	if b.phaseTracker == nil {
		logging.Warn("Cannot populate node epoch data: phase tracker not initialized", types.Nodes, "node_id", nodeId)
		return fmt.Errorf("phase tracker not initialized")
	}
	epochState := b.phaseTracker.GetCurrentEpochState()
	if epochState == nil || epochState.IsNilOrNotSynced() {
		logging.Warn("Cannot populate node epoch data: epoch state not synced", types.Nodes, "node_id", nodeId)
		return fmt.Errorf("epoch state not synced")
	}

	b.clearSingleNodeEpochData(nodeId)

	// Get the parent epoch group to find all subgroup models
	parentGroupResp, err := b.chainBridge.GetEpochGroupDataByModelId(epochState.LatestEpoch.EpochIndex, "")
	if err != nil {
		logging.Error("Failed to get parent epoch group for node", types.Nodes, "node_id", nodeId, "error", err)
		return err
	}
	if parentGroupResp == nil || len(parentGroupResp.EpochGroupData.SubGroupModels) == 0 {
		logging.Warn("Parent epoch group data is empty, leaving node without epoch model assignment", types.Nodes, "node_id", nodeId)
		return nil
	}

	parentEpochData := parentGroupResp.GetEpochGroupData()
	foundInEpoch := false

	// Iterate through each model subgroup to find this node
	for _, modelId := range parentEpochData.SubGroupModels {
		subgroupResp, err := b.chainBridge.GetEpochGroupDataByModelId(parentEpochData.EpochIndex, modelId)
		if err != nil {
			logging.Error("Failed to get subgroup epoch data for node", types.Nodes, "node_id", nodeId, "model_id", modelId, "error", err)
			continue
		}
		if subgroupResp == nil || subgroupResp.EpochGroupData.ModelSnapshot == nil {
			continue
		}

		subgroup := subgroupResp.EpochGroupData

		// Iterate through participants in the subgroup
		for _, weightInfo := range subgroup.ValidationWeights {
			if weightInfo.MemberAddress == b.participantInfo.GetAddress() {
				// Find ML nodes matching this specific node ID
				for _, mlNodeInfo := range weightInfo.MlNodes {
					if mlNodeInfo.NodeId == nodeId {
						b.mu.Lock()
						if node, ok := b.nodes[nodeId]; ok {
							node.State.EpochModels[modelId] = *subgroup.ModelSnapshot
							node.State.EpochMLNodes[modelId] = *mlNodeInfo
							logging.Info("Populated epoch data for node from epoch group", types.Nodes, "node_id", nodeId, "model_id", modelId)
							foundInEpoch = true
						}
						b.mu.Unlock()
					}
				}
			}
		}
	}

	// If node not found in epoch data, populate a deterministic configured model
	if !foundInEpoch {
		logging.Info("Node not found in current epoch data, populating deterministic configured model", types.Nodes, "node_id", nodeId)
		if err := b.populateNodeWithConfiguredModel(nodeId); err != nil {
			return err
		}
	}

	return nil
}

func (b *Broker) populateNodeWithConfiguredModel(nodeId string) error {
	b.mu.RLock()
	node, exists := b.nodes[nodeId]
	if !exists {
		b.mu.RUnlock()
		return fmt.Errorf("node not found: %s", nodeId)
	}
	selectedModelID, ok := b.resolveSupportedNodeModelID(node.State.EpochMLNodes, node.Node.Models)
	b.mu.RUnlock()
	if !ok || selectedModelID == "" {
		return nil
	}

	govModels, err := b.chainBridge.GetGovernanceModels()
	if err != nil {
		logging.Error("Failed to get governance models for node", types.Nodes, "node_id", nodeId, "error", err)
		return err
	}

	var selectedModel *types.Model
	for i := range govModels.Model {
		if govModels.Model[i].Id == selectedModelID {
			selectedModel = &govModels.Model[i]
			break
		}
	}
	if selectedModel == nil {
		logging.Warn("Configured model not found in governance models", types.Nodes, "node_id", nodeId, "model_id", selectedModelID)
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	node, exists = b.nodes[nodeId]
	if !exists {
		return fmt.Errorf("node not found: %s", nodeId)
	}
	node.State.EpochModels[selectedModelID] = *selectedModel
	logging.Info("Populated node with deterministic configured model", types.Nodes, "node_id", nodeId, "model_id", selectedModelID)
	return nil
}

// MergeModelArgs combines model arguments from the epoch snapshot with locally
// configured arguments, with epoch arguments taking precedence.
// It understands arguments as --key or --key value pairs.
func (b *Broker) MergeModelArgs(epochArgs []string, localArgs []string) []string {
	// The final merged arguments, preserving the order from epochArgs, then localArgs.
	mergedArgs := make([]string, 0, len(epochArgs)+len(localArgs))
	// A set to store the keys from epochArgs to check for precedence.
	epochKeys := make(map[string]struct{})

	// 1. Process epochArgs first. They all go into the result and populate epochKeys.
	for i := 0; i < len(epochArgs); i++ {
		arg := epochArgs[i]
		if strings.HasPrefix(arg, "--") {
			key := arg
			epochKeys[key] = struct{}{}
			mergedArgs = append(mergedArgs, key)

			// Check if the next element is a value for this key.
			if i+1 < len(epochArgs) && !strings.HasPrefix(epochArgs[i+1], "--") {
				// It's a value, add it to mergedArgs and skip it in the next iteration.
				mergedArgs = append(mergedArgs, epochArgs[i+1])
				i++
			}
		} else {
			// This case handles a value without a preceding key in epochArgs,
			// which is unlikely but we add it to be safe.
			mergedArgs = append(mergedArgs, arg)
		}
	}

	// 2. Process localArgs and add only the ones with keys not present in epochArgs.
	for i := 0; i < len(localArgs); i++ {
		arg := localArgs[i]
		if strings.HasPrefix(arg, "--") {
			key := arg
			if _, exists := epochKeys[key]; !exists {
				// This key is not in epochArgs, so we can add it.
				mergedArgs = append(mergedArgs, key)

				// Check if it has a value.
				if i+1 < len(localArgs) && !strings.HasPrefix(localArgs[i+1], "--") {
					// It has a value, add it and skip.
					mergedArgs = append(mergedArgs, localArgs[i+1])
					i++
				}
			} else {
				// Key already exists in epoch args, so we skip it.
				// If it has a value, we need to skip that too.
				if i+1 < len(localArgs) && !strings.HasPrefix(localArgs[i+1], "--") {
					i++ // Skip the value of the overridden key.
				}
			}
		}
		// Non-key arguments are ignored here as they are considered values
		// of keys, which are handled within the loop.
	}

	return mergedArgs
}
