package e2e

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"devshard/e2e/testutil"
	"devshard/heightsync"
	"devshard/internal/e2econfig"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	testenvconfig "devshard/testenv/config"
	"devshard/testenv/mockchain/ledgerface"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

const (
	tamperedUsageSlot   = 1
	usageValidationRate = 1
	usageOpeningWait    = 2*user.TestQuietSettleDelay + heightsync.DefaultHeartbeatInterval
	usageAnswerWait     = state.UsageChallengeWindow + heightsync.DefaultHeartbeatInterval
)

// Test flow:
//  1. Request honest and altered streams and identify their nonces from wire events.
//  2. Poll inference status for the applied opening and signed answer, then check the recorded state.
//  3. Check host diffs and signed settlement costs against those nonces.
func TestE2E_UsageChallengeClosesWithASignedAnswer(t *testing.T) {
	for _, header := range []bool{false, true} {
		t.Run(timeoutClockSubtest(header), func(t *testing.T) {
			runUsageChallengeClosesWithASignedAnswer(t, header)
		})
	}
}

func runUsageChallengeClosesWithASignedAnswer(t *testing.T, header bool) {
	env, client := startFinalizingGatewayEnv(t, withHeightsyncTimeoutClock(usageChallengeEnvOptions(t), header))
	requireHostTimeoutClock(t, client, env, header)
	config := escrowConfig(t, client, env.escrowURL())
	require.Equal(t, header, config["HeightsyncTimeoutClock"])
	require.Equal(t, uint64(usageValidationRate), testutil.NumericField(t, config, "ValidationRate"))

	var disputed uint64
	var honest []uint64
	wantCosts := make(map[uint32]uint64)
	wantBindings := testutil.ServedBindings{"bound": 0, "mismatch": 0}
	for request := 0; request < 2*e2eHostCount && (disputed == 0 || len(honest) == 0); request++ {
		stream := testutil.SendStreamingCompletion(t, client, env.clientURL, fmt.Sprintf("usage challenge %d", request))
		nonce := usageStreamNonce(t, stream)
		tampered := testutil.StreamCarries(stream, `"content":"tampered"`)
		verdict := "bound"
		if tampered {
			require.Zero(t, disputed, "fixture sent another swapped stream before the honest control")
			disputed, verdict = nonce, "mismatch"
		} else {
			require.True(t, testutil.StreamCarries(stream, `"content":"hello"`), "honest stream %d: %v", nonce, stream.Events)
			honest = append(honest, nonce)
		}
		wantBindings[verdict]++
		bindings := testutil.WaitServedBindings(t, client, env.clientURL, usageOpeningWait, func(got testutil.ServedBindings) bool {
			return got[verdict] >= wantBindings[verdict]
		})
		require.Equal(t, wantBindings["mismatch"], bindings["mismatch"], "mismatch count after nonce %d", nonce)
		require.Equal(t, wantBindings["bound"], bindings["bound"], "bound count after nonce %d", nonce)

		wantState := "applied Finish"
		if tampered {
			wantState = "applied Finish and usage challenge opening"
		}
		record := waitUsageRecord(t, client, env.escrowURL(), nonce, usageOpeningWait, wantState, func(rec types.InferenceRecord) bool {
			return rec.Status == types.StatusFinished && (!tampered || rec.UsageChallenged)
		})
		require.Equal(t, types.StatusFinished, record.Status)
		require.Equal(t, tampered, record.UsageChallenged, "usage dispute state for nonce %d", nonce)
		require.Positive(t, record.ActualCost, "Finish cost for nonce %d", nonce)
		require.Equal(t, tampered, record.ExecutorSlot == tamperedUsageSlot, "executor of nonce %d", nonce)
		requireUsageNotSampledForML(t, nonce, record.ExecutorSlot)
		wantCosts[record.ExecutorSlot] += record.ActualCost
	}
	require.NotZero(t, disputed, "no swapped stream from slot %d", tamperedUsageSlot)
	require.NotEmpty(t, honest, "no honest control stream in the same escrow")

	record := waitUsageRecord(t, client, env.escrowURL(), disputed, usageAnswerWait, "CPU close from an applied VerifyUsageChallenge answer", func(rec types.InferenceRecord) bool {
		return rec.UsageChallengeClosure == types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU
	})
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, record.UsageChallengeClosure)
	require.Equal(t, types.StatusFinished, record.Status, "CPU-valid verification must preserve payment")
	require.Zero(t, record.ValidatedBy.Count(), "a sampled ML vote would confound CPU closure")

	wantTotal := uint64(0)
	for _, cost := range wantCosts {
		wantTotal += cost
	}
	stats := testutil.WaitEscrowHostStats(t, client, env.escrowURL(), usageOpeningWait, func(stats testutil.EscrowHostStats) bool {
		return stats.Cost >= wantTotal
	})
	require.Equal(t, wantTotal, stats.Cost, "applied cost must come from the observed client nonces")
	require.Zero(t, stats.Missed)

	settled := settleRetryingBusy(t, client, env.clientURL+"/v1/admin/devshards/"+defaultEscrowID+"/settle")
	require.Equal(t, http.StatusOK, settled.StatusCode, "settle: %s", settled.Body)
	txHash, ok := settled.JSON["tx_hash"].(string)
	require.True(t, ok, "settle reply has no transaction hash: %s", settled.Body)
	settlement := requireUsageSettlement(t, client, env, txHash, wantCosts)
	requireUsagePollMetrics(t, client, env.clientURL)

	for _, hostURL := range env.hostControlURLs {
		diffs := readUsageHostDiffs(t, client, hostURL, settlement.Nonce)
		requireUsageHostDiffs(t, diffs, disputed, honest, record)
		require.Equal(t, settlement.StateRoot, hex.EncodeToString(diffs[len(diffs)-1].PostStateRoot),
			"settlement state root must match the applied final diff on %s", hostURL)
	}
}

