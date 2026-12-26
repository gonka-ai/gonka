package poc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"decentralized-api/broker"
	"decentralized-api/chainphase"
	"decentralized-api/mlnodeclient"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

const (
	verdictStageHeight      = int64(100)
	verdictValidationStart  = int64(210)
	verdictValidationBlocks = int64(100)
)

// verdictFixture is a validator whose ML nodes accept every job unless refusal is set, except hangingNodes, which never reply; the test plays their callbacks.
type verdictFixture struct {
	*mlnodeclient.MockClient
	validator    *OffChainValidator
	mutex        sync.Mutex
	requests     []mlnodeclient.PoCGenerateRequestV2
	refusal      error
	hangingNodes map[int]bool
}

func newVerdictFixture() *verdictFixture {
	fixture := &verdictFixture{MockClient: mlnodeclient.NewMockClient()}
	fixture.validator = &OffChainValidator{
		nodeBroker:   &stubNodeBroker{client: fixture},
		phaseTracker: &chainphase.ChainPhaseTracker{},
		callbackUrl:  "http://callback",
		config:       DefaultValidationConfig(),
		verdicts:     NewVerdictTracker(),
	}
	fixture.setHeight(verdictValidationStart)
	return fixture
}

func (fixture *verdictFixture) GenerateV2(ctx context.Context, request mlnodeclient.PoCGenerateRequestV2) (*mlnodeclient.PoCGenerateResponseV2, error) {
	fixture.mutex.Lock()
	fixture.requests = append(fixture.requests, request)
	fixture.mutex.Unlock()
	if fixture.hangingNodes[request.NodeId] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &mlnodeclient.PoCGenerateResponseV2{Status: "queued"}, fixture.refusal
}

func (fixture *verdictFixture) sentRequests() []mlnodeclient.PoCGenerateRequestV2 {
	fixture.mutex.Lock()
	defer fixture.mutex.Unlock()
	return append([]mlnodeclient.PoCGenerateRequestV2(nil), fixture.requests...)
}

func (fixture *verdictFixture) setHeight(height int64) {
	epoch := &types.Epoch{Index: 1, PocStartBlockHeight: verdictStageHeight}
	params := &types.EpochParams{EpochLength: 1000, PocStageDuration: 100, PocExchangeDuration: 50, PocValidationDelay: 10, PocValidationDuration: verdictValidationBlocks}
	fixture.validator.phaseTracker.Update(chainphase.BlockInfo{Height: height}, epoch, params, true, nil)
}

func (fixture *verdictFixture) dispatch(t *testing.T, work participantWork, nodes []broker.NodeResponse, nodeIndex int, startHash string, pocParams *types.PocParams) {
	t.Helper()
	result := fixture.validator.dispatchToMLNode(t.Context(), &work, nodes, &nodeIndex, verdictStageHeight, startHash, pocParams)
	require.Equal(t, validateDispatched, result)
}

func (fixture *verdictFixture) answer(address string) {
	fixture.validator.verdicts.Answered(verdictStageHeight, provenWork(address).verdictKey())
}

func provenWork(address string) participantWork {
	work := testWork()
	work.address = address
	work.pubKey = "key-of-" + address
	work.checksPassed = true
	work.verified = []VerifiedArtifact{{Nonce: 1}, {Nonce: 2}}
	return work
}

func verdictNode(nodeNumber uint64, nodeID string) broker.NodeResponse {
	return broker.NodeResponse{Node: broker.Node{Id: nodeID, Host: nodeID, NodeNum: nodeNumber, Models: map[string]broker.ModelArgs{"test-model": {}}}}
}

func requestedKeys(requests []mlnodeclient.PoCGenerateRequestV2) []string {
	keys := make([]string, 0, len(requests))
	for _, request := range requests {
		keys = append(keys, request.PublicKey)
	}
	return keys
}

