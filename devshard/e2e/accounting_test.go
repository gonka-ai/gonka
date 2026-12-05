package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"devshard/e2e/testutil"
	"devshard/internal/e2econfig"
)

const (
	receiptDelayedSlot          = 1
	receiptDelayMillis          = "8000"
	slowInferenceDelayMillis    = "3000"
	liveSendStalledSlot         = 2
	stalledInferenceDelayMillis = "600000"
	emptyStreamSlot             = 1
	emptyStreamCompletions      = 6
)

// receiptDelayedStandOptions runs the stand on short protocol deadlines with one host delaying its receipt.
func receiptDelayedStandOptions() e2eEnvOptions {
	return e2eEnvOptions{
		gatewayEnvOverrides: shortDeadlineGateway(),
		mockChainParams:     shortDeadlineChain(),
		hostEnvOverrides: map[int]map[string]string{
			0:                  shortDeadlines(nil),
			receiptDelayedSlot: shortDeadlines(map[string]string{e2econfig.ReceiptDelayMillisEnv: receiptDelayMillis}),
			2:                  shortDeadlines(nil),
		},
	}
}

func TestE2E_AccountingHappyPath(t *testing.T) {
	env, client := startGatewayEnv(t, e2eEnvOptions{})

	before := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0
	})
	beforeAssigned := testutil.AccountingAssignedTotal(before)

	testutil.SendCompletions(t, client, env.clientURL, "accounting happy path", 6)

	after := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0 &&
			testutil.AccountingAssignedTotal(resp) > beforeAssigned &&
			testutil.AccountingDispositionTotal(resp) > 0
	})
	testutil.AssertAccountingResponseCoherent(t, after, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, after)
	assert.Greater(t, testutil.AccountingAssignedTotal(after), beforeAssigned, "assigned nonce count should grow after gateway traffic")
	assert.Greater(t, testutil.AccountingDispositionTotal(after), uint64(0), "gateway traffic should produce at least one disposition")
}

// Test flow:
//  1. Start the three-host environment with every host publishing protocol finish but empty user content.
//  2. Send one non-streaming completion through the gateway, then a second one to commit queued finish txs.
//  3. Poll accounting until a finished protocol nonce has usage=unknown.
//  4. Assert finished_usage_unknown is counted and every assigned nonce is still counted once.
func TestE2E_AccountingFinishedUsageUnknown(t *testing.T) {
	const emptyCompletionBody = `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":0}}`

	env, client := startGatewayEnv(t, e2eEnvOptions{
		hostEnvOverrides: map[int]map[string]string{
			0: {
				e2econfig.StubInferenceResponseBodyEnv: emptyCompletionBody,
			},
			1: {
				e2econfig.StubInferenceResponseBodyEnv: emptyCompletionBody,
			},
			2: {
				e2econfig.StubInferenceResponseBodyEnv: emptyCompletionBody,
			},
		},
	})

	before := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0
	})
	beforeUnknown := testutil.AccountingDispositionCount(before, "finished_usage_unknown")
	beforeAssigned := testutil.AccountingAssignedTotal(before)

	resp := testutil.SendCompletionRaw(t, client, env.clientURL, "accounting finished usage unknown", testutil.AdminAPIKey)
	testutil.LogRawResponse(t, "accounting finished usage unknown completion", resp)

	drain := testutil.SendCompletionRaw(t, client, env.clientURL, "accounting finished usage unknown drain", testutil.AdminAPIKey)
	testutil.LogRawResponse(t, "accounting finished usage unknown drain completion", drain)

	accounting := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0 &&
			testutil.AccountingAssignedTotal(resp) > beforeAssigned &&
			testutil.AccountingDispositionCount(resp, "finished_usage_unknown") > beforeUnknown
	})
	require.Greater(t,
		testutil.AccountingDispositionCount(accounting, "finished_usage_unknown"),
		beforeUnknown,
		"protocol-finished attempt without a recoverable winner should be counted as finished_usage_unknown",
	)
	testutil.AssertAccountingResponseCoherent(t, accounting, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, accounting)
}