func usageChallengeEnvOptions(t *testing.T) e2eEnvOptions {
	t.Helper()
	raw, err := os.ReadFile("mock-chain-config.yaml")
	require.NoError(t, err)
	var file testenvconfig.File
	require.NoError(t, yaml.Unmarshal(raw, &file))
	file.Params.ValidationRate = usageValidationRate
	for i := range file.Escrows {
		file.Escrows[i].ValidationRate = usageValidationRate
	}
	config, err := yaml.Marshal(&file)
	require.NoError(t, err)
	const configPath = "/app/mock-chain-usage-config.yaml"
	return e2eEnvOptions{
		gatewayEnvOverrides: map[string]string{
			"GATEWAY_WARM_NEW_ESCROWS":                        "false",
			"GATEWAY_ENGINE_MAX_ATTEMPTS_PER_REQUEST":         "1",
			"GATEWAY_ENGINE_MAX_STARTED_ATTEMPTS_PER_REQUEST": "1",
		},
		hostEnv: map[string]string{
			e2econfig.StubInferenceProcessedStreamEnv: "true",
			"DEVSHARD_LOGPROBS_OPTIMIZATION_ENABLED":  "true",
			"DEVSHARD_VALIDATION_RATE":                strconv.Itoa(usageValidationRate),
		},
		hostEnvOverrides: map[int]map[string]string{
			tamperedUsageSlot: {e2econfig.StubInferenceTamperedStreamEnv: "true"},
		},
		mockChainEnv: map[string]string{mockChainConfigEnv: configPath},
		mockChainFiles: []testcontainers.ContainerFile{
			{Reader: bytes.NewReader(config), ContainerFilePath: configPath, FileMode: 0o644},
		},
	}
}

func usageStreamNonce(t *testing.T, stream testutil.StreamResponse) uint64 {
	t.Helper()
	prefix := "devshard-" + defaultEscrowID + "-"
	var nonce uint64
	for _, raw := range stream.Events {
		if raw == "[DONE]" {
			continue
		}
		var event struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &event))
		suffix, ok := strings.CutPrefix(event.ID, prefix)
		require.True(t, ok, "expected the serving escrow id in event %s", raw)
		eventNonce, err := strconv.ParseUint(suffix, 10, 64)
		require.NoError(t, err, "parse inference id %s", event.ID)
		require.Positive(t, eventNonce)
		if nonce != 0 {
			require.Equal(t, nonce, eventNonce, "one stream must have one inference nonce")
		}
		nonce = eventNonce
	}
	require.Positive(t, nonce, "no data event with a receipt nonce")
	return nonce
}

func waitUsageRecord(t *testing.T, client *http.Client, escrowURL string, nonce uint64, within time.Duration, want string, ready func(types.InferenceRecord) bool) types.InferenceRecord {
	t.Helper()
	deadline := time.Now().Add(within)
	var record types.InferenceRecord
	for {
		entry, found := testutil.InferenceStatus(t, client, escrowURL, nonce)
		if found {
			body, err := json.Marshal(entry["record"])
			require.NoError(t, err)
			record = types.InferenceRecord{}
			require.NoError(t, json.Unmarshal(body, &record))
			if ready(record) {
				return record
			}
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("nonce %d never showed %s within %s: %+v", nonce, want, within, record)
		}
		time.Sleep(settledNoncePoll)
	}
}