// Test flow:
//  1. Validate three hosts with the only node of their model; it answers for one host and loses the other two jobs.
//  2. Just before half of the validation window has passed, nothing is sent again.
//  3. At half of the window both lost jobs go to the same node with the same seed and samples, and later checks do not send them again.
//  4. The window closes, and the stage is no longer tracked.
func TestExecuteValidation_RedispatchesLostJobsToTheOnlyNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newVerdictFixture()
		nodes := []broker.NodeResponse{verdictNode(1, "only-node")}
		workItems := []participantWork{provenWork("answered"), provenWork("lost-1"), provenWork("lost-2")}
		fixture.validator.executeValidation(verdictStageHeight, "sampling-hash", "start-hash", testModelPocParams(), 2, nodes, workItems, nil, false)
		require.ElementsMatch(t, []string{"key-of-answered", "key-of-lost-1", "key-of-lost-2"}, requestedKeys(fixture.sentRequests()))
		fixture.answer("answered")

		fixture.setHeight(verdictValidationStart + verdictValidationBlocks/2 - 1)
		time.Sleep(verdictCheckInterval)
		synctest.Wait()
		require.Len(t, fixture.sentRequests(), 3)

		fixture.setHeight(verdictValidationStart + verdictValidationBlocks/2)
		time.Sleep(3 * verdictCheckInterval)
		synctest.Wait()
		repeated := fixture.sentRequests()[3:]
		require.ElementsMatch(t, []string{"key-of-lost-1", "key-of-lost-2"}, requestedKeys(repeated))
		for _, request := range repeated {
			require.Equal(t, "start-hash", request.BlockHash)
			require.Equal(t, []int64{1, 2}, request.Nonces)
			require.Len(t, request.Validation.Artifacts, 2)
		}

		fixture.setHeight(verdictValidationStart + verdictValidationBlocks)
		time.Sleep(verdictCheckInterval)
		synctest.Wait()
		require.True(t, fixture.validator.verdicts.BeginStage(verdictStageHeight, nil))
	})
}

// Test flow:
//  1. Give the nodes of one model jobs with and without answers.
//  2. Ask which node gets the job that "losing-node" lost.
func TestRedispatchNode(t *testing.T) {
	tests := []struct {
		name     string
		answered []string
		waiting  []string
		want     string
	}{
		{"another node that answers", []string{"losing-node", "other-node"}, []string{"other-node"}, "other-node"},
		{"the answering node with the fewest waiting jobs", []string{"other-node", "third-node"}, []string{"other-node", "other-node", "third-node"}, "third-node"},
		{"the losing node when only it answers", []string{"losing-node"}, []string{"losing-node", "losing-node"}, "losing-node"},
		{"another node when none answers", nil, []string{"other-node", "other-node", "third-node"}, "third-node"},
	}
	nodes := []broker.NodeResponse{verdictNode(1, "losing-node"), verdictNode(2, "other-node"), verdictNode(3, "third-node")}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tracker := NewVerdictTracker()
			track := func(address, nodeID string) VerdictKey {
				work := provenWork(address)
				tracker.BeginStage(verdictStageHeight, []VerdictKey{work.verdictKey()})
				tracker.Dispatched(verdictStageHeight, verdictValidationStart, nodeID, verdictPayload{work: work})
				return work.verdictKey()
			}
			lostKey := track("lost", "losing-node")
			for index, nodeID := range test.answered {
				tracker.Answered(verdictStageHeight, track(fmt.Sprintf("answered-%d", index), nodeID))
			}
			for index, nodeID := range test.waiting {
				track(fmt.Sprintf("waiting-%d", index), nodeID)
			}

			nodeIndex, found := tracker.redispatchNode(verdictStageHeight, lostKey, nodes, nil)

			require.True(t, found)
			require.Equal(t, test.want, nodes[nodeIndex].Node.Id)
		})
	}
}

// Test flow:
//  1. The only node of a model accepts a job and answers nothing.
//  2. At half of the window it refuses the repeated job, so the job stays for the next check.
//  3. At the next check the node accepts it, and it is not sent a third time.
func TestRedispatchLostJobs_KeepsAJobNoNodeAccepts(t *testing.T) {
	fixture := newVerdictFixture()
	nodes := []broker.NodeResponse{verdictNode(1, "only-node")}
	fixture.validator.verdicts.BeginStage(verdictStageHeight, verdictKeys([]participantWork{provenWork("lost")}))
	fixture.dispatch(t, provenWork("lost"), nodes, 0, "start-hash", testModelPocParams())
	fixture.setHeight(verdictValidationStart + verdictValidationBlocks/2)

	fixture.refusal = errors.New("node is restarting")
	fixture.validator.redispatchLostJobs(t.Context(), verdictStageHeight)
	require.Len(t, fixture.sentRequests(), 2)
	fixture.refusal = nil
	fixture.validator.redispatchLostJobs(t.Context(), verdictStageHeight)
	require.Len(t, fixture.sentRequests(), 3)
	fixture.validator.redispatchLostJobs(t.Context(), verdictStageHeight)
	require.Len(t, fixture.sentRequests(), 3)
}

