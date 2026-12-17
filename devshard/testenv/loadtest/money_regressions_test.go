package loadtest

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devshard/signing"
	"devshard/testenv/mockchain/ledgerface"
	"devshard/testenv/mockopenai"
	"devshard/types"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

// Test flow:
//  1. Remove a final record while retaining its signed Finish and committed attempt.
//  2. Require both population checks to classify the missing record as unavailable.
//  3. Restore the record and corrupt its supposedly paid cost; require the paid check to fail.
//  4. Remove the completed record's response hash and signed Finish; require all population checks to reject it.
func TestMoneyAccountsForIndependentFinishPopulation(t *testing.T) {
	input := moneyFixture(t)
	escrow := input.Money.Escrows["7"]
	whole := escrow.Inferences
	escrow.Inferences = whole[:1]
	input.Money.Escrows["7"] = escrow
	for _, evaluate := range []func(*invariantContext) ([]AssertionResult, any){evalPaidOutputWithinProduced, evalDisputesChargeOnlyTheGuilty} {
		checks, _ := evaluate(newInvariantContext(input))
		require.False(t, checks[0].Passed)
		require.Contains(t, checks[0].Details, "host Finish has no final escrow record")
	}
	escrow.Inferences = whole
	escrow.Inferences[0].Record.ActualCost = 0
	input.Money.Escrows["7"] = escrow
	checks, _ := evalPaidOutputWithinProduced(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "paid Finish cost does not match the reserved charge")
	escrow.Inferences[0].Record.ResponseHash = nil
	input.Money.Escrows["7"] = escrow
	input.Money.Finishes = input.Money.Finishes[1:]
	for _, evaluate := range []func(*invariantContext) ([]AssertionResult, any){evalPaidOutputWithinProduced, evalDisputesChargeOnlyTheGuilty, evalDisputeRefundsOnce} {
		checks, _ = evaluate(newInvariantContext(input))
		require.False(t, checks[0].Passed)
		require.Contains(t, checks[0].Details, "signed host Finish missing")
	}
}

// Test flow:
//  1. Present a valid signed host Finish for a served request.
//  2. Replace its signature with an invalid encoding, then with another host's valid signature.
//  3. Reject both invalid signer proofs even when the ambiguity allowance is positive.
func TestMoneyFinishSignatureIdentifiesExecutor(t *testing.T) {
	input := moneyFixture(t)
	checks, _ := evalServedRequestHasFinish(newInvariantContext(input))
	require.True(t, checks[0].Passed, checks[0].Details)
	input.MoneyUnmatched = 0.99
	finish := input.Money.Finishes[0].Finish
	finish.ProposerSig = []byte{1}
	checks, _ = evalServedRequestHasFinish(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "invalid Finish signature")
	signer, err := signing.SignerFromHex(moneyFaultyTestKey)
	require.NoError(t, err)
	finish.ProposerSig = nil
	preimage, err := types.CanonicalSignedBytes(finish)
	require.NoError(t, err)
	finish.ProposerSig, err = signer.Sign(preimage)
	require.NoError(t, err)
	checks, _ = evalServedRequestHasFinish(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "invalid Finish signature")
}

// Test flow:
//  1. Remove the synthetic marker from a normal request but preserve its gateway ID.
//  2. Match the markerless dataset request through the committed attempt.
//  3. Reject a mismatched body model even for a markerless committed attempt.
func TestMoneyMarkerlessIdentity(t *testing.T) {
	input := moneyFixture(t)
	input.MLExecutions.Nodes["ml-a"].Records[0].PromptRequest = ""
	checks, _ := evalPaidOutputWithinProduced(newInvariantContext(input))
	require.True(t, checks[0].Passed, checks[0].Details)
	input.MLExecutions.Nodes["ml-a"].Records[0].Model = "test-model"
	checks, _ = evalPaidOutputWithinProduced(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "ML execution identity disagrees")
}