// Test flow:
//  1. Start the three-host environment with one host publishing an empty assistant message.
//  2. Send six non-streaming completions one after another, enough that the empty host is the primary of at least one whatever nonces the floor and the warm-up probe spent first.
//  3. Assert every client received content, so the empty stream never won.
//  4. Poll accounting until the empty host has a finish counted finished_unused and a content host one counted finished_used.
//  5. Assert accounting stays coherent and every assigned nonce is counted once.
func TestE2E_AccountingEmptyStreamUsesContentHost(t *testing.T) {
	const emptyCompletionBody = `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":0}}`

	env, client := startGatewayEnv(t, e2eEnvOptions{
		hostEnvOverrides: map[int]map[string]string{
			emptyStreamSlot: {
				e2econfig.StubInferenceResponseBodyEnv: emptyCompletionBody,
			},
		},
	})
	emptyHost := signerAddress(t, testutil.HostPrivateKeys[emptyStreamSlot])

	before := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0
	})
	beforeUsed := testutil.AccountingDispositionCount(before, "finished_used")
	beforeEmptyRow, _ := testutil.AccountingParticipantRow(before, emptyHost)
	beforeEmptyUnused := beforeEmptyRow.Dispositions["finished_unused"]

	for completion := range emptyStreamCompletions {
		label := fmt.Sprintf("accounting empty stream uses content host %d", completion)
		resp := testutil.SendCompletionRaw(t, client, env.clientURL, label, testutil.AdminAPIKey)
		testutil.LogRawResponse(t, label, resp)
		testutil.RequireOpenAINonStreamingCompletion(t, resp)
	}

	accounting := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		emptyRow, found := testutil.AccountingParticipantRow(resp, emptyHost)
		return found &&
			emptyRow.Dispositions["finished_unused"] > beforeEmptyUnused &&
			testutil.AccountingDispositionCount(resp, "finished_used") > beforeUsed
	})
	emptyRow, _ := testutil.AccountingParticipantRow(accounting, emptyHost)
	require.Greater(t, emptyRow.Dispositions["finished_unused"], beforeEmptyUnused, "the empty host's finish should be counted as finished_unused once a content host won")
	require.Greater(t, testutil.AccountingDispositionCount(accounting, "finished_used"), beforeUsed, "a content host should be counted as finished_used")
	testutil.AssertAccountingResponseCoherent(t, accounting, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, accounting)
}

// Test flow:
//  1. Start the three-host environment with one host delaying inference.
//  2. Send one non-streaming completion asynchronously so its sent nonce stays live.
//  3. Poll accounting until the sent nonce appears in the in_flight bucket.
//  4. Assert in_flight is a current disposition bucket and accounting still balances.
//  5. Wait for the delayed completion and assert the user request still succeeds.
func TestE2E_AccountingLiveInFlightIsCountedOnce(t *testing.T) {
	env, client := startGatewayEnv(t, e2eEnvOptions{
		hostEnvOverrides: map[int]map[string]string{
			1: {
				e2econfig.StubInferenceDelayMillisEnv: slowInferenceDelayMillis,
			},
		},
	})

	_ = testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0
	})

	done := make(chan testutil.RawResponseResult, 1)
	go func() {
		resp, err := testutil.SendCompletionRawE(client, env.clientURL, "accounting live in-flight", testutil.AdminAPIKey)
		done <- testutil.RawResponseResult{Response: resp, Err: err}
	}()

	inFlight := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0 && testutil.AccountingInFlightTotal(resp) > 0
	})
	require.Greater(t, testutil.AccountingInFlightTotal(inFlight), uint64(0), "accounting should expose the live sent nonce as in_flight")
	testutil.AssertAccountingResponseCoherent(t, inFlight, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, inFlight)

	select {
	case result := <-done:
		require.NoError(t, result.Err)
		testutil.LogRawResponse(t, "accounting live in-flight completion", result.Response)
		testutil.RequireOpenAINonStreamingCompletion(t, result.Response)
	case <-time.After(testutil.DefaultRequestTimeout):
		t.Fatal("timed out waiting for delayed completion")
	}
}

