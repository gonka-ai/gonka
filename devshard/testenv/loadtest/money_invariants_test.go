package loadtest

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devshard/signing"
	"devshard/testenv/mockchain/ledgerface"
	"devshard/testenv/mockopenai"
	"devshard/types"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const moneyTestLog = `gateway-1 | {"msg":"nonce committed","escrow":"7","nonce":3,"request":"gw-a","host":"honest","slot":0}
gateway-1 | {"msg":"attempt crowned","escrow":"7","nonce":3,"request":"gw-a","host":"honest"}
gateway-1 | {"msg":"request finished","request":"gw-a","outcome":"served"}
gateway-1 | {"msg":"request finished","request":"gw-cache","outcome":"cache_hit"}
gateway-1 | {"msg":"nonce committed","escrow":"7","nonce":5,"request":"gw-b","host":"faulty","slot":1}
gateway-1 | {"msg":"usage challenge opening","escrow":"7","nonce":5,"diff_nonce":7,"action":"applied","reason":"output_above_bytes"}
gateway-1 | {"msg":"usage challenge poll","escrow":"7","nonce":5,"action":"finished","outcome":"cpu_closed"}
mock-dapi-1 | {"stage":"mlnode_acquire","node_id":"ml-a","lock_id":"lock-execute","outcome":"acquired"}
mock-dapi-1 | {"stage":"mlnode_release","node_id":"ml-a","lock_id":"lock-execute","outcome":"SUCCESS","released":true}
mock-dapi-1 | {"stage":"mlnode_acquire","node_id":"ml-a","lock_id":"lock-render","outcome":"acquired"}
mock-dapi-1 | {"stage":"mlnode_release","node_id":"ml-a","lock_id":"lock-render","outcome":"SUCCESS","released":true}
`

const moneyHonestTestKey = "0000000000000000000000000000000000000000000000000000000000000001"
const moneyFaultyTestKey = "0000000000000000000000000000000000000000000000000000000000000002"
const moneyVerifierTestKey = "0000000000000000000000000000000000000000000000000000000000000003"

func moneyFixtureLog(input InvariantInputs) string {
	return strings.NewReplacer(`"host":"honest"`, `"host":"`+shortMoneyHost(input.Hosts[0].Participant)+`"`, `"host":"faulty"`, `"host":"`+shortMoneyHost(input.Hosts[1].Participant)+`"`).Replace(moneyTestLog)
}

func moneyFixture(t *testing.T) InvariantInputs {
	t.Helper()
	honestSigner, err := signing.SignerFromHex(moneyHonestTestKey)
	require.NoError(t, err)
	faultySigner, err := signing.SignerFromHex(moneyFaultyTestKey)
	require.NoError(t, err)
	hosts := []InvariantHost{{ID: "host-a", Participant: honestSigner.Address()}, {ID: "host-b", Participant: faultySigner.Address()}}
	logs, err := parseMoneyLog(bufio.NewScanner(strings.NewReader(moneyFixtureLog(InvariantInputs{Hosts: hosts}))))
	require.NoError(t, err)
	readAt := time.Unix(1800000000, 0)
	honestHash, dishonestHash := make([]byte, 32), make([]byte, 32)
	dishonestHash[31] = 1
	inferences := []moneyGatewayInference{
		{Nonce: 3, Record: types.InferenceRecord{Status: types.StatusFinished, ExecutorSlot: 0, Model: "mock",
			ResponseHash: honestHash, ServedHash: honestHash, InputTokens: 10, OutputTokens: 8, ActualCost: 36, InputLength: 100, MaxTokens: 100, ReservedCost: 400}},
		{Nonce: 5, Record: types.InferenceRecord{Status: types.StatusInvalidated, ExecutorSlot: 1, Model: "mock",
			ResponseHash: dishonestHash, ServedHash: dishonestHash, InputTokens: 10, OutputTokens: 40, ActualCost: 100, InputLength: 100, MaxTokens: 100, ReservedCost: 400,
			UsageChallenged: true, UsageChallengeOpenedAtMs: readAt.Add(-time.Minute).UnixMilli(),
			UsageChallengeClosure: types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU}},
	}
	var sql strings.Builder
	writeDiff := func(nonce uint64, transactions ...*types.DevshardTx) {
		wire, err := proto.Marshal(&types.DiffContent{Txs: transactions})
		require.NoError(t, err)
		fmt.Fprintf(&sql, "7\t%d\t%064x\t%s\n", nonce, nonce, hex.EncodeToString(wire))
	}
	for _, row := range inferences {
		record := row.Record
		start := &types.MsgStartInference{InferenceId: row.Nonce, Model: record.Model, InputLength: record.InputLength, MaxTokens: record.MaxTokens}
		writeDiff(row.Nonce, &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: start}})
		finish := &types.MsgFinishInference{EscrowId: "7", InferenceId: row.Nonce, ExecutorSlot: record.ExecutorSlot, ResponseHash: record.ResponseHash, ServedHash: record.ServedHash, InputTokens: record.InputTokens, OutputTokens: record.OutputTokens}
		preimage, err := types.CanonicalSignedBytes(finish)
		require.NoError(t, err)
		if record.ExecutorSlot == 0 {
			finish.ProposerSig, err = honestSigner.Sign(preimage)
		} else {
			finish.ProposerSig, err = faultySigner.Sign(preimage)
		}
		require.NoError(t, err)
		writeDiff(row.Nonce+1, &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}})
	}
	writeDiff(7, &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{InferenceId: 5, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES}}})
	vote := &types.UsageChallengeVote{VoterSlot: 0, Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, Method: types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, Fault: types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED}
	preimage, err := types.UsageChallengeVotePreimage("7", 5, dishonestHash, vote)
	require.NoError(t, err)
	vote.Signature, err = honestSigner.Sign(preimage)
	require.NoError(t, err)
	writeDiff(8, &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{InferenceId: 5, Votes: []*types.UsageChallengeVote{vote}}}})
	journal, err := parseMoneyDiffs("postgres-a", sql.String())
	require.NoError(t, err)
	require.Len(t, journal.Finishes, 2)
	require.Len(t, journal.Batches, 1)
	stores := moneyHostStores(map[string]moneyHostJournal{"postgres-a": journal}, map[string][]string{"postgres-a": {honestSigner.Address(), faultySigner.Address()}})
	var journals moneyJournals
	require.NoError(t, json.Unmarshal([]byte(`{"nodes":{
		"ml-a":{"records":[{"request_id":"gw-a","prompt_request":"client-a","seed":3,"model":"mock","produced":5,"prompt_usage":10,"output_usage":8,"has_usage":true,"complete":true}]},
		"ml-b":{"records":[
			{"request_id":"gw-b","prompt_request":"client-b","seed":5,"model":"mock","produced":5,"prompt_usage":10,"output_usage":40,"has_usage":true,"complete":true,"fault":"output_overclaim"},
			{"request_id":"gw-b","prompt_request":"client-b","seed":5,"model":"mock","produced":5,"replay":true}
		]}
	}}`), &journals))
	started := readAt.Add(-time.Minute)
	journals.Nodes["ml-a"].Records[0].StartedAt = started
	journals.Nodes["ml-b"].Records[0].StartedAt = started
	escrow := moneyEscrow{
		ID: "7", Nonce: 8, Balance: 938, Fees: 26, ReadAt: readAt, Inferences: inferences,
		Config:    types.SessionConfig{TokenPrice: 2, CreateDevshardFee: 2, FeePerNonce: 3},
		Group:     []types.SlotAssignment{{SlotID: 0, ValidatorAddress: honestSigner.Address()}, {SlotID: 1, ValidatorAddress: faultySigner.Address()}},
		HostStats: []moneyHostStats{{Slot: 0, HostStats: types.HostStats{Cost: 36}}, {Slot: 1, HostStats: types.HostStats{Invalid: 1}}},
	}
	return InvariantInputs{
		Money:    &moneyEnd{Escrows: map[string]moneyEscrow{"7": escrow}, Stores: stores, Transactions: journal.Transactions, Finishes: journal.Finishes, Batches: journal.Batches, Allocations: map[string]uint64{"ml-a": 2}},
		MoneyLog: logs, MLExecutions: journals, Escrows: []ledgerface.EscrowView{{ID: 7, Amount: 1000}},
		Hosts:     hosts,
		Events:    []EventRecord{{ID: "output", Action: "ml_fault", Target: "ml-b", StartedAt: &started, EndedAt: &readAt, Params: map[string]any{"patch": map[string]any{"overclaim_output_rate": 0.25}}}},
		NodeHosts: map[string]string{"ml-a": "host-a", "ml-b": "host-b"},
		Requests: []RequestResult{
			{RequestID: "client-a", GatewayRequestID: "gw-a", Status: 200},
			{RequestID: "client-b", GatewayRequestID: "gw-b", Status: 502},
			{RequestID: "client-cache", GatewayRequestID: "gw-cache", Status: 200},
		},
	}
}

