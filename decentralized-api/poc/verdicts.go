package poc

import (
	"context"
	"sync"
	"time"

	"common/logging"
	"decentralized-api/broker"

	"github.com/productscience/inference/x/inference/types"
)

const verdictCheckInterval = 15 * time.Second

// Verdicts is shared by the validator, which records dispatched jobs, and the /validated callback handler, which records answers.
var Verdicts = NewVerdictTracker()

// VerdictKey names one validation job of a stage.
type VerdictKey struct {
	ParticipantAddress string
	ModelID            string
}

// VerdictTracker follows the validation jobs of a stage until their /validated callbacks arrive. An ML node only logs a job it fails, so a missing callback is the one sign of a lost verdict. A nil tracker tracks nothing.
type VerdictTracker struct {
	mutex  sync.Mutex
	stages map[int64]map[VerdictKey]*verdictJob
}

// verdictJob has a payload only while it waits for its answer.
type verdictJob struct {
	payload        *verdictPayload
	nodeID         string
	dispatchHeight int64
	dispatched     bool
	redispatched   bool
	answered       bool
}

// verdictPayload keeps the seed, parameters and nodes of the pass that dispatched the job: a challenge has its own and can share its start height with a regular stage.
type verdictPayload struct {
	work      participantWork
	startHash string
	pocParams *types.PocParams
	nodes     []broker.NodeResponse
}

// VerdictSummary counts the jobs of a stage. LostByNode counts the unanswered ones by the node that held them last.
type VerdictSummary struct {
	Dispatched   int
	Redispatched int
	Answered     int
	LostByNode   map[string]int
}

// NewVerdictTracker returns a tracker without stages.
func NewVerdictTracker() *VerdictTracker {
	return &VerdictTracker{stages: make(map[int64]map[VerdictKey]*verdictJob)}
}

func (work participantWork) verdictKey() VerdictKey {
	return VerdictKey{ParticipantAddress: work.address, ModelID: work.modelId}
}

func verdictKeys(workItems []participantWork) []VerdictKey {
	keys := make([]VerdictKey, 0, len(workItems))
	for _, work := range workItems {
		keys = append(keys, work.verdictKey())
	}
	return keys
}

// BeginStage adds the jobs of a validation pass and reports whether the stage is new, so passes that share a start height share one watcher.
func (tracker *VerdictTracker) BeginStage(stageHeight int64, keys []VerdictKey) bool {
	if tracker == nil {
		return false
	}
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	stage, exists := tracker.stages[stageHeight]
	if !exists {
		stage = make(map[VerdictKey]*verdictJob, len(keys))
		tracker.stages[stageHeight] = stage
	}
	for _, key := range keys {
		if stage[key] == nil {
			stage[key] = &verdictJob{}
		}
	}
	return !exists
}

// EndStage stops tracking a stage and returns its counts.
func (tracker *VerdictTracker) EndStage(stageHeight int64) VerdictSummary {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	summary := VerdictSummary{LostByNode: make(map[string]int)}
	for _, job := range tracker.stages[stageHeight] {
		if job.answered {
			summary.Answered++
		}
		if job.redispatched {
			summary.Redispatched++
		}
		if job.dispatched {
			summary.Dispatched++
			if !job.answered {
				summary.LostByNode[job.nodeID]++
			}
		}
	}
	delete(tracker.stages, stageHeight)
	return summary
}

// Dispatched records that a node accepted a job, the second time as its re-dispatch. The answer can be there already: a callback can overtake the node's reply to the request.
func (tracker *VerdictTracker) Dispatched(stageHeight, currentHeight int64, nodeID string, payload verdictPayload) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	job := tracker.stages[stageHeight][payload.work.verdictKey()]
	if job == nil {
		return
	}
	job.redispatched = job.dispatched
	job.dispatched = true
	job.nodeID = nodeID
	job.dispatchHeight = currentHeight
	if !job.answered {
		job.payload = &payload
	}
}

// Answered records the /validated callback of a job; an abstention is an answer too.
func (tracker *VerdictTracker) Answered(stageHeight int64, key VerdictKey) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	if job := tracker.stages[stageHeight][key]; job != nil {
		job.answered = true
		job.payload = nil
	}
}

func (tracker *VerdictTracker) unansweredSince(stageHeight, dispatchHeight int64) []verdictJob {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	var lostJobs []verdictJob
	for _, job := range tracker.stages[stageHeight] {
		if job.payload != nil && job.dispatchHeight <= dispatchHeight {
			lostJobs = append(lostJobs, *job)
		}
	}
	return lostJobs
}