// Test flow:
//  1. Duplicate one client's gateway ID while preserving the original signed Finish.
//  2. Require the served-Finish evaluator to reject reuse of the observation.
func TestMoneyServedFinishCannotBeReused(t *testing.T) {
	input := moneyFixture(t)
	duplicate := input.Requests[0]
	duplicate.RequestID = "second-client"
	input.Requests = append(input.Requests, duplicate)
	checks, _ := evalServedRequestHasFinish(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "repeated client or gateway identity")
}

// Test flow:
//  1. Keep the refunded Finish, but replace its usage dispute with a signed ErrorMiss.
//  2. Require the paid population to exclude the refund and the escrow accounting to reconcile.
//  3. Remove the applied ErrorMiss, then corrupt the payout, and require evidence rejection.
func TestMoneyErrorMissRefundEvidence(t *testing.T) {
	input := moneyFixture(t)
	key := moneyInferenceKey{"7", 5}
	escrow := input.Money.Escrows[key.Escrow]
	record := &escrow.Inferences[1].Record
	record.Status = types.StatusTimedOut
	record.UsageChallenged = false
	record.UsageChallengeClosure = 0
	escrow.HostStats[1].Invalid = 0
	input.Money.Escrows[key.Escrow] = escrow
	delete(input.MoneyLog.Openings, key)
	delete(input.MoneyLog.Polls, key)
	input.Money.Batches = nil
	input.Money.Transactions = input.Money.Transactions[:2]
	signer, err := signing.SignerFromHex(moneyHonestTestKey)
	require.NoError(t, err)
	content := &types.ErrorMissVoteContent{EscrowId: key.Escrow, InferenceId: key.Nonce, Accept: true, ResponseHash: record.ResponseHash}
	preimage, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	signature, err := signer.Sign(preimage)
	require.NoError(t, err)
	miss := &types.MsgErrorMiss{InferenceId: key.Nonce, Votes: []*types.ErrorMissVote{{VoterSlot: 0, Accept: true, Signature: signature}}}
	input.Money.Transactions = append(input.Money.Transactions, moneyHostTransaction{Service: "postgres-a", Escrow: key.Escrow, Diff: 7, Tx: &types.DevshardTx{Tx: &types.DevshardTx_ErrorMiss{ErrorMiss: miss}}})
	for _, evaluate := range []func(*invariantContext) ([]AssertionResult, any){evalPaidOutputWithinProduced, evalDisputeRefundsOnce, evalDisputesChargeOnlyTheGuilty} {
		checks, _ := evaluate(newInvariantContext(input))
		require.True(t, checks[0].Passed, checks[0].Details)
	}
	proof := input.Money.Transactions
	input.Money.Transactions = proof[:len(proof)-1]
	checks, _ := evalPaidOutputWithinProduced(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "no applied ErrorMiss")
	input.Money.Transactions = proof
	escrow.HostStats[1].Cost = record.ActualCost
	escrow.Balance -= record.ActualCost
	input.Money.Escrows[key.Escrow] = escrow
	checks, _ = evalDisputeRefundsOnce(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "payout=100 want=0")
}

// Test flow:
//  1. Record a valid CPU closure on two eligible replicas, then change one copy's transaction.
//  2. Require a conflict verdict independently of the ambiguity allowance.
func TestMoneyConflictingCPUClosureCannotBeBudgeted(t *testing.T) {
	input := moneyFixture(t)
	input.MoneyUnmatched = 0.99
	other := input.Money.Batches[0]
	other.Service = "postgres-b"
	input.Money.Stores[other.Service] = moneyHostStore{Participants: []string{input.Hosts[0].Participant}}
	input.Money.Batches = append(input.Money.Batches, other)
	checks, _ := evalDisputeRefundsOnce(newInvariantContext(input))
	require.True(t, checks[0].Passed, checks[0].Details)
	other.Batch = proto.Clone(other.Batch).(*types.MsgUsageChallengeVotes)
	other.Batch.Votes[0].Deviation++
	input.Money.Batches[1] = other
	checks, _ = evalDisputeRefundsOnce(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "conflicting closing batches")
}