// Test flow:
//  1. Start the three-host environment on short protocol deadlines, without the warm-up probe, with one host stalling after its receipt.
//  2. Wait for the floor bootstrap to settle, and send completions to other hosts until the stalling host owns the next nonce.
//  3. Send one non-streaming completion and observe its live sent nonce in the stalling host's in_flight bucket.
//  4. Assert the user request still succeeds through another host.
//  5. Poll accounting until the stalling host's timed-out live send has left in_flight and become an unfinished disposition and the sweep has read the chain's missed count, and assert the cross-checks are clean and nonce accounting still balances.
func TestE2E_AccountingLiveSendTimeout(t *testing.T) {
	for _, header := range []bool{false, true} {
		t.Run(timeoutClockSubtest(header), func(t *testing.T) {
			runAccountingLiveSendTimeout(t, header)
		})
	}
}

func runAccountingLiveSendTimeout(t *testing.T, header bool) {
	gateway := shortDeadlineGateway()
	gateway["GATEWAY_WARM_NEW_ESCROWS"] = "false"
	env, client := startGatewayEnv(t, withHeightsyncTimeoutClock(e2eEnvOptions{
		gatewayEnvOverrides: gateway,
		mockChainParams:     shortDeadlineChain(),
		hostEnvOverrides: map[int]map[string]string{
			0:                   shortDeadlines(nil),
			1:                   shortDeadlines(nil),
			liveSendStalledSlot: shortDeadlines(map[string]string{e2econfig.StubInferenceDelayMillisEnv: stalledInferenceDelayMillis}),
		},
	}, header))
	requireHostTimeoutClock(t, client, env, header)

	waitNextTrafficSlot(t, client, env.clientURL, len(env.hostURLs), liveSendStalledSlot)

	stalledHost := signerAddress(t, testutil.HostPrivateKeys[liveSendStalledSlot])
	before := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0
	})
	beforeRow, _ := testutil.AccountingParticipantRow(before, stalledHost)
	beforeUnfinished := unfinishedNonces(beforeRow)

	done := make(chan testutil.RawResponseResult, 1)
	go func() {
		resp, err := testutil.SendCompletionRawE(client, env.clientURL, "accounting live send timeout", testutil.AdminAPIKey)
		done <- testutil.RawResponseResult{Response: resp, Err: err}
	}()

	inFlight := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		row, found := testutil.AccountingParticipantRow(resp, stalledHost)
		return found && row.InFlight > 0
	})
	inFlightRow, _ := testutil.AccountingParticipantRow(inFlight, stalledHost)
	require.Positive(t, inFlightRow.InFlight, "accounting should expose the stalling host's live sent nonce as in_flight")
	testutil.AssertAccountingResponseCoherent(t, inFlight, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, inFlight)

	select {
	case result := <-done:
		require.NoError(t, result.Err)
		testutil.LogRawResponse(t, "accounting live send timeout completion", result.Response)
		testutil.RequireOpenAINonStreamingCompletion(t, result.Response)
	case <-time.After(testutil.DefaultRequestTimeout):
		t.Fatal("timed out waiting for timeout-backed completion")
	}

	accounting := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		row, found := testutil.AccountingParticipantRow(resp, stalledHost)
		return found && row.InFlight == 0 && unfinishedNonces(row) > beforeUnfinished && crossChecksSettled(resp)
	})
	row, _ := testutil.AccountingParticipantRow(accounting, stalledHost)
	require.Zero(t, row.InFlight, "the timed-out live send should leave the stalling host's in_flight bucket")
	require.Greater(t, unfinishedNonces(row), beforeUnfinished, "the timed-out live send should become an unfinished disposition")
	testutil.AssertAccountingResponseCoherent(t, accounting, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, accounting)
}