// redispatchNode returns the index in modelNodes of the node most likely to answer a lost job: one that has answered in this stage goes first, the one that lost the job after its equals, and fewer waiting jobs decide the rest. It reports false when the job is answered or every node is in refusedNodes.
func (tracker *VerdictTracker) redispatchNode(stageHeight int64, key VerdictKey, modelNodes []broker.NodeResponse, refusedNodes map[string]bool) (int, bool) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()

	stage := tracker.stages[stageHeight]
	lostJob := stage[key]
	if lostJob == nil || lostJob.payload == nil {
		return 0, false
	}
	hasAnswered := make(map[string]bool)
	waitingJobs := make(map[string]int)
	for _, job := range stage {
		if job.answered {
			hasAnswered[job.nodeID] = true
		} else {
			waitingJobs[job.nodeID]++
		}
	}

	// Each addition exceeds any number of waiting jobs, so the three criteria never mix.
	rank := func(node broker.NodeResponse) int {
		place := waitingJobs[node.Node.Id]
		if node.Node.Id == lostJob.nodeID {
			place += len(stage)
		}
		if !hasAnswered[node.Node.Id] {
			place += 2 * len(stage)
		}
		return place
	}
	bestIndex, found := 0, false
	for index, node := range modelNodes {
		if refusedNodes[node.Node.Id] {
			continue
		}
		if !found || rank(node) < rank(modelNodes[bestIndex]) {
			bestIndex, found = index, true
		}
	}
	return bestIndex, found
}

func (v *OffChainValidator) recordDispatch(stageHeight int64, nodeID string, payload verdictPayload) {
	if v.verdicts == nil {
		return
	}
	if epochState := v.phaseTracker.GetCurrentEpochState(); epochState != nil {
		v.verdicts.Dispatched(stageHeight, epochState.CurrentBlock.Height, nodeID, payload)
	}
}

// watchVerdicts re-dispatches the lost jobs of a stage until its validation window closes, then logs how many jobs got a verdict and which nodes lost the rest.
func (v *OffChainValidator) watchVerdicts(stageHeight int64, challenge bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v.cancelWhenValidationPhaseEnds(ctx, cancel, stageHeight, challenge)

	ticker := time.NewTicker(verdictCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logVerdictSummary(stageHeight, v.verdicts.EndStage(stageHeight))
			return
		case <-ticker.C:
			v.redispatchLostJobs(ctx, stageHeight)
		}
	}
}

// redispatchLostJobs dispatches again every job without a verdict for half of the validation window, so the window has room for one repeat. A node runs its jobs in order: a job repeated on the same node waits behind those it already has.
func (v *OffChainValidator) redispatchLostJobs(ctx context.Context, stageHeight int64) {
	epochState := v.phaseTracker.GetCurrentEpochState()
	if epochState.IsNilOrNotSynced() {
		return
	}
	waitBlocks := epochState.LatestEpoch.EpochParams.PocValidationDuration / 2
	refusedNodes := make(map[string]bool)
	for _, lostJob := range v.verdicts.unansweredSince(stageHeight, epochState.CurrentBlock.Height-waitBlocks) {
		v.redispatchLostJob(ctx, stageHeight, lostJob, refusedNodes)
	}
}

// redispatchLostJob offers a job to the nodes of its model, the best one first, until one accepts it. A node that refuses or does not reply in time joins refusedNodes, so a check spends one request on it; a job no node accepts stays for the next check.
func (v *OffChainValidator) redispatchLostJob(ctx context.Context, stageHeight int64, lostJob verdictJob, refusedNodes map[string]bool) {
	payload := lostJob.payload
	work := payload.work
	modelNodes := filterValidationNodesForModel(payload.nodes, work.modelId)
	for ctx.Err() == nil {
		nodeIndex, found := v.verdicts.redispatchNode(stageHeight, work.verdictKey(), modelNodes, refusedNodes)
		if !found {
			return
		}
		nodeID := modelNodes[nodeIndex].Node.Id
		logging.Warn("OffChainValidator: no verdict from ML node, re-dispatching", types.PoC,
			"participant", work.address, "modelId", work.modelId, "lostByNode", lostJob.nodeID, "node", nodeID)
		requestContext, cancelRequest := context.WithTimeout(ctx, v.config.RequestTimeout)
		result := v.dispatchToMLNode(requestContext, &work, payload.nodes, &nodeIndex, stageHeight, payload.startHash, payload.pocParams)
		cancelRequest()
		if result == validateDispatched {
			return
		}
		refusedNodes[nodeID] = true
	}
}

func logVerdictSummary(stageHeight int64, summary VerdictSummary) {
	fields := []any{
		"pocStageStartBlockHeight", stageHeight,
		"dispatched", summary.Dispatched,
		"redispatched", summary.Redispatched,
		"answered", summary.Answered,
		"lostByNode", summary.LostByNode,
	}
	if len(summary.LostByNode) > 0 {
		logging.Warn("OffChainValidator: ML node verdicts, some jobs got none", types.PoC, fields...)
		return
	}
	logging.Info("OffChainValidator: ML node verdicts", types.PoC, fields...)
}