// warmupHonest turns the honest attempt into the gateway's own warm-up: no attempt line and no client marker.
func warmupHonest(input *InvariantInputs) {
	key := moneyInferenceKey{"7", 3}
	delete(input.MoneyLog.Attempts, key)
	record := &input.MLExecutions.Nodes["ml-a"].Records[0]
	record.RequestID, record.PromptRequest, record.Model = "req-own", "", "test-model"
	model := input.Money.Escrows[key.Escrow].Inferences[0].Record.Model
	input.MoneyLog.Warmups[key] = []string{model}
	for i := range input.MoneyLog.Leases {
		lease := &input.MoneyLog.Leases[i]
		if lease.ID == "lock-execute" {
			lease.Escrow, lease.Request, lease.Model = key.Escrow, record.RequestID, model
		}
	}
}

// Test flow:
//  1. Build signed stored diffs and matching gateway, mock and ledger evidence.
//  2. Judge honest, compacted and mutated evidence across all opt-in checks.
//  3. Require expected verdicts and precise evidence failures.
func TestMoneyInvariants(t *testing.T) {
	honest := moneyInferenceKey{"7", 3}
	dishonest := moneyInferenceKey{"7", 5}
	type moneyCase struct {
		name      string
		check     string
		change    func(*InvariantInputs)
		notJudged bool
		want      string
	}
	cases := []moneyCase{
		{"paid usage exceeds tolerance", paidOutputCheck, func(input *InvariantInputs) {
			node := input.MLExecutions.Nodes["ml-a"]
			node.Records[0].Produced = 4
		}, false, "claimed 8 output tokens, produced 4"},
		{"missing ML execution", paidOutputCheck, func(input *InvariantInputs) {
			input.MLExecutions.Nodes["ml-a"] = mockopenai.ExecutionJournal{Records: []mockopenai.ExecutionRecord{}}
		}, true, "ML execution missing"},
		{"journal overflow", paidOutputCheck, func(input *InvariantInputs) {
			node := input.MLExecutions.Nodes["ml-a"]
			node.Dropped++
			input.MLExecutions.Nodes["ml-a"] = node
		}, true, "journal dropped=1"},
		{"ambiguous execution above limit", paidOutputCheck, func(input *InvariantInputs) {
			node := input.MLExecutions.Nodes["ml-a"]
			node.Records = append(node.Records, node.Records[0])
			input.MLExecutions.Nodes["ml-a"] = node
		}, false, "ML execution missing or duplicated"},
		{"honest Finish was disputed", guiltyDisputesCheck, func(input *InvariantInputs) {
			input.MoneyLog.Openings[honest] = []string{"stream_unbound"}
			input.MoneyLog.Polls[honest] = "cpu_closed"
		}, false, "honest execution was disputed"},
		{"honest Finish was invalidated", guiltyDisputesCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].Inferences[0].Record.Status = types.StatusInvalidated
		}, false, "honest execution was disputed or invalidated"},
		{"dishonest Finish was kept", guiltyDisputesCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].Inferences[1].Record.Status = types.StatusFinished
		}, false, "was not refunded"},
		{"configured fault never occurred", guiltyDisputesCheck, func(input *InvariantInputs) {
			input.Events = []EventRecord{{Action: "ml_fault", Params: map[string]any{"patch": map[string]any{"empty_stream_rate": 0.1}}}}
		}, false, "empty_stream produced no matched Finish"},
		{"double closing batch", refundsOnceCheck, func(input *InvariantInputs) {
			batch := input.Money.Batches[0]
			batch.Diff++
			input.Money.Batches = append(input.Money.Batches, batch)
		}, false, "2 applied CPU closing batches"},
		{"no refund", refundsOnceCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].Inferences[1].Record.Status = types.StatusFinished
		}, false, "kept its Finish charge"},
		{"threshold equality", refundsOnceCheck, func(input *InvariantInputs) {
			escrow := input.Money.Escrows["7"]
			escrow.Config.VoteThreshold = 1
			input.Money.Escrows["7"] = escrow
		}, false, "did not exceed the vote threshold"},
		{"wrong Finish charge", refundsOnceCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].Inferences[1].Record.ActualCost++
		}, false, "does not match the reserved charge"},
		{"wrong fees", refundsOnceCheck, func(input *InvariantInputs) {
			escrow := input.Money.Escrows["7"]
			escrow.Fees++
			escrow.Balance--
			input.Money.Escrows["7"] = escrow
		}, false, "fees=27 want=26"},
		{"wrong payout and invalid counter", refundsOnceCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].HostStats[1].Cost = 100
			input.Money.Escrows["7"].HostStats[1].Invalid = 2
		}, false, "payout=100 want=0 invalid=2 want=1"},
		{"double balance credit", refundsOnceCheck, func(input *InvariantInputs) {
			escrow := input.Money.Escrows["7"]
			escrow.Balance += 100
			input.Money.Escrows["7"] = escrow
		}, false, "debits exceed deposit"},
		{"missing closing evidence", refundsOnceCheck, func(input *InvariantInputs) {
			input.Money.Batches = nil
		}, true, "no closing batch in host diffs"},
		{"200 with no host Finish", servedFinishCheck, func(input *InvariantInputs) {
			input.Money.Finishes = input.Money.Finishes[1:]
		}, false, "signed host Finish missing"},
		{"200 with divergent Finish", servedFinishCheck, func(input *InvariantInputs) {
			input.Money.Finishes[0].Finish.OutputTokens++
		}, false, "Finish disagrees"},
		{"host history unavailable", servedFinishCheck, func(input *InvariantInputs) {
			input.Money.HostErrors = []string{"host database unavailable"}
		}, true, "host database unavailable"},
		{"missing gateway request", servedFinishCheck, func(input *InvariantInputs) {
			delete(input.MoneyLog.Requests, "gw-a")
		}, true, "request completion unavailable"},
		{"no host served 200", servedFinishCheck, func(input *InvariantInputs) {
			input.Requests[0].Status = 502
		}, true, "judged=0"},
		{"render lease not released", returnedLeasesCheck, func(input *InvariantInputs) {
			input.MoneyLog.Leases = input.MoneyLog.Leases[:3]
		}, false, "lock-render has releases []"},
		{"lease released by the wrong node", returnedLeasesCheck, func(input *InvariantInputs) {
			input.MoneyLog.Leases[3].Node = "ml-b"
		}, false, "lock-render has releases [ml-b]"},
		{"double release", returnedLeasesCheck, func(input *InvariantInputs) {
			input.MoneyLog.Leases = append(input.MoneyLog.Leases, input.MoneyLog.Leases[3])
		}, false, "lock-render has releases [ml-a ml-a]"},
		{"acquire log lost", returnedLeasesCheck, func(input *InvariantInputs) {
			input.MoneyLog.Leases = input.MoneyLog.Leases[1:]
		}, true, "acquire log count disagrees"},
		{"old dispute left open after poll ended", closedDisputesCheck, func(input *InvariantInputs) {
			record := &input.Money.Escrows["7"].Inferences[1].Record
			record.Status, record.UsageChallengeClosure = types.StatusFinished, 0
			record.UsageChallengeOpenedAtMs -= (30 * time.Minute).Milliseconds()
		}, false, "open"},
		{"no dispute opening", closedDisputesCheck, func(input *InvariantInputs) {
			delete(input.MoneyLog.Openings, dishonest)
			input.Money.Transactions = slices.DeleteFunc(input.Money.Transactions, func(row moneyHostTransaction) bool { return row.Tx.GetUsageChallenge() != nil })
			input.Money.Escrows["7"].Inferences[1].Record.UsageChallenged = false
		}, true, "judged=0"},
		{"dispute age unavailable", closedDisputesCheck, func(input *InvariantInputs) {
			record := &input.Money.Escrows["7"].Inferences[1].Record
			record.Status, record.UsageChallengeClosure, record.UsageChallengeOpenedAtMs = types.StatusFinished, 0, 0
			delete(input.MoneyLog.Polls, dishonest)
		}, true, "no applied closure or comparable floor"},
	}
	seal := func(input *InvariantInputs) {
		record := &input.Money.Escrows["7"].Inferences[1].Record
		record.ServedHash, record.UsageChallenged, record.UsageChallengeOpenedAtMs, record.UsageChallengeClosure = nil, false, 0, 0
	}
	cases = append(cases, []moneyCase{
		{"sealed Finish disagrees", paidOutputCheck, func(input *InvariantInputs) {
			seal(input)
			input.Money.Finishes[1].Finish.OutputTokens--
		}, false, "Finish disagrees"},
		{"sealed honest Finish was disputed", guiltyDisputesCheck, func(input *InvariantInputs) {
			seal(input)
			input.MLExecutions.Nodes["ml-b"].Records[0].Fault = ""
		}, false, "honest execution was disputed"},
		{"double closing batch of a sealed record", refundsOnceCheck, func(input *InvariantInputs) {
			seal(input)
			batch := input.Money.Batches[0]
			batch.Diff++
			input.Money.Batches = append(input.Money.Batches, batch)
		}, false, "2 applied CPU closing batches"},
		{"sealed record without closing evidence", refundsOnceCheck, func(input *InvariantInputs) {
			seal(input)
			input.Money.Batches = nil
		}, true, "no closing batch in host diffs"},
		{"sealed record closed by ML with a CPU batch", refundsOnceCheck, func(input *InvariantInputs) {
			seal(input)
			input.MoneyLog.Polls[dishonest] = "ml_closed"
		}, false, "1 applied CPU closing batches"},
		{"sealed before the dispute finished", closedDisputesCheck, func(input *InvariantInputs) {
			seal(input)
			delete(input.MoneyLog.Polls, dishonest)
			input.Money.Batches = nil
			input.Money.Escrows["7"].Inferences[1].Record.Status = types.StatusFinished
		}, false, "sealed before its dispute finished"},
		{"client request without an attempt line", paidOutputCheck, func(input *InvariantInputs) {
			delete(input.MoneyLog.Attempts, honest)
		}, true, "gateway attempt missing"},
		{"live record with another served hash", paidOutputCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].Inferences[0].Record.ServedHash = []byte(strings.Repeat("x", 32))
		}, false, "host Finish disagrees with escrow record"},
		{"hosts hold different Finishes", paidOutputCheck, func(input *InvariantInputs) {
			input.Money.Stores["postgres-b"] = moneyHostStore{Participants: []string{input.Hosts[0].Participant}}
			other := input.Money.Finishes[0]
			other.Service = "postgres-b"
			other.Diff++
			input.Money.Finishes = append(input.Money.Finishes, other)
		}, false, "conflicting or repeated host Finish"},
		{"unsigned Finish", paidOutputCheck, func(input *InvariantInputs) {
			input.Money.Finishes[0].Finish.ProposerSig = nil
		}, true, "host Finish has no signature"},
		{"Finish claims other tokens than the ML node", paidOutputCheck, func(input *InvariantInputs) {
			input.MLExecutions.Nodes["ml-a"].Records[0].OutputUsage--
		}, false, "ML usage disagrees"},
		{"input overclaim without a CPU render", guiltyDisputesCheck, func(input *InvariantInputs) {
			input.MLExecutions.Nodes["ml-b"].Records[0].Fault = mockopenai.FaultInputOverclaim
			input.Events = []EventRecord{{Action: "ml_fault", Params: map[string]any{"patch": map[string]any{"overclaim_input_rate": 0.1}}}}
		}, false, "produced no CPU render"},
		{"one address votes with two slots", refundsOnceCheck, func(input *InvariantInputs) {
			escrow := input.Money.Escrows["7"]
			escrow.Group = append(escrow.Group, types.SlotAssignment{SlotID: 2, ValidatorAddress: input.Hosts[0].Participant})
			input.Money.Escrows["7"] = escrow
			input.Money.Batches[0].ViolatingSlots = []uint32{0, 2}
		}, false, "did not exceed the vote threshold"},
		{"wrong payout", refundsOnceCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].HostStats[0].Cost++
		}, false, "payout=37 want=36 invalid=0 want=0"},
		{"wrong invalid counter", refundsOnceCheck, func(input *InvariantInputs) {
			input.Money.Escrows["7"].HostStats[1].Invalid++
		}, false, "payout=0 want=0 invalid=2 want=1"},
		{"escrow lost coins", refundsOnceCheck, func(input *InvariantInputs) {
			escrow := input.Money.Escrows["7"]
			escrow.Balance -= 5
			input.Money.Escrows["7"] = escrow
		}, false, "escrow has 5 unaccounted"},
		{"answer from another host", servedFinishCheck, func(input *InvariantInputs) {
			input.MoneyLog.Winners["gw-a"][0].Host = "faulty"
		}, false, "winner disagrees with escrow executor"},
		{"warm-up claimed more than it produced", paidOutputCheck, func(input *InvariantInputs) {
			warmupHonest(input)
			input.MLExecutions.Nodes["ml-a"].Records[0].Produced = 4
		}, false, "claimed 8 output tokens, produced 4"},
		{"warm-up lease failure cannot be budgeted", paidOutputCheck, func(input *InvariantInputs) {
			warmupHonest(input)
			input.MoneyUnmatched = 0.99
			input.MoneyLog.Leases[1].Outcome = "FAILURE"
		}, false, "expected one successful release"},
	}...)
	for _, evaluator := range invariantEvaluators {
		if !isMoneyCheck(evaluator.name) {
			continue
		}
		t.Run(evaluator.name+"/sealed", func(t *testing.T) {
			input := moneyFixture(t)
			seal(&input)
			checks, _ := evaluator.fn(newInvariantContext(input))
			require.True(t, checks[0].Passed, "%+v", checks[0])
		})
		if evaluator.name == paidOutputCheck || evaluator.name == guiltyDisputesCheck {
			t.Run(evaluator.name+"/warm-up", func(t *testing.T) {
				input := moneyFixture(t)
				warmupHonest(&input)
				checks, _ := evaluator.fn(newInvariantContext(input))
				require.True(t, checks[0].Passed, "%+v", checks[0])
			})
		}
		t.Run(evaluator.name+"/good", func(t *testing.T) {
			input := moneyFixture(t)
			input.Settings.Checks = []string{evaluator.name}
			checks, report := evaluateInvariants(input)
			require.Len(t, checks, 1)
			require.True(t, checks[0].Passed, "%+v", checks[0])
			switch evaluator.name {
			case servedFinishCheck:
				table := report.Tables[evaluator.name].(moneyTable)
				require.Equal(t, 1, table.Counts["cache_or_adopted"])
				require.Equal(t, 1, table.Counts["single_replica_finish"])
			case paidOutputCheck:
				require.Len(t, report.Tables[evaluator.name].(moneyTable).Rows, 1)
			}
		})
		for _, testCase := range cases {
			if testCase.check != evaluator.name {
				continue
			}
			t.Run(evaluator.name+"/"+testCase.name, func(t *testing.T) {
				input := moneyFixture(t)
				testCase.change(&input)
				checks, _ := evaluator.fn(newInvariantContext(input))
				require.Len(t, checks, 1)
				require.False(t, checks[0].Passed)
				require.Equal(t, testCase.notJudged, checks[0].Status == statusNotJudged)
				require.Contains(t, checks[0].Actual+" "+checks[0].Details, testCase.want)
			})
		}
	}
}