// Test flow:
//  1. Reconcile a zero-fee, zero-price escrow with a complete zero slot-stat row.
//  2. Introduce overflowing pending reservations and then a duplicate statistic slot.
//  3. Require both accounting contradictions to fail.
func TestMoneyBalanceArithmeticAndIdentity(t *testing.T) {
	escrow := moneyEscrow{Group: []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "test-participant"}}, HostStats: []moneyHostStats{{Slot: 0}}, Balance: 100}
	table := moneyTable{}
	checkMoneyBalance("7", escrow, 100, &table)
	require.Empty(t, table.Failures)
	require.Empty(t, table.Missing)
	escrow.Inferences = []moneyGatewayInference{{Nonce: 1, Record: types.InferenceRecord{ReservedCost: ^uint64(0), Status: types.StatusPending}}, {Nonce: 2, Record: types.InferenceRecord{ReservedCost: 1, Status: types.StatusStarted}}}
	table = moneyTable{}
	checkMoneyBalance("7", escrow, 100, &table)
	require.Contains(t, strings.Join(table.Failures, ";"), "overflow")
	escrow.Inferences = nil
	escrow.HostStats = append(escrow.HostStats, moneyHostStats{Slot: 0})
	table = moneyTable{}
	checkMoneyBalance("7", escrow, 100, &table)
	require.Contains(t, strings.Join(table.Failures, ";"), "repeated or invalid")
}

// Test flow:
//  1. Evaluate an open, still-funded usage dispute with neither applied closure nor comparable floor evidence.
//  2. Require pending refund and overdue assertions to be unjudged.
//  3. Seal the record after an unsuccessful poll and require a failure.
func TestMoneyPendingDisputeRequiresClosureEvidence(t *testing.T) {
	input := moneyFixture(t)
	key := moneyInferenceKey{"7", 5}
	escrow := input.Money.Escrows["7"]
	record := &escrow.Inferences[1].Record
	record.Status = types.StatusFinished
	record.UsageChallengeClosure = 0
	record.UsageChallengeOpenedAtMs = escrow.ReadAt.Add(-time.Hour).UnixMilli()
	escrow.HostStats[1].Invalid = 0
	escrow.HostStats[1].Cost = record.ActualCost
	escrow.Balance -= record.ActualCost
	input.Money.Escrows["7"] = escrow
	input.Money.Batches = nil
	delete(input.MoneyLog.Polls, key)
	for _, evaluate := range []func(*invariantContext) ([]AssertionResult, any){evalDisputesChargeOnlyTheGuilty, evalDisputeRefundsOnce, evalDisputesClosedInTime} {
		checks, _ := evaluate(newInvariantContext(input))
		require.False(t, checks[0].Passed)
		require.Equal(t, statusNotJudged, checks[0].Status, checks[0].Details)
	}
	record.ServedHash = nil
	record.UsageChallenged = false
	input.MoneyLog.Polls[key] = "no_signed_votes"
	checks, _ := evalDisputesClosedInTime(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.NotEqual(t, statusNotJudged, checks[0].Status)
}

// Test flow:
//  1. Supply an additional ledger escrow that is absent from gateway and host end evidence.
//  2. Require coverage to be unjudged even when all other Finishes match.
func TestMoneyEscrowEnumerationCompleteness(t *testing.T) {
	input := moneyFixture(t)
	input.Escrows = append(input.Escrows, ledgerface.EscrowView{ID: 8, Amount: 1000})
	checks, _ := evalPaidOutputWithinProduced(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "ledger escrow 8 missing")
}

// Test flow:
//  1. Encode an empty stored diff by the product's persisted DiffContent wrapper.
//  2. Parse the psql row with an empty transaction column at end-of-file.
func TestMoneyCollectorPreservesEmptyDiff(t *testing.T) {
	wire, err := proto.Marshal(&types.DiffContent{})
	require.NoError(t, err)
	require.Empty(t, wire)
	root := strings.Repeat("a", moneyHashLength*2)
	journal, err := parseMoneyDiffs("postgres-a", fmt.Sprintf("7\t9\t%s\t%x\n", root, wire))
	require.NoError(t, err)
	require.Equal(t, root, journal.Roots["7"][9])
}

// Test flow:
//  1. Append malformed applied opening evidence, then duplicate a terminal poll on the same key.
//  2. Require both evidence streams to fail parsing.
func TestMoneyCollectorRejectsInvalidLogEvidence(t *testing.T) {
	for _, extra := range []string{
		"gateway-1 | {\"msg\":\"usage challenge opening\",\"escrow\":\"7\",\"nonce\":3,\"action\":\"applied\"\n",
		"gateway-1 | {\"msg\":\"usage challenge poll\",\"escrow\":\"7\",\"nonce\":5,\"action\":\"finished\",\"outcome\":\"no_signed_votes\"}\n",
	} {
		_, err := parseMoneyLog(bufio.NewScanner(strings.NewReader(moneyTestLog + extra)))
		require.Error(t, err)
	}
}

type moneyFixtureTransport func(*http.Request) (*http.Response, error)

func (transport moneyFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

// Test flow:
//  1. Supply a debug state with an old payout and the same nonce as the following consistent read.
//  2. Verify the collector retries and returns the complete consistent state.
func TestMoneySnapshotRequiresCompleteAgreement(t *testing.T) {
	input := moneyFixture(t)
	consistent := input.Money.Escrows["7"]
	inconsistent := consistent
	inconsistent.HostStats = append([]moneyHostStats(nil), consistent.HostStats...)
	inconsistent.HostStats[1].Cost = 100
	stateReads := 0
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = moneyFixtureTransport(func(request *http.Request) (*http.Response, error) {
		var body any
		switch request.URL.Path {
		case "/v1/debug/state":
			stateReads++
			body = consistent
			if stateReads == 1 {
				body = inconsistent
			}
		case "/v1/debug/inferences":
			body = map[string]any{"escrow_id": "7", "inferences": consistent.Inferences}
		default:
			return nil, fmt.Errorf("unexpected path %s", request.URL.Path)
		}
		wire, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(wire))), Header: make(http.Header)}, nil
	})
	collected := readMoneyEscrow(context.Background(), "http://fixture.invalid", "", "7")
	require.Empty(t, collected.Error)
	require.Equal(t, consistent.HostStats, collected.HostStats)
	require.GreaterOrEqual(t, stateReads, 4)
}