// crossChecksSettled reports whether the recorder's sweep has caught up with the applied timeouts: the ledger counts one as soon as its diff lands, and reads the chain's missed count only at its next sweep.
func crossChecksSettled(resp testutil.AccountingParticipantsResponse) bool {
	return testutil.AccountingCrossCheckTimeoutAppliedTotal(resp) == testutil.AccountingCrossCheckHostMissedTotal(resp)
}

func unfinishedNonces(row testutil.AccountingParticipant) uint64 {
	return row.Dispositions["unfinished_refused"] + row.Dispositions["unfinished_execution"]
}

// Test flow:
//  1. Start the three-host environment on short protocol deadlines with one host delaying its receipt.
//  2. Send one non-streaming completion and observe the no-receipt nonce in-flight.
//  3. Stop that executor before it can publish receipt or finish, while a fast secondary wins.
//  4. Poll accounting until the delayed host's row holds nothing in flight, its timed-out nonce is unfinished_refused and the sweep has read the chain's missed count.
//  5. Assert that row carries no unfinished_execution, its timeout applied, and nonce accounting still balances.
func TestE2E_AccountingNoReceiptTimeoutBecomesUnfinishedRefused(t *testing.T) {
	env, client := startGatewayEnv(t, receiptDelayedStandOptions())

	done := make(chan testutil.RawResponseResult, 1)
	go func() {
		resp, err := testutil.SendCompletionRawE(client, env.clientURL, "accounting no-receipt unfinished refused", testutil.AdminAPIKey)
		done <- testutil.RawResponseResult{Response: resp, Err: err}
	}()

	inFlight := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0 && testutil.AccountingInFlightTotal(resp) > 0
	})
	inFlightCount := testutil.AccountingInFlightTotal(inFlight)
	require.Greater(t, inFlightCount, uint64(0), "accounting should expose the no-receipt sent nonce as in_flight")
	testutil.AssertAccountingResponseCoherent(t, inFlight, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, inFlight)

	ctx, cancel := context.WithTimeout(context.Background(), testutil.DefaultRequestTimeout)
	t.Cleanup(cancel)
	env.stopHost(ctx, t, receiptDelayedSlot)

	select {
	case result := <-done:
		require.NoError(t, result.Err)
		testutil.LogRawResponse(t, "accounting no-receipt unfinished refused completion", result.Response)
		testutil.RequireOpenAINonStreamingCompletion(t, result.Response)
	case <-time.After(testutil.DefaultRequestTimeout):
		t.Fatal("timed out waiting for no-receipt timeout-backed completion")
	}

	delayedHost := signerAddress(t, testutil.HostPrivateKeys[receiptDelayedSlot])
	accounting := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		row, found := testutil.AccountingParticipantRow(resp, delayedHost)
		return found &&
			row.InFlight == 0 &&
			row.Dispositions["unfinished_refused"] > 0 &&
			row.Dispositions["unfinished_execution"] == 0 &&
			row.TimeoutOutcomes["applied"] > 0 &&
			crossChecksSettled(resp)
	})
	row, _ := testutil.AccountingParticipantRow(accounting, delayedHost)
	require.Zero(t, row.InFlight, "the timed-out no-receipt send should leave the in_flight bucket")
	require.Positive(t, row.Dispositions["unfinished_refused"], "no-receipt timeout should become unfinished_refused")
	require.Zero(t, row.Dispositions["unfinished_execution"], "no-receipt timeout must not become unfinished_execution")
	require.Positive(t, row.TimeoutOutcomes["applied"], "no-receipt timeout should apply at protocol level")
	testutil.AssertAccountingResponseCoherent(t, accounting, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, accounting)
}