func requireUsageNotSampledForML(t *testing.T, nonce uint64, executorSlot uint32) {
	t.Helper()
	for slot, key := range testutil.HostPrivateKeys {
		if uint32(slot) == executorSlot {
			continue
		}
		signer, err := signing.SignerFromHex(key)
		require.NoError(t, err)
		sig, err := signer.Sign([]byte(defaultEscrowID))
		require.NoError(t, err)
		seed, err := state.DeriveSeed(sig)
		require.NoError(t, err)
		require.False(t, state.ShouldValidate(seed, nonce, 1, 1, e2eHostCount, usageValidationRate),
			"ML sampling would confound the CPU check for nonce %d at slot %d", nonce, slot)
	}
}

func requireUsagePollMetrics(t *testing.T, client *http.Client, clientURL string) {
	t.Helper()
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(gatewayScrape(t, client, clientURL)))
	require.NoError(t, err)
	for _, want := range []struct{ family, stage, outcome string }{
		{"devshard_gateway_usage_challenge_openings_total", "triggered", ""},
		{"devshard_gateway_usage_challenge_openings_total", "applied", ""},
		{"devshard_gateway_usage_challenge_poll_events_total", "answered", "valid"},
	} {
		count := float64(0)
		for _, sample := range families[want.family].GetMetric() {
			labels := map[string]string{}
			for _, label := range sample.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["stage"] == want.stage && labels["outcome"] == want.outcome && labels["reason"] == "stream_unbound" {
				count += sample.GetCounter().GetValue()
			}
		}
		require.Equal(t, float64(1), count, "%s stage=%q outcome=%q", want.family, want.stage, want.outcome)
	}
}

func readUsageHostDiffs(t *testing.T, client *http.Client, hostURL string, through uint64) []types.Diff {
	t.Helper()
	var diffs []types.Diff
	for from := uint64(1); from <= through; {
		to := min(through, from+storage.DiffPageMaxNonces-1)
		url := fmt.Sprintf("%s%s/sessions/%s/diffs?from=%d&to=%d", hostURL, e2eHostRoutePrefix, defaultEscrowID, from, to)
		resp := testutil.GetRaw(t, client, url, "")
		require.Equal(t, http.StatusOK, resp.StatusCode, "applied host diffs: %s", resp.Body)
		var page []struct {
			Diff      transport.DiffJSON `json:"diff"`
			StateHash []byte             `json:"state_hash"`
		}
		require.NoError(t, json.Unmarshal([]byte(resp.Body), &page))
		require.NotEmpty(t, page, "host %s does not hold applied diff %d", hostURL, from)
		for _, entry := range page {
			diff, err := transport.DiffFromJSON(entry.Diff)
			require.NoError(t, err)
			require.Equal(t, from, diff.Nonce, "non-contiguous applied host journal")
			require.NotEmpty(t, diff.UserSig)
			require.NotEmpty(t, entry.StateHash)
			require.Equal(t, diff.PostStateRoot, entry.StateHash, "host's applied root differs at diff %d", diff.Nonce)
			diffs = append(diffs, diff)
			from++
		}
	}
	return diffs
}

func requireUsageHostDiffs(t *testing.T, diffs []types.Diff, nonce uint64, honest []uint64, record types.InferenceRecord) {
	t.Helper()
	require.Equal(t, types.DevshardStateRootAndProtocolVersion, types.StartProtocolVersion(diffs))
	var finishAt, openedAt, answeredAt uint64
	honestFinishes := make(map[uint64]bool)
	for _, diff := range diffs {
		for _, tx := range diff.Txs {
			if finish := tx.GetFinishInference(); finish != nil {
				honestFinishes[finish.InferenceId] = true
				if finish.InferenceId == nonce {
					finishAt = diff.Nonce
					require.Equal(t, record.ResponseHash, finish.ResponseHash)
					require.Equal(t, record.ExecutorSlot, finish.ExecutorSlot)
					require.NotEmpty(t, finish.ProposerSig)
				}
			}
			if opening := tx.GetUsageChallenge(); opening != nil {
				require.Equal(t, nonce, opening.InferenceId, "unexpected opening, including on an honest nonce")
				require.Zero(t, openedAt, "duplicate opening for nonce %d", nonce)
				require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND, opening.Reason)
				openedAt = diff.Nonce
			}
			if answer := tx.GetUsageChallengeVote(); answer != nil {
				require.Equal(t, nonce, answer.InferenceId)
				require.Zero(t, answeredAt, "duplicate assigned response for nonce %d", nonce)
				requireUsageVoteSignature(t, nonce, record, answer.GetVote())
				answeredAt = diff.Nonce
			}
			require.Nil(t, tx.GetUsageChallengeVotes(), "an assigned valid vote should close without a group batch")
		}
	}
	require.Positive(t, finishAt, "no applied Finish for nonce %d", nonce)
	require.Greater(t, openedAt, finishAt, "no separate applied opening after Finish for nonce %d", nonce)
	require.Greater(t, answeredAt, openedAt, "no applied signed VerifyUsageChallenge response for nonce %d", nonce)
	for _, nonce := range honest {
		require.True(t, honestFinishes[nonce], "no applied Finish for honest nonce %d", nonce)
	}
}