// Test flow:
//  1. Save a complete money fixture in the normal run directory formats and recheck twice.
//  2. Compare the invariant report bytes for determinism and ensure each selected money check passed.
//  3. Remove the journal and recheck through the public entry point.
func TestMoneyPublicRecheckEvidence(t *testing.T) {
	input := moneyFixture(t)
	input.Hosts[0].ID = "versiond-0"
	input.Hosts[1].ID = "versiond-1"
	scenario, err := LoadScenario("scenarios/dispute-wave-smoke.yaml")
	require.NoError(t, err)
	scenario.Workload.Events = []Event{{ID: input.Events[0].ID, Action: input.Events[0].Action, Target: input.Events[0].Target, At: "0s", Until: scenario.Workload.Duration, Params: input.Events[0].Params}}
	scenario.Topology.MockML.Nodes = []MockMLNode{{Name: "ml-a", Host: "versiond-0", Profile: "prod-like"}, {Name: "ml-b", Host: "versiond-1", Profile: "prod-like"}}
	scenario.Assertions.Invariants.Checks = []string{paidOutputCheck, guiltyDisputesCheck, refundsOnceCheck, servedFinishCheck, returnedLeasesCheck, closedDisputesCheck}
	dir := t.TempDir()
	body, err := yaml.Marshal(scenario)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "run.yaml"), body, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.log"), []byte(moneyFixtureLog(input)), 0o600))
	require.NoError(t, writeEventRecords(dir, input.Events))
	writeJSONLines(t, filepath.Join(dir, "requests.jsonl"), asValues(input.Requests)...)
	journal, err := json.Marshal(input.MLExecutions)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, executionJournalFile), journal, 0o600))
	started := input.Money.Escrows["7"].ReadAt.Add(-scenario.Duration())
	summary, err := json.Marshal(Summary{Scenario: scenario.Scenario, StartedAt: started, Requests: len(input.Requests)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), summary, 0o600))
	require.NoError(t, writeRunInputs(dir, RunInputs{Started: started, Hosts: input.Hosts, Invariants: &invariantEndState{Money: input.Money, Escrows: input.Escrows}}))
	_, _, err = EvaluateSavedRun(dir, false, filepath.Join(dir, "history.json"))
	require.NoError(t, err)
	reportPath := filepath.Join(dir, "invariants.json")
	first, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	var report InvariantReport
	require.NoError(t, json.Unmarshal(first, &report))
	require.Len(t, report.Results, 6)
	require.Empty(t, failedChecks(report.Results))
	_, _, err = EvaluateSavedRun(dir, false, filepath.Join(dir, "history.json"))
	require.NoError(t, err)
	second, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.NoError(t, os.Remove(filepath.Join(dir, executionJournalFile)))
	_, _, err = EvaluateSavedRun(dir, false, filepath.Join(dir, "history.json"))
	require.NoError(t, err)
	require.NoError(t, readReportArtifact(dir, "invariants.json", true, &report))
	require.Len(t, failedChecks(report.Results), 2)
}