func TestMoneyWarmupExecutionLeases(t *testing.T) {
	tests := []struct {
		name, host, node         string
		inference, execution     string
		warmup, acquire, release string
		replayHost, replayNode   string
		replay                   string
	}{
		{
			name: "24 December dispute wave", host: "versiond-4", node: "mock-openai-4",
			inference: `{"nonce":8,"record":{"status":2,"executor_slot":3,"model":"deepseek-ai/DeepSeek-V4-Flash-0731","response_hash":"JIJaCRg3tgBysCwj+4zaGc77zIV3/2cK17bmRXrYr6A=","input_length":59,"max_tokens":1,"input_tokens":50,"output_tokens":1,"actual_cost":5100}}`,
			execution: `{"request_id":"req-1798102585050499672-15","prompt_request":"","seed":8,"model":"test-model","replay":false,"started_at":"2026-12-24T08:56:25.090837983Z","produced":1,"prompt_usage":50,"output_usage":1,"has_usage":true,"complete":true}`,
			warmup:    `gateway-1 | {"time":"2026-12-24T08:56:27.644340104Z","msg":"escrow warmed","escrow":"1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","nonce":8,"served":true}`,
			acquire:   `mock-dapi-1 | {"time":"2026-12-24T08:56:25.087643145Z","msg":"mlnode_acquire","stage":"mlnode_acquire","outcome":"acquired","node_id":"mock-openai-4","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","escrow_id":"1","request_id":"req-1798102585050499672-15"}`,
			release:   `mock-dapi-1 | {"time":"2026-12-24T08:56:25.092088677Z","msg":"mlnode_release","stage":"mlnode_release","outcome":"SUCCESS","released":true,"node_id":"mock-openai-4","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","request_id":"req-1798102585050499672-15"}`,
		},
		{
			name: "24 December honest", host: "versiond-5", node: "mock-openai-5",
			inference: `{"nonce":9,"record":{"status":2,"executor_slot":4,"model":"deepseek-ai/DeepSeek-V4-Flash-0731","response_hash":"z8qyf0iui1EvcrJvfgjlgkFVIU7l7+lzTrqhRVX9mew=","input_length":59,"max_tokens":1,"input_tokens":50,"output_tokens":1,"actual_cost":5100}}`,
			execution: `{"request_id":"req-1798104200658669517-14","prompt_request":"","seed":9,"model":"test-model","replay":false,"started_at":"2026-12-24T09:23:20.682983966Z","produced":1,"prompt_usage":50,"output_usage":1,"has_usage":true,"complete":true}`,
			warmup:    `gateway-1 | {"time":"2026-12-24T09:23:24.80257375Z","msg":"escrow warmed","escrow":"1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","nonce":9,"served":true}`,
			acquire:   `mock-dapi-1 | {"time":"2026-12-24T09:23:20.680843864Z","msg":"mlnode_acquire","stage":"mlnode_acquire","outcome":"acquired","node_id":"mock-openai-5","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","escrow_id":"1","request_id":"req-1798104200658669517-14"}`,
			release:   `mock-dapi-1 | {"time":"2026-12-24T09:23:20.684122457Z","msg":"mlnode_release","stage":"mlnode_release","outcome":"SUCCESS","released":true,"node_id":"mock-openai-5","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","request_id":"req-1798104200658669517-14"}`,

			replayHost: "versiond-4", replayNode: "mock-openai-4",
			replay: `{"request_id":"validate-9","prompt_request":"","seed":9,"model":"test-model","replay":true,"started_at":"2026-12-24T09:23:25.976792336Z","produced":1,"prompt_usage":92,"output_usage":1,"has_usage":true,"complete":true}`,
		},
		{
			name: "23 December dispute wave", host: "versiond-5", node: "mock-openai-5",
			inference: `{"nonce":9,"record":{"status":2,"executor_slot":4,"model":"deepseek-ai/DeepSeek-V4-Flash-0731","response_hash":"+B1h1/w1EfRT77UHPxgvnscYIlCSP2AMjHcqsaRzlJ0=","input_length":59,"max_tokens":1,"input_tokens":50,"output_tokens":1,"actual_cost":5100}}`,
			execution: `{"request_id":"req-1798037954502768589-12","prompt_request":"","seed":9,"model":"test-model","replay":false,"produced":1,"prompt_usage":50,"output_usage":1,"has_usage":true,"complete":true}`,
			warmup:    `gateway-1 | {"time":"2026-12-23T14:59:16.384484358Z","msg":"escrow warmed","escrow":"1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","nonce":9,"served":true}`,
			acquire:   `mock-dapi-1 | {"time":"2026-12-23T14:59:14.51988092Z","msg":"mlnode_acquire","stage":"mlnode_acquire","outcome":"acquired","node_id":"mock-openai-5","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","escrow_id":"1","request_id":"req-1798037954502768589-12"}`,
			release:   `mock-dapi-1 | {"time":"2026-12-23T14:59:14.523188201Z","msg":"mlnode_release","stage":"mlnode_release","outcome":"SUCCESS","released":true,"node_id":"mock-openai-5","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","request_id":"req-1798037954502768589-12"}`,
		},
		{
			name: "23 December honest", host: "versiond-1", node: "mock-openai-1",
			inference: `{"nonce":10,"record":{"status":2,"executor_slot":0,"model":"deepseek-ai/DeepSeek-V4-Flash-0731","response_hash":"GDzyMqD3TKTZMwMIGrqwY3sN7kInn//k79ob4KOtdC4=","input_length":59,"max_tokens":1,"input_tokens":50,"output_tokens":1,"actual_cost":5100}}`,
			execution: `{"request_id":"req-1798039256076305596-9","prompt_request":"","seed":10,"model":"test-model","replay":false,"produced":1,"prompt_usage":50,"output_usage":1,"has_usage":true,"complete":true}`,
			warmup:    `gateway-1 | {"time":"2026-12-23T15:20:56.289369617Z","msg":"escrow warmed","escrow":"1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","nonce":10,"served":true}`,
			acquire:   `mock-dapi-1 | {"time":"2026-12-23T15:20:56.254616769Z","msg":"mlnode_acquire","stage":"mlnode_acquire","outcome":"acquired","node_id":"mock-openai-1","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","model":"deepseek-ai/DeepSeek-V4-Flash-0731","escrow_id":"1","request_id":"req-1798039256076305596-9"}`,
			release:   `mock-dapi-1 | {"time":"2026-12-23T15:20:56.258575456Z","msg":"mlnode_release","stage":"mlnode_release","outcome":"SUCCESS","released":true,"node_id":"mock-openai-1","lock_id":"mock-deepseek-ai/DeepSeek-V4-Flash-0731-1","request_id":"req-1798039256076305596-9"}`,

			replayHost: "versiond-3", replayNode: "mock-openai-3",
			replay: `{"request_id":"validate-10","prompt_request":"","seed":10,"model":"test-model","replay":true,"produced":1,"prompt_usage":93,"output_usage":1,"has_usage":true,"complete":true}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var inference moneyGatewayInference
			require.NoError(t, json.Unmarshal([]byte(test.inference), &inference))
			var execution mockopenai.ExecutionRecord
			require.NoError(t, json.Unmarshal([]byte(test.execution), &execution))
			key := moneyInferenceKey{"1", inference.Nonce}
			slot := inference.Record.ExecutorSlot
			group := make([]types.SlotAssignment, slot+1)
			group[slot] = types.SlotAssignment{SlotID: slot, ValidatorAddress: "executor"}
			input := InvariantInputs{
				Money: &moneyEnd{Escrows: map[string]moneyEscrow{
					key.Escrow: {Group: group, Inferences: []moneyGatewayInference{inference}},
				}},
				Hosts:     []InvariantHost{{ID: test.host, Participant: "executor"}},
				NodeHosts: map[string]string{test.node: test.host},
				MLExecutions: moneyJournals{Nodes: map[string]mockopenai.ExecutionJournal{
					test.node: {Records: []mockopenai.ExecutionRecord{execution}},
				}},
			}
			if test.replay != "" {
				var replay mockopenai.ExecutionRecord
				require.NoError(t, json.Unmarshal([]byte(test.replay), &replay))
				input.NodeHosts[test.replayNode] = test.replayHost
				input.MLExecutions.Nodes[test.replayNode] = mockopenai.ExecutionJournal{Records: []mockopenai.ExecutionRecord{replay}}
			}
			cases := []struct {
				name, acquire, release, problem string
				invalidIdentity                 bool
			}{
				{"archived evidence", test.acquire, test.release, "", false},
				{"missing acquire", "", test.release, "found 0", false},
				{"duplicate acquire", test.acquire + "\n" + test.acquire, test.release, "found 2", false},
				{"different escrow", strings.Replace(test.acquire, `"escrow_id":"1"`, `"escrow_id":"2"`, 1), test.release, "found 0", false},
				{"wrong acquire model", strings.Replace(test.acquire, `"model":"`+inference.Record.Model+`"`, `"model":"other-model"`, 1), test.release, "does not match inference model", false},
				{"missing release", test.acquire, "", "expected one successful release", false},
				{"failed release", test.acquire, strings.Replace(test.release, `"released":true`, `"released":false`, 1), "expected one successful release", false},
				{"wrong release outcome", test.acquire, strings.Replace(test.release, `"outcome":"SUCCESS"`, `"outcome":"FAILURE"`, 1), "expected one successful release", false},
				{"release for another request", test.acquire, strings.Replace(test.release, execution.RequestID, "other-request", 1), "expected one successful release", false},
				{"invalid ML identity", test.acquire, test.release, "invalid_identity=true", true},
			}
			for _, testCase := range cases {
				t.Run(testCase.name, func(t *testing.T) {
					log := test.warmup + "\n" + testCase.acquire + "\n" + testCase.release
					var err error
					input.MoneyLog, err = parseMoneyLog(bufio.NewScanner(strings.NewReader(log)))
					require.NoError(t, err)
					input.MLExecutions.Nodes[test.node].Records[0].InvalidIdentity = testCase.invalidIdentity
					c := newInvariantContext(input)
					attempt, got, ambiguous, problem := c.executionFor(key, inference.Record)
					if testCase.problem != "" {
						require.True(t, ambiguous)
						require.Contains(t, problem, testCase.problem)
						return
					}
					require.Empty(t, problem)
					require.False(t, ambiguous)
					require.Equal(t, test.node, attempt.Node)
					require.Equal(t, execution.RequestID, got.RequestID)
					if test.replay != "" {
						require.Empty(t, c.moneyIndex().probes[moneyExecutionKey{Nonce: key.Nonce, Host: test.replayHost}])
					}
				})
			}
		})
	}
}

// Test flow:
//  1. Replace CPU closure by signed ML invalidation history.
//  2. Evaluate closure before and during a gateway opening.
//  3. Reconcile an escrow with only ML-first refunds, then keep the invalidated payout and require failure.
func TestMoneyMLReplayRefundsFirst(t *testing.T) {
	key := moneyInferenceKey{"7", 5}
	sealedByML := func(input *InvariantInputs) {
		record := &input.Money.Escrows["7"].Inferences[1].Record
		record.ServedHash, record.UsageChallenged, record.UsageChallengeOpenedAtMs, record.UsageChallengeClosure = nil, false, 0, 0
		record.ValidatedBy.Set(0)
		delete(input.MoneyLog.Polls, key)
		input.Money.Batches = nil
		verifier, err := signing.SignerFromHex(moneyVerifierTestKey)
		require.NoError(t, err)
		honest, err := signing.SignerFromHex(moneyHonestTestKey)
		require.NoError(t, err)
		escrow := input.Money.Escrows["7"]
		escrow.Group = append(escrow.Group, types.SlotAssignment{SlotID: 2, ValidatorAddress: verifier.Address()})
		escrow.HostStats = append(escrow.HostStats, moneyHostStats{Slot: 2})
		input.Money.Escrows["7"] = escrow
		first := &types.MsgValidation{InferenceId: key.Nonce, EscrowId: key.Escrow, ValidatorSlot: 0}
		preimage, err := types.CanonicalSignedBytes(first)
		require.NoError(t, err)
		first.ProposerSig, err = honest.Sign(preimage)
		require.NoError(t, err)
		second := &types.MsgValidationVote{InferenceId: key.Nonce, EscrowId: key.Escrow, VoterSlot: 2}
		preimage, err = types.CanonicalSignedBytes(second)
		require.NoError(t, err)
		second.ProposerSig, err = verifier.Sign(preimage)
		require.NoError(t, err)
		input.Money.Transactions = append(input.Money.Transactions, moneyHostTransaction{Service: "postgres-a", Escrow: "7", Diff: 7, Index: 1, Tx: &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: first}}},
			moneyHostTransaction{Service: "postgres-a", Escrow: "7", Diff: 8, Index: 0, Tx: &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: second}}})
	}
	t.Run("before the opening", func(t *testing.T) {
		input := moneyFixture(t)
		sealedByML(&input)
		delete(input.MoneyLog.Openings, key)
		input.Money.Transactions = slices.DeleteFunc(input.Money.Transactions, func(row moneyHostTransaction) bool { return row.Tx.GetUsageChallenge() != nil })
		checks, report := evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
		require.True(t, checks[0].Passed, "%+v", checks[0])
		require.Equal(t, 1, report.(moneyTable).Counts["refunded_by_ml_replay"])
		checks, _ = evalDisputeRefundsOnce(newInvariantContext(input))
		require.True(t, checks[0].Passed, checks[0].Details)
		escrow := input.Money.Escrows["7"]
		escrow.HostStats[1].Cost = escrow.Inferences[1].Record.ActualCost
		escrow.Balance -= escrow.HostStats[1].Cost
		input.Money.Escrows["7"] = escrow
		checks, _ = evalDisputeRefundsOnce(newInvariantContext(input))
		require.False(t, checks[0].Passed)
		require.Contains(t, checks[0].Details, "payout=100 want=0")
	})
	t.Run("in the diff of the opening", func(t *testing.T) {
		input := moneyFixture(t)
		sealedByML(&input)
		for _, evaluate := range []func(*invariantContext) ([]AssertionResult, any){evalDisputesChargeOnlyTheGuilty, evalDisputeRefundsOnce, evalDisputesClosedInTime} {
			checks, _ := evaluate(newInvariantContext(input))
			require.True(t, checks[0].Passed, "%+v", checks[0])
		}
	})
}

// Test flow:
//  1. Duplicate the sole paid attempt while retaining a refunded Finish.
//  2. Require unknown paid evidence to prevent a pass.
func TestMoneyPaidAmbiguityExcludesRefunds(t *testing.T) {
	input := moneyFixture(t)
	input.MoneyUnmatched = 0.99
	key := moneyInferenceKey{"7", 3}
	input.MoneyLog.Attempts[key] = append(input.MoneyLog.Attempts[key], input.MoneyLog.Attempts[key][0])
	checks, report := evalPaidOutputWithinProduced(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.NotEqual(t, statusNotJudged, checks[0].Status)
	require.Len(t, report.(moneyTable).Unmatched, 1)
}

// Test flow:
//  1. Observe one valid served Finish and a second client with ambiguous completion evidence.
//  2. Require the ambiguity threshold to distinguish failure from NOT_JUDGED without allowing PASS.
func TestMoneyAmbiguityBelowLimitRemainsUnjudged(t *testing.T) {
	input := moneyFixture(t)
	input.Requests[1].Status = http.StatusOK
	input.MoneyLog.Requests["gw-b"] = []string{"served", "served"}
	input.MoneyLog.Winners["gw-b"] = input.MoneyLog.Attempts[moneyInferenceKey{"7", 5}]
	input.MoneyUnmatched = 0.75
	checks, report := evalServedRequestHasFinish(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Equal(t, statusNotJudged, checks[0].Status)
	require.Equal(t, 1, report.(moneyTable).Judged)
	require.Len(t, report.(moneyTable).Unmatched, 1)
	input.MoneyUnmatched = 0.25
	checks, _ = evalServedRequestHasFinish(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.NotEqual(t, statusNotJudged, checks[0].Status)
}

// Test flow:
//  1. Evaluate default invariant selection.
//  2. Confirm opt-in money checks are omitted.
func TestMoneyInputsAreOptIn(t *testing.T) {
	_, report := evaluateInvariants(passingInputs())
	for name := range report.Tables {
		require.False(t, isMoneyCheck(name), name)
	}
}

// Test flow:
//  1. Place the signed Finish at a peer matching the lagging executor's head.
//  2. Remove peer agreement and require a failure, even if an unrelated store agrees.
func TestMoneyServedFinishAllowsConsistentLaggingExecutor(t *testing.T) {
	input := moneyFixture(t)
	input.Money.Stores["postgres-a"] = moneyHostStore{Participants: []string{input.Hosts[1].Participant}}
	input.Money.Stores["postgres-b"] = moneyHostStore{
		Participants: []string{input.Hosts[0].Participant},
		Heads:        map[string]moneyHostHead{"7": {Nonce: 3, Peers: map[string]bool{"postgres-a": true}}},
	}
	checks, report := evalServedRequestHasFinish(newInvariantContext(input))
	require.True(t, checks[0].Passed, "%+v", checks[0])
	require.Equal(t, 1, report.(moneyTable).Counts["lagging_executor_agrees"])

	delete(input.Money.Stores["postgres-b"].Heads["7"].Peers, "postgres-a")
	checks, _ = evalServedRequestHasFinish(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "replica agreement")
	const outsider = "postgres-outsider"
	input.Money.Stores[outsider] = moneyHostStore{Participants: []string{"outsider"}}
	copy := input.Money.Finishes[0]
	copy.Service = outsider
	input.Money.Finishes = append(input.Money.Finishes, copy)
	input.Money.Stores["postgres-b"].Heads["7"].Peers[outsider] = true
	checks, _ = evalServedRequestHasFinish(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "replica agreement")
}

// Test flow:
//  1. Load both full and smoke variants of the honest and wave scenarios.
//  2. Verify the exact selected checks, node bindings, traffic, request and event contracts.
//  3. Check that the grouping and short-output inputs discriminate the incorrect token bounds.
func TestMoneyScenarioFiles(t *testing.T) {
	const (
		model          = "deepseek-ai/DeepSeek-V4-Flash-0731"
		maxTokens      = 96
		groupWidth     = 32
		shortOutput    = 4
		shortClaim     = 80
		fullClaim      = 448
		departureRatio = 0.02
	)
	commonChecks := []string{residentRootCheck, residentForkCheck, residentSettleCountCheck, residentMaxNonceCheck, "no-nonce-left-pending", paidOutputCheck, guiltyDisputesCheck, servedFinishCheck, returnedLeasesCheck, refundsOnceCheck}
	for _, name := range []string{"dispute-wave", "dispute-wave-smoke", "dispute-honest", "dispute-honest-smoke"} {
		t.Run(name, func(t *testing.T) {
			scenario, err := LoadScenario("scenarios/" + name + ".yaml")
			require.NoError(t, err)
			require.True(t, usesMoneyChecks(scenario))
			require.Equal(t, types.UsageChallengeProtocolVersion, scenario.Gateway.Protocol)
			require.Equal(t, "gateway", scenario.Gateway.Implementation)
			require.Equal(t, "per_participant", scenario.Topology.Storage)
			require.Equal(t, 5, scenario.Topology.Participants)
			require.Len(t, scenario.Topology.MockML.Nodes, 6)
			for index, node := range scenario.Topology.MockML.Nodes {
				require.Equal(t, MockMLNode{Name: fmt.Sprintf("mock-openai-%d", index), Host: fmt.Sprintf("versiond-%d", index), Profile: "prod-like"}, node)
			}
			require.Zero(t, scenario.Assertions.Invariants.MoneyUnmatched)
			require.Equal(t, 3*time.Minute, scenario.DrainDuration())
			request := scenario.Workload.Request
			require.Equal(t, model, request.Model)
			require.Equal(t, maxTokens, request.MaxTokens)
			require.True(t, request.Stream)
			require.True(t, request.Logprobs)
			require.Equal(t, 5, request.TopLogprobs)
			allowance, known := types.UsageAllowanceFor(model)
			require.True(t, known)
			midpoint, end := "7m30s", "15m"
			traffic := scenario.Workload.Traffic
			if strings.HasSuffix(name, "-smoke") {
				midpoint, end = "1m15s", "2m30s"
				require.Equal(t, "constant", traffic.Type)
				require.Equal(t, float64(8), traffic.RPS)
			} else {
				require.Equal(t, "stages", traffic.Type)
				require.Equal(t, float64(32), traffic.PeakRPS)
				require.Equal(t, []TrafficStage{{Duration: "1m", RPS: 8}, {Duration: "3m", RPS: 16}, {Duration: "8m", Peak: true}, {Duration: "3m", RPS: 16}}, traffic.Stages)
			}
			duration, err := time.ParseDuration(end)
			require.NoError(t, err)
			require.Equal(t, duration, scenario.Duration())
			events := scenario.Workload.Events
			for _, event := range events {
				require.Equal(t, "ml_fault", event.Action)
				require.Equal(t, "mock-openai-4", event.Target)
			}
			if strings.HasPrefix(name, "dispute-honest") {
				require.ElementsMatch(t, commonChecks, scenario.Assertions.Invariants.Checks)
				require.Equal(t, departureRatio, request.ClientLeaveRatio)
				require.Len(t, events, 1)
				require.Equal(t, "0s", events[0].At)
				require.Equal(t, end, events[0].Until)
				require.Equal(t, map[string]any{"tokens_per_chunk": groupWidth}, events[0].Params["patch"])
				claim := uint64(maxTokens / 4)
				require.Greater(t, claim, min(uint64(maxTokens), 2*(uint64((maxTokens+groupWidth-1)/groupWidth)+allowance.ServiceTokens)))
				return
			}
			require.ElementsMatch(t, append(slices.Clone(commonChecks), closedDisputesCheck), scenario.Assertions.Invariants.Checks)
			require.Zero(t, request.ClientLeaveRatio)
			require.Len(t, events, 2)
			require.Equal(t, "0s", events[0].At)
			require.Equal(t, midpoint, events[0].Until)
			require.Equal(t, midpoint, events[1].At)
			require.Equal(t, end, events[1].Until)
			patch := map[string]any{"overclaim_output_rate": 0.25, "overclaim_input_rate": 0.25, "empty_stream_rate": 0.125}
			require.Equal(t, patch, events[0].Params["patch"])
			patch["overclaim_output_short_tokens"] = shortOutput
			require.Equal(t, patch, events[1].Params["patch"])
			require.Greater(t, fullClaim, maxTokens)
			require.LessOrEqual(t, shortClaim, maxTokens)
			require.Greater(t, uint64(shortClaim), 2*(uint64(shortOutput)+allowance.ServiceTokens))
		})
	}
}

// Test flow:
//  1. Serve a streaming response with a gateway request ID.
//  2. Select early departure and require the body to close without reads, including in error accounting.
//  3. Exercise zero and intermediate ratios and the non-stream and non-200 exclusions.
func TestMoneyGeneratorRecordsGatewayIDAndClientDeparture(t *testing.T) {
	scenario, err := LoadScenario("scenarios/dispute-honest-smoke.yaml")
	require.NoError(t, err)
	const gatewayID = "gateway-chosen"
	const streamBody = "data: {\"choices\":[{\"delta\":{\"content\":\"token\"}}]}\n\ndata: [DONE]\n\n"
	for _, example := range []struct {
		name   string
		ratio  float64
		stream bool
		status int
		body   string
		leaves bool
	}{
		{"all leave", 1, true, http.StatusOK, streamBody, true},
		{"zero leaves", 0, true, http.StatusOK, streamBody, false},
		{"non-stream", 1, false, http.StatusOK, `{"choices":[{"message":{"content":"token"}}]}`, false},
		{"non-200", 1, true, http.StatusBadGateway, `{"error":"failed"}`, false},
	} {
		t.Run(example.name, func(t *testing.T) {
			scenario.Workload.Request.ClientLeaveRatio = example.ratio
			scenario.Workload.Request.Stream = example.stream
			body := &observedResponseBody{Reader: strings.NewReader(example.body)}
			client := &http.Client{Transport: moneyFixtureTransport(func(request *http.Request) (*http.Response, error) {
				require.NotEmpty(t, request.Header.Get("X-Request-Id"))
				header := make(http.Header)
				header.Set("X-Request-Id", gatewayID)
				return &http.Response{StatusCode: example.status, Header: header, Body: body}, nil
			})}
			result := executeRequest(context.Background(), GeneratorConfig{Scenario: scenario, GatewayURL: "http://fixture.invalid", Client: client}, 1)
			require.Equal(t, gatewayID, result.GatewayRequestID)
			require.Equal(t, example.status, result.Status)
			require.True(t, body.closed)
			summary := summarize(scenario, result.StartedAt, time.Second, []RequestResult{result})
			if example.leaves {
				require.Equal(t, "client_left", result.ErrorCategory)
				require.Zero(t, body.reads)
				require.Equal(t, 1, summary.Failed)
				require.Equal(t, float64(1), summary.ErrorRate)
			} else {
				require.NotEqual(t, "client_left", result.ErrorCategory)
				require.Positive(t, body.reads)
				if example.status == http.StatusOK {
					require.Equal(t, 1, summary.Completed)
				}
			}
		})
	}
	const intermediateRatio = 0.5
	const sampleCount = 32
	scenario.Workload.Request.ClientLeaveRatio = intermediateRatio
	selected := 0
	for index := uint64(0); index < sampleCount; index++ {
		expected := rand.New(rand.NewPCG(uint64(scenario.Seed), index)).Float64() < intermediateRatio
		require.Equal(t, expected, leaveClient(scenario, index))
		if expected {
			selected++
		}
	}
	require.Positive(t, selected)
	require.Less(t, selected, sampleCount)
}

type observedResponseBody struct {
	io.Reader
	reads  int
	closed bool
}

func (body *observedResponseBody) Read(buffer []byte) (int, error) {
	body.reads++
	return body.Reader.Read(buffer)
}

func (body *observedResponseBody) Close() error {
	body.closed = true
	return nil
}

// Test flow:
//  1. Save a complete money evidence fixture.
//  2. Evaluate it through stored-run invariants and remove the journal.
//  3. Require missing ML evidence to become unjudged.
func TestMoneySavedRunUsesArtifacts(t *testing.T) {
	input := moneyFixture(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "compose.log"), []byte(moneyFixtureLog(input)), 0o600))
	journals, err := json.Marshal(input.MLExecutions)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, executionJournalFile), journals, 0o600))
	var requests strings.Builder
	encoder := json.NewEncoder(&requests)
	for _, request := range input.Requests {
		require.NoError(t, encoder.Encode(request))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requests.jsonl"), []byte(requests.String()), 0o600))
	scenario, err := LoadScenario("scenarios/dispute-wave-smoke.yaml")
	require.NoError(t, err)
	scenario.Assertions.Invariants.Checks = []string{paidOutputCheck, guiltyDisputesCheck, refundsOnceCheck, servedFinishCheck, returnedLeasesCheck, closedDisputesCheck}
	scenario.Workload.Events = []Event{{ID: input.Events[0].ID, Action: input.Events[0].Action, Target: input.Events[0].Target, At: "0s", Until: scenario.Workload.Duration, Params: input.Events[0].Params}}
	scenario.Topology.MockML.Nodes = nil
	for node, host := range input.NodeHosts {
		scenario.Topology.MockML.Nodes = append(scenario.Topology.MockML.Nodes, MockMLNode{Name: node, Host: host})
	}
	inputs := RunInputs{
		Started: input.Money.Escrows["7"].ReadAt.Add(-scenario.Duration()),
		Hosts:   input.Hosts, Invariants: &invariantEndState{Money: input.Money, Escrows: input.Escrows},
	}
	checks, err := evaluateRunInvariants(dir, scenario, input.Events, inputs)
	require.NoError(t, err)
	require.Len(t, checks, 6)
	require.Empty(t, failedChecks(checks))

	require.NoError(t, os.Remove(filepath.Join(dir, executionJournalFile)))
	checks, err = evaluateRunInvariants(dir, scenario, input.Events, inputs)
	require.NoError(t, err)
	require.Len(t, failedChecks(checks), 2)
	for _, check := range failedChecks(checks) {
		require.Equal(t, statusNotJudged, check.Status)
		require.Contains(t, check.Details, executionJournalFile)
	}
}