func requireUsageVoteSignature(t *testing.T, nonce uint64, record types.InferenceRecord, vote *types.UsageChallengeVote) {
	t.Helper()
	require.NotNil(t, vote)
	require.Equal(t, types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, vote.Method)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, vote.Outcome)
	require.Less(t, vote.VoterSlot, uint32(len(testutil.HostPrivateKeys)))
	require.NotEqual(t, record.ExecutorSlot, vote.VoterSlot)
	preimage, err := types.CanonicalSignedBytes(&types.UsageChallengeVoteContent{
		EscrowId: defaultEscrowID, InferenceId: nonce, VoterSlot: vote.VoterSlot,
		Method: vote.Method, Outcome: vote.Outcome, Fault: vote.Fault,
		Deviation: vote.Deviation, Reason: vote.Reason, ResponseHash: record.ResponseHash,
	})
	require.NoError(t, err)
	signer, err := signing.NewSecp256k1Verifier().RecoverAddress(preimage, vote.Signature)
	require.NoError(t, err, "verify signed answer for nonce %d", nonce)
	require.Equal(t, signerAddress(t, testutil.HostPrivateKeys[vote.VoterSlot]), signer)
	require.NotEmpty(t, record.UsageChallengeQueue)
	require.Equal(t, record.UsageChallengeQueue[0], signer, "the first assigned verifier must answer")
}

func requireUsageSettlement(t *testing.T, client *http.Client, env *e2eEnv, txHash string, wantCosts map[uint32]uint64) *ledgerface.SettleTxView {
	t.Helper()
	resp := testutil.GetRaw(t, client, mockChainTestenvURL(t, env)+"/testenv/txs?type=settle", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, "settlement ledger: %s", resp.Body)
	var ledger struct {
		Txs []ledgerface.TxView `json:"txs"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Body), &ledger))
	require.Len(t, ledger.Txs, 1)
	tx := ledger.Txs[0]
	require.True(t, strings.EqualFold(txHash, tx.Hash), "settle reply hash %q does not match committed transaction %q", txHash, tx.Hash)
	require.NotNil(t, tx.Settle)
	require.Equal(t, uint64(1), tx.Settle.EscrowID)
	require.Positive(t, tx.Settle.Nonce)
	require.Equal(t, types.DevshardStateRootAndProtocolVersion, tx.Settle.StateRootAndProtocolVersion)
	require.ElementsMatch(t, []uint32{0, 1, 2}, tx.Settle.SignatureSlots)
	root, err := hex.DecodeString(tx.Settle.StateRoot)
	require.NoError(t, err)
	content, err := proto.Marshal(&types.StateSignatureContent{
		StateRoot: root, EscrowId: defaultEscrowID, Nonce: tx.Settle.Nonce,
	})
	require.NoError(t, err)
	require.Len(t, tx.Settle.Signatures, e2eHostCount)
	for _, signature := range tx.Settle.Signatures {
		require.Less(t, signature.SlotID, uint32(len(testutil.HostPrivateKeys)))
		rawSignature, err := hex.DecodeString(signature.Signature)
		require.NoError(t, err)
		owner, err := signing.NewSecp256k1Verifier().RecoverAddress(content, rawSignature)
		require.NoError(t, err)
		require.Equal(t, signerAddress(t, testutil.HostPrivateKeys[signature.SlotID]), owner)
	}
	require.Len(t, tx.Settle.HostStats, e2eHostCount)
	for _, slot := range tx.Settle.HostStats {
		require.Zero(t, slot.Invalid)
		require.Zero(t, slot.Missed)
		require.Equal(t, wantCosts[slot.SlotID], slot.Cost, "signed settlement payout to slot %d", slot.SlotID)
	}
	require.True(t, chainEscrowSettled(t, client, env, defaultEscrowID))
	return tx.Settle
}