// Test flow:
//  1. Observe a grouped honest Finish whose claim exceeds an event-count-based bound but fits the byte bound.
//  2. Require it to satisfy the configured grouped event.
//  3. Move the configured target and then move the execution beyond the event window; reject both.
func TestMoneyGroupedWitnessRequiresNodeWindowAndDiscrimination(t *testing.T) {
	input := moneyFixture(t)
	execution := &input.MLExecutions.Nodes["ml-a"].Records[0]
	execution.Model = "deepseek-ai/DeepSeek-V4-Flash-0731"
	execution.MaxTokens = 96
	execution.TokensPerChunk = 32
	execution.ContentEvents = 3
	execution.Produced = 96
	execution.ProducedBytes = 96
	execution.OutputUsage = 24
	record := &input.Money.Escrows["7"].Inferences[0].Record
	record.Model = execution.Model
	record.MaxTokens = uint64(execution.MaxTokens)
	record.OutputTokens = execution.OutputUsage
	finish := input.Money.Finishes[0].Finish
	finish.OutputTokens = execution.OutputUsage
	signer, err := signing.SignerFromHex(moneyHonestTestKey)
	require.NoError(t, err)
	finish.ProposerSig = nil
	preimage, err := types.CanonicalSignedBytes(finish)
	require.NoError(t, err)
	finish.ProposerSig, err = signer.Sign(preimage)
	require.NoError(t, err)
	started, ended := input.Events[0].StartedAt, input.Events[0].EndedAt
	input.Events = append(input.Events, EventRecord{ID: "grouped", Action: "ml_fault", Target: "ml-a", StartedAt: started, EndedAt: ended, Params: map[string]any{"patch": map[string]any{"tokens_per_chunk": 32}}})
	checks, _ := evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.True(t, checks[0].Passed, checks[0].Details)
	input.Events[1].Target = "ml-b"
	checks, _ = evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	input.Events[1].Target = "ml-a"
	execution.StartedAt = ended.Add(time.Nanosecond)
	checks, _ = evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.False(t, checks[0].Passed)
}