// Test flow:
//  1. Start the three-host environment on short protocol deadlines with one host delaying its receipt.
//  2. Send one non-streaming completion, observe the no-receipt nonce in-flight, then stop that executor.
//  3. Let a fast secondary win while timeout voting applies a protocol miss for the stopped send.
//  4. Send one more completion to carry the winner's finish, and poll accounting until timeout_outcome=applied and HostStats.Missed move together.
//  5. Assert the applied timeout cross-check remains clean and nonce accounting still balances.
func TestE2E_AccountingAppliedTimeoutCrossCheck(t *testing.T) {
	env, client := startGatewayEnv(t, receiptDelayedStandOptions())

	before := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0
	})
	beforeApplied := testutil.AccountingTimeoutOutcomeCount(before, "applied")
	beforeMisses := testutil.AccountingProtocolMissTotal(before)

	done := make(chan testutil.RawResponseResult, 1)
	go func() {
		resp, err := testutil.SendCompletionRawE(client, env.clientURL, "accounting applied timeout cross-check", testutil.AdminAPIKey)
		done <- testutil.RawResponseResult{Response: resp, Err: err}
	}()

	inFlight := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0 && testutil.AccountingInFlightTotal(resp) > 0
	})
	require.Greater(t, testutil.AccountingInFlightTotal(inFlight), uint64(0), "accounting should expose the live sent nonce before timeout voting")

	ctx, cancel := context.WithTimeout(context.Background(), testutil.DefaultRequestTimeout)
	t.Cleanup(cancel)
	env.stopHost(ctx, t, receiptDelayedSlot)

	select {
	case result := <-done:
		require.NoError(t, result.Err)
		testutil.LogRawResponse(t, "accounting applied timeout cross-check completion", result.Response)
		testutil.RequireOpenAINonStreamingCompletion(t, result.Response)
	case <-time.After(testutil.DefaultRequestTimeout):
		t.Fatal("timed out waiting for timeout-backed completion")
	}

	accounting := gatewayLedgerOnceFinishesLand(t, client, env, func(resp testutil.AccountingParticipantsResponse) bool {
		applied := testutil.AccountingTimeoutOutcomeCount(resp, "applied")
		missed := testutil.AccountingProtocolMissTotal(resp)
		return len(resp.Participants) > 0 &&
			applied > beforeApplied &&
			missed > beforeMisses &&
			applied == missed &&
			testutil.AccountingCrossCheckTimeoutAppliedTotal(resp) == applied &&
			testutil.AccountingCrossCheckHostMissedTotal(resp) == missed
	})
	applied := testutil.AccountingTimeoutOutcomeCount(accounting, "applied")
	missed := testutil.AccountingProtocolMissTotal(accounting)
	require.Greater(t, applied, beforeApplied, "timeout_outcome=applied should increase")
	require.Equal(t, applied, missed, "applied timeout count should match HostStats.Missed")
	require.Equal(t, applied, testutil.AccountingCrossCheckTimeoutAppliedTotal(accounting), "cross-check applied side should match timeout outcome count")
	require.Equal(t, missed, testutil.AccountingCrossCheckHostMissedTotal(accounting), "cross-check missed side should match protocol misses")
	testutil.AssertAccountingResponseCoherent(t, accounting, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, accounting)
}

// Test flow:
//  1. Start the default three-host environment.
//  2. Stop one devshard-host container.
//  3. Send a non-streaming completion through the gateway and assert success.
//  4. Query accounting for the current epoch and model.
//  5. Assert accounting remains coherent and every assigned nonce is counted once.
func TestE2E_AccountingOneHostUnavailable(t *testing.T) {
	env, client := startGatewayEnv(t, e2eEnvOptions{})

	ctx, cancel := context.WithTimeout(context.Background(), testutil.DefaultRequestTimeout)
	t.Cleanup(cancel)
	env.stopHost(ctx, t, 1)

	resp := testutil.SendCompletionRaw(t, client, env.clientURL, "accounting one host unavailable", testutil.AdminAPIKey)
	testutil.LogRawResponse(t, "accounting one host unavailable completion", resp)
	testutil.RequireOpenAINonStreamingCompletion(t, resp)

	accounting := testutil.WaitAccountingParticipants(t, client, env.statsURL, "model=stub-model", func(resp testutil.AccountingParticipantsResponse) bool {
		return len(resp.Participants) > 0 && testutil.AccountingAssignedTotal(resp) > 0
	})
	testutil.AssertAccountingResponseCoherent(t, accounting, "stub-model")
	testutil.AssertNonceAccountingBalanced(t, accounting)
}