// Test flow:
//  1. One node answers its job and then hangs; another node accepts two jobs and loses them.
//  2. At half of the window the first lost job is offered to the node that has answered, and the request times out.
//  3. In the same check both lost jobs go back to the node that lost them, with no further request to the hanging node.
func TestRedispatchLostJobs_PassesOverANodeThatDoesNotReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newVerdictFixture()
		nodes := []broker.NodeResponse{verdictNode(1, "hanging-node"), verdictNode(2, "losing-node")}
		fixture.validator.verdicts.BeginStage(verdictStageHeight, verdictKeys([]participantWork{provenWork("answered"), provenWork("lost-1"), provenWork("lost-2")}))
		fixture.dispatch(t, provenWork("answered"), nodes, 0, "start-hash", testModelPocParams())
		fixture.answer("answered")
		fixture.dispatch(t, provenWork("lost-1"), nodes, 1, "start-hash", testModelPocParams())
		fixture.dispatch(t, provenWork("lost-2"), nodes, 1, "start-hash", testModelPocParams())
		fixture.setHeight(verdictValidationStart + verdictValidationBlocks/2)
		fixture.hangingNodes = map[int]bool{1: true}
		checkStart := time.Now()

		fixture.validator.redispatchLostJobs(t.Context(), verdictStageHeight)

		require.Equal(t, fixture.validator.config.RequestTimeout, time.Since(checkStart))
		var requestedNodes []int
		for _, request := range fixture.sentRequests()[3:] {
			requestedNodes = append(requestedNodes, request.NodeId)
		}
		require.Equal(t, []int{1, 2, 2}, requestedNodes)
	})
}

// Test flow:
//  1. A challenge pass and a regular pass with the same start height each dispatch a job to their own node.
//  2. The challenge's node answers nothing; the regular one answers.
//  3. The challenge job goes to the answering node with the challenge's seed and recipe.
func TestRedispatchLostJobs_KeepsTheSeedAndRecipeOfTheFirstDispatch(t *testing.T) {
	fixture := newVerdictFixture()
	nodes := []broker.NodeResponse{verdictNode(1, "silent-node"), verdictNode(2, "answering-node")}
	challengeParams := testModelPocParams()
	challengeParams.Models[0].SeqLen = 512
	require.True(t, fixture.validator.verdicts.BeginStage(verdictStageHeight, []VerdictKey{provenWork("challenged").verdictKey()}))
	require.False(t, fixture.validator.verdicts.BeginStage(verdictStageHeight, []VerdictKey{provenWork("regular").verdictKey()}))
	fixture.dispatch(t, provenWork("challenged"), nodes, 0, "challenge-seed", challengeParams)
	fixture.dispatch(t, provenWork("regular"), nodes, 1, "start-hash", testModelPocParams())
	fixture.answer("regular")

	fixture.setHeight(verdictValidationStart + verdictValidationBlocks/2)
	fixture.validator.redispatchLostJobs(t.Context(), verdictStageHeight)

	requests := fixture.sentRequests()
	require.Len(t, requests, 3)
	require.Equal(t, "key-of-challenged", requests[2].PublicKey)
	require.Equal(t, 2, requests[2].NodeId)
	require.Equal(t, "challenge-seed", requests[2].BlockHash)
	require.Equal(t, int64(512), requests[2].Params.SeqLen)
}

// Test flow:
//  1. One callback overtakes the node's reply to the request, one job is answered after its re-dispatch, one is lost twice and one is never dispatched.
//  2. The answered jobs are not sent again.
//  3. The summary counts each job once and names the node that lost one.
func TestEndStage_CountsEveryJobOnce(t *testing.T) {
	fixture := newVerdictFixture()
	tracker := fixture.validator.verdicts
	nodes := []broker.NodeResponse{verdictNode(1, "only-node")}
	tracker.BeginStage(verdictStageHeight, verdictKeys([]participantWork{provenWork("early"), provenWork("recovered"), provenWork("lost"), provenWork("undispatched")}))
	fixture.answer("early")
	for _, address := range []string{"early", "recovered", "lost"} {
		fixture.dispatch(t, provenWork(address), nodes, 0, "start-hash", testModelPocParams())
	}
	fixture.setHeight(verdictValidationStart + verdictValidationBlocks/2)
	fixture.validator.redispatchLostJobs(t.Context(), verdictStageHeight)
	fixture.answer("recovered")
	fixture.answer("recovered")

	require.ElementsMatch(t, []string{"key-of-recovered", "key-of-lost"}, requestedKeys(fixture.sentRequests()[3:]))
	require.Equal(t, VerdictSummary{Dispatched: 3, Redispatched: 2, Answered: 2, LostByNode: map[string]int{"only-node": 1}}, tracker.EndStage(verdictStageHeight))
}