// Test flow:
//  1. Observe a signed output overclaim below max_tokens with a gateway byte-bound opening.
//  2. Require the shortened fault witness to satisfy the event.
//  3. Raise its claim above max_tokens and require the specific coverage check to remain unjudged.
func TestMoneyShortOutputWitnessDiscriminatesMaximumCap(t *testing.T) {
	input := moneyFixture(t)
	execution := &input.MLExecutions.Nodes["ml-b"].Records[0]
	execution.Model = "deepseek-ai/DeepSeek-V4-Flash-0731"
	execution.MaxTokens = 96
	execution.Produced = 4
	execution.ProducedBytes = 4
	execution.OutputUsage = 80
	record := &input.Money.Escrows["7"].Inferences[1].Record
	record.Model = execution.Model
	record.MaxTokens = uint64(execution.MaxTokens)
	finish := input.Money.Finishes[1].Finish
	signer, err := signing.SignerFromHex(moneyFaultyTestKey)
	require.NoError(t, err)
	updateClaim := func(claim uint64) {
		execution.OutputUsage = claim
		record.OutputTokens = claim
		finish.OutputTokens = claim
		finish.ProposerSig = nil
		preimage, err := types.CanonicalSignedBytes(finish)
		require.NoError(t, err)
		finish.ProposerSig, err = signer.Sign(preimage)
		require.NoError(t, err)
	}
	updateClaim(80)
	input.Events[0].Params["patch"].(map[string]any)["overclaim_output_short_tokens"] = 4
	checks, _ := evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.True(t, checks[0].Passed, checks[0].Details)
	updateClaim(97)
	checks, _ = evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "produced no matched Finish")
}

// Test flow:
//  1. Observe an input-overclaim execution with a matching CPU input-render record.
//  2. Replace the render with one for another request or an assistant-output render.
//  3. Require the unrelated renders to fail the event coverage requirement.
func TestMoneyInputRenderWitnessRequiresRequestIdentity(t *testing.T) {
	input := moneyFixture(t)
	execution := &input.MLExecutions.Nodes["ml-b"].Records[0]
	execution.Fault = mockopenai.FaultInputOverclaim
	input.Events[0].Params["patch"] = map[string]any{"overclaim_input_rate": 0.25}
	journal := input.MLExecutions.Nodes["ml-a"]
	journal.Renders = 1
	journal.RenderRecords = []mockopenai.RenderRecord{{PromptRequest: execution.PromptRequest, Seed: execution.Seed, Model: execution.Model, StartedAt: execution.StartedAt, TokenCount: 5}}
	input.MLExecutions.Nodes["ml-a"] = journal
	checks, _ := evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.True(t, checks[0].Passed, checks[0].Details)
	journal.RenderRecords[0].PromptRequest = "unrelated"
	checks, _ = evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "no CPU render linked")
	journal.RenderRecords[0].PromptRequest = execution.PromptRequest
	journal.RenderRecords[0].AssistantTurn = true
	checks, _ = evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "no CPU render linked")
}

// Test flow:
//  1. Observe a signed self-vote from the executor alongside an eligible CPU violation vote.
//  2. Require rejection even with two apparently valid signatures and enough nominal slot weight.
func TestMoneyCPUExecutorVoteCannotCloseOwnDispute(t *testing.T) {
	input := moneyFixture(t)
	batch := &input.Money.Batches[0]
	signer, err := signing.SignerFromHex(moneyFaultyTestKey)
	require.NoError(t, err)
	vote := &types.UsageChallengeVote{VoterSlot: 1, Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, Method: types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, Fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED}
	responseHash := input.Money.Escrows["7"].Inferences[1].Record.ResponseHash
	preimage, err := types.UsageChallengeVotePreimage("7", 5, responseHash, vote)
	require.NoError(t, err)
	vote.Signature, err = signer.Sign(preimage)
	require.NoError(t, err)
	batch.Batch.Votes = append(batch.Batch.Votes, vote)
	batch.ViolatingSlots = append(batch.ViolatingSlots, 1)
	checks, _ := evalDisputeRefundsOnce(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "invalid CPU vote identity")
}