// Test flow:
//  1. Start the default three-host gateway environment.
//  2. Send two sequential completions so a finish rides the second answer from the same host.
//  3. Poll the accounting participants route until a row reports a paid cost.
//  4. Assert the row names its participant and model, and that its refund is the reserve it did not spend.
func TestE2E_AccountingReportsCostPerParticipantAndModel(t *testing.T) {
	env, client := startGatewayEnv(t, e2eEnvOptions{})

	testutil.SendCompletion(t, client, env.clientURL, "money first")
	testutil.SendCompletion(t, client, env.clientURL, "money second")

	ledger := testutil.WaitAccountingParticipants(t, client, env.statsURL, "",
		func(response testutil.AccountingParticipantsResponse) bool {
			for _, participant := range response.Participants {
				if participant.ActualCost > 0 {
					return true
				}
			}
			return false
		})

	for _, participant := range ledger.Participants {
		if participant.RefundedCost != 0 && participant.ActualCost == 0 {
			t.Errorf("%s refunded %d without paying anything: an open reserve is money held",
				participant.Participant, participant.RefundedCost)
		}
	}

	var reported int
	for _, participant := range ledger.Participants {
		if participant.ActualCost == 0 {
			continue
		}
		reported++
		if participant.ChainCost == 0 {
			t.Errorf("%s paid %d and the chain charged its slot nothing", participant.Participant, participant.ActualCost)
		}
		if participant.RefundedCost > participant.ReservedCost {
			t.Errorf("%s refunded %d, more than the %d it reserved",
				participant.Participant, participant.RefundedCost, participant.ReservedCost)
		}
		if participant.Participant == "" || participant.Model == "" {
			t.Errorf("a row carrying %d reserved names participant %q and model %q",
				participant.ReservedCost, participant.Participant, participant.Model)
		}
		if participant.ActualCost > participant.ReservedCost {
			t.Errorf("%s paid %d against a reserve of %d",
				participant.Participant, participant.ActualCost, participant.ReservedCost)
		}
	}
	if reported == 0 {
		t.Fatalf("no participant row carried a paid cost: %+v", ledger.Participants)
	}
}

// Test flow:
//  1. Start the default three-host gateway environment.
//  2. Send two sequential completions so a host reports its usage.
//  3. Poll accounting until a row reports both output tokens and the chain's input tokens.
//  4. Assert that row names its participant and model.
func TestE2E_AccountingReportsTokensPerParticipantAndModel(t *testing.T) {
	env, client := startGatewayEnv(t, e2eEnvOptions{})

	testutil.SendCompletion(t, client, env.clientURL, "tokens first")
	testutil.SendCompletion(t, client, env.clientURL, "tokens second")

	ledger := testutil.WaitAccountingParticipants(t, client, env.statsURL, "",
		func(response testutil.AccountingParticipantsResponse) bool {
			for _, participant := range response.Participants {
				if participant.OutputTokens > 0 && participant.InputTokens > 0 {
					return true
				}
			}
			return false
		})

	for _, participant := range ledger.Participants {
		if participant.OutputTokens == 0 || participant.InputTokens == 0 {
			continue
		}
		if participant.Participant == "" || participant.Model == "" {
			t.Errorf("a row carrying %d input and %d output tokens names participant %q and model %q",
				participant.InputTokens, participant.OutputTokens, participant.Participant, participant.Model)
		}
		return
	}
	t.Fatalf("no participant row carried both input and output tokens: %+v", ledger.Participants)
}