// Test flow:
//  1. Leave an honest paid Finish as the only escrow inference and reconcile its payment.
//  2. Remove the payout and add the equivalent credit to the balance, preserving conservation.
//  3. Require the independent Finish charge to expose the unintended refund.
func TestMoneyHonestEscrowIndependentCharge(t *testing.T) {
	input := moneyFixture(t)
	escrow := input.Money.Escrows["7"]
	escrow.Inferences = escrow.Inferences[:1]
	escrow.HostStats[1].Invalid = 0
	input.Money.Escrows["7"] = escrow
	input.Money.Finishes = input.Money.Finishes[:1]
	input.Money.Transactions = input.Money.Transactions[:1]
	input.Money.Batches = nil
	delete(input.MoneyLog.Openings, moneyInferenceKey{"7", 5})
	delete(input.MoneyLog.Polls, moneyInferenceKey{"7", 5})
	delete(input.MoneyLog.Attempts, moneyInferenceKey{"7", 5})
	checks, _ := evalDisputeRefundsOnce(newInvariantContext(input))
	require.True(t, checks[0].Passed, checks[0].Details)
	escrow.HostStats[0].Cost = 0
	escrow.Balance += escrow.Inferences[0].Record.ActualCost
	input.Money.Escrows["7"] = escrow
	checks, _ = evalDisputeRefundsOnce(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "payout=0 want=36")
}

// Test flow:
//  1. Render a disputed execution with no monetary values alongside a measured zero escrow balance.
//  2. Require missing measurements to be displayed separately from the numeric zero.
func TestMoneyReportMarksUnavailableMeasurements(t *testing.T) {
	report := runReport{money: map[string]moneyTable{refundsOnceCheck: {Rows: []moneyRow{
		{Key: "7/3", Outcome: "invalidated"},
		{Key: "8", Outcome: "escrow totals", Amount: measuredMoney(0), Paid: measuredMoney(0), Fees: measuredMoney(0), Balance: measuredMoney(0)},
	}}}}
	var output strings.Builder
	report.renderMoneyEvidence(&output)
	require.Contains(t, output.String(), "| invalidated | — | — | — | — | — |")
	require.Contains(t, output.String(), "| escrow totals | 0 | — | 0 | 0 | 0 |")
	wire, err := json.Marshal(report.money[refundsOnceCheck].Rows)
	require.NoError(t, err)
	require.JSONEq(t, `[{"escrow_nonce":"7/3","outcome":"invalidated"},{"escrow_nonce":"8","outcome":"escrow totals","amount":0,"paid":0,"fees":0,"balance":0}]`, string(wire))
}

// Test flow:
//  1. Select the state-root invariant alone in an otherwise complete legacy fixture.
//  2. Require money groups to appear explicitly in the scope omission list.
func TestMoneyScopeRecordsOptInOmissions(t *testing.T) {
	input := passingInputs()
	input.Settings.Checks = []string{"honest-hosts-agree-on-state"}
	_, report := evaluateInvariants(input)
	scope := report.Tables["scope"].(map[string]any)
	omitted := scope["not_evaluated"]
	require.Contains(t, omitted, paidOutputCheck)
	require.Contains(t, omitted, refundsOnceCheck)
}

// Test flow:
//  1. Evaluate resident escrows with no settlement transaction.
//  2. Require each selected settlement comparison to be explicitly unjudged.
func TestMoneySettlementComparisonsNeedSettlement(t *testing.T) {
	input := passingInputs()
	input.SettleTxs = nil
	input.Devshards = []GatewayDevshard{{ID: "11", Resident: true, Active: true, Nonce: 50}}
	input.Settings.Checks = []string{"escrow-accounting-reconciles", "honest-hosts-agree-on-state"}
	checks, _ := evaluateInvariants(input)
	for _, name := range []string{"escrow-accounting-reconciles.balance", "escrow-accounting-reconciles.settled_nonce", "escrow-accounting-reconciles.cost_matches_inferences", "honest-hosts-agree-on-state.settle_root_matches"} {
		matched := checksNamed(t, checks, name)
		require.Len(t, matched, 1)
		require.False(t, matched[0].Passed)
		require.Equal(t, statusNotJudged, matched[0].Status)
	}
}
