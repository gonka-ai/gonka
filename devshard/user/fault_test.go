//go:build stress

package user

import (
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"
)

type KillableClient struct {
	inner  HostClient
	killed atomic.Bool
}

func (c *KillableClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	if c.killed.Load() {
		return nil, fmt.Errorf("host killed")
	}
	return c.inner.Send(ctx, req, stream, receiptHandler)
}

func (c *KillableClient) Kill() { c.killed.Store(true) }

const (
	faultNumHosts   = 16
	faultBalance    = 10_000_000
	faultModel      = "llama-3.1-70b"
	faultInputLen   = 200
	faultMaxTokens  = 100
	faultCostPerInf = 120
	faultRounds     = 3
)

func TestFault(t *testing.T) {
	t.Run("10pct", func(t *testing.T) { runFault(t, 10) })
	t.Run("20pct", func(t *testing.T) { runFault(t, 20) })
	t.Run("30pct", func(t *testing.T) { runFault(t, 30) })
	t.Run("40pct", func(t *testing.T) { runFault(t, 40) })
}

func runFault(t *testing.T, failPct int) {
	totalInf := faultNumHosts * faultRounds
	halfInf := totalInf / 2
	grace := uint64(totalInf + 100)

	hostSigners := make([]*signing.Secp256k1Signer, faultNumHosts)
	for i := range hostSigners {
		hostSigners[i] = testutil.MustGenerateKey(t)
	}
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := types.SessionConfig{
		RefusalTimeout:   60,
		ExecutionTimeout: 1200,
		TokenPrice:       1,
		VoteThreshold:    uint32(faultNumHosts) / 2,
		ValidationRate:   types.DefaultValidationRate,
	}
	verifier := signing.NewSecp256k1Verifier()

	killables := make([]*KillableClient, faultNumHosts)
	clients := make([]HostClient, faultNumHosts)
	for i := range hostSigners {
		sm, err := state.NewStateMachine("escrow-fault", config, group, faultBalance, userKey.Address(), verifier, testutil.MustMemoryStore(t, "escrow-fault", userKey.Address(), config, group, faultBalance))
		require.NoError(t, err)
		engine := stub.NewInferenceEngine()
		h, err := host.NewHost(sm, hostSigners[i], engine, "escrow-fault", group, nil, host.WithGrace(grace))
		require.NoError(t, err)
		kc := &KillableClient{inner: &ConcurrentClient{inner: &InProcessClient{Host: h}}}
		killables[i] = kc
		clients[i] = kc
	}

	userSM, err := state.NewStateMachine("escrow-fault", config, group, faultBalance, userKey.Address(), verifier, testutil.MustMemoryStore(t, "escrow-fault", userKey.Address(), config, group, faultBalance))
	require.NoError(t, err)
	session, err := NewSession(userSM, userKey, "escrow-fault", group, clients, verifier)
	require.NoError(t, err)

	ctx := context.Background()
	params := InferenceParams{
		Model:       faultModel,
		Prompt:      stressPrompt,
		InputLength: faultInputLen,
		MaxTokens:   faultMaxTokens,
		StartedAt:   1000,
	}

	for i := 0; i < halfInf; i++ {
		_, err := session.SendInference(ctx, params)
		require.NoError(t, err, "healthy inference %d failed", i+1)
	}
	healthyCount := halfInf

	numDead := int(math.Ceil(float64(faultNumHosts) * float64(failPct) / 100.0))
	deadSlots := make(map[uint32]bool, numDead)
	for i := faultNumHosts - numDead; i < faultNumHosts; i++ {
		killables[i].Kill()
		deadSlots[uint32(i)] = true
	}

	expectedFailures := 0
	for n := halfInf + 1; n <= totalInf; n++ {
		hostIdx := n % faultNumHosts
		if deadSlots[uint32(hostIdx)] {
			expectedFailures++
		}
	}

	var degradedSuccess, degradedFail int
	for i := 0; i < halfInf; i++ {
		_, err := session.SendInference(ctx, params)
		if err != nil {
			degradedFail++
		} else {
			degradedSuccess++
		}
	}

	require.Equal(t, expectedFailures, degradedFail,
		"expected %d failures from dead hosts, got %d", expectedFailures, degradedFail)

	require.Equal(t, uint64(totalInf), session.Nonce(),
		"nonce should advance for all %d attempts", totalInf)

	stPre := session.StateMachine().SnapshotState()

	require.Len(t, stPre.Inferences, totalInf,
		"all %d inferences should exist in state", totalInf)

	statusCountsPre := make(map[types.InferenceStatus]int)
	for _, rec := range stPre.Inferences {
		statusCountsPre[rec.Status]++
	}

	pendingCount := statusCountsPre[types.StatusPending]
	require.GreaterOrEqual(t, pendingCount, degradedFail,
		"at least %d inferences should be pending (got %d)", degradedFail, pendingCount)

	finishedCount := statusCountsPre[types.StatusFinished]
	require.LessOrEqual(t, finishedCount, healthyCount+degradedSuccess,
		"finished count %d should not exceed successful sends %d",
		finishedCount, healthyCount+degradedSuccess)

	reservedCostPerInf := uint64(faultInputLen + faultMaxTokens)
	refundPerFinished := reservedCostPerInf - faultCostPerInf
	totalDeducted := uint64(totalInf)*reservedCostPerInf - uint64(finishedCount)*refundPerFinished
	expectedBalance := uint64(faultBalance) - totalDeducted
	require.Equal(t, expectedBalance, stPre.Balance,
		"balance: got %d expected %d", stPre.Balance, expectedBalance)

	verifiers := map[int]TimeoutVerifier{}
	for i, slot := range group {
		if deadSlots[slot.SlotID] {
			continue
		}
		verifiers[i] = &mockTimeoutVerifier{
			accept:   true,
			signer:   hostSigners[i],
			group:    group,
			slotIdx:  i,
			escrowID: "escrow-fault",
		}
	}

	var pendingDeadIDs []uint64
	for id, rec := range stPre.Inferences {
		if rec.Status == types.StatusPending && deadSlots[rec.ExecutorSlot] {
			pendingDeadIDs = append(pendingDeadIDs, id)
		}
	}
	slices.Sort(pendingDeadIDs)

	payload := &host.InferencePayload{
		Prompt:      stressPrompt,
		Model:       faultModel,
		InputLength: faultInputLen,
		MaxTokens:   faultMaxTokens,
		StartedAt:   1000,
	}
	for _, infID := range pendingDeadIDs {
		votes, _, _, err := session.CollectTimeoutVotes(ctx, infID,
			types.TimeoutReason_TIMEOUT_REASON_REFUSED, payload, verifiers, nil)
		require.NoError(t, err, "collect timeout votes for inference %d", infID)
		session.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{
			TimeoutInference: &types.MsgTimeoutInference{
				InferenceId: infID,
				Reason:      types.TimeoutReason_TIMEOUT_REASON_REFUSED,
				Votes:       votes,
			},
		}})
	}

	preFinNonce := session.Nonce()
	err = session.Finalize(ctx)

	aliveHosts := faultNumHosts - numDead
	threshold := 2*faultNumHosts/3 + 1
	expectSuccess := aliveHosts >= threshold
	if expectSuccess {
		require.NoError(t, err, "finalize should succeed with %d/%d alive (threshold %d)",
			aliveHosts, faultNumHosts, threshold)
	} else {
		require.Error(t, err, "finalize should fail with %d/%d alive (threshold %d)",
			aliveHosts, faultNumHosts, threshold)
		require.Contains(t, err.Error(), "insufficient signatures")
	}
	postFinNonce := session.Nonce()

	st := session.StateMachine().SnapshotState()

	killNonce := uint64(halfInf)
	sigs := session.Signatures()
	for nonce, slotSigs := range sigs {
		if nonce <= killNonce {
			continue
		}
		for slotID := range slotSigs {
			require.False(t, deadSlots[slotID],
				"dead slot %d should not have signatures after kill (nonce %d)", slotID, nonce)
		}
	}

	signedAlive := make(map[uint32]bool)
	for _, slotSigs := range sigs {
		for slotID := range slotSigs {
			if !deadSlots[slotID] {
				signedAlive[slotID] = true
			}
		}
	}

	allRecords := session.StateMachine().ExportAllInferenceRecords()
	statusCounts := make(map[types.InferenceStatus]int)
	for _, rec := range allRecords {
		statusCounts[rec.Status]++
	}

	timedOutCount := statusCounts[types.StatusTimedOut]
	require.Equal(t, len(pendingDeadIDs), timedOutCount,
		"timed out inferences: expected %d, got %d", len(pendingDeadIDs), timedOutCount)

	deadSlotsWithMissed := make(map[uint32]bool)
	for _, infID := range pendingDeadIDs {
		rec, ok := allRecords[infID]
		require.True(t, ok, "inference %d missing from live and sealed records", infID)
		require.Equal(t, types.StatusTimedOut, rec.Status,
			"inference %d should be timed out, got %d", infID, rec.Status)
		deadSlotsWithMissed[rec.ExecutorSlot] = true
	}
	totalMissed := 0
	for slot := range deadSlotsWithMissed {
		missed := st.HostStats[slot].Missed
		require.Greater(t, missed, uint32(0),
			"dead slot %d should have missed > 0", slot)
		totalMissed += int(missed)
	}
	require.Equal(t, len(pendingDeadIDs), totalMissed,
		"total missed across dead slots should equal %d, got %d", len(pendingDeadIDs), totalMissed)

	timedOutRefund := uint64(len(pendingDeadIDs)) * reservedCostPerInf
	require.GreaterOrEqual(t, st.Balance, expectedBalance+timedOutRefund,
		"balance should increase by at least timeout refund: pre=%d post=%d refund=%d",
		expectedBalance, st.Balance, timedOutRefund)

	for slot := uint32(0); slot < faultNumHosts; slot++ {
		hs := st.HostStats[slot]
		require.Zero(t, hs.RequiredValidations,
			"slot %d should keep RequiredValidations at 0", slot)
		require.Zero(t, hs.CompletedValidations,
			"slot %d should keep CompletedValidations at 0", slot)
	}

	t.Logf("")
	t.Logf("--- fault test report (%d%% failure) ---", failPct)
	t.Logf("config: hosts=%d dead=%d alive=%d rounds=%d total_inferences=%d",
		faultNumHosts, numDead, faultNumHosts-numDead, faultRounds, totalInf)
	t.Logf("")
	t.Logf("inferences:")
	t.Logf("  healthy=%d/%d degraded=%d/%d", healthyCount, halfInf, degradedSuccess, halfInf)
	t.Logf("  failures: expected=%d actual=%d", expectedFailures, degradedFail)
	t.Logf("  pre_finalize:  pending=%d started=%d finished=%d",
		statusCountsPre[types.StatusPending], statusCountsPre[types.StatusStarted], statusCountsPre[types.StatusFinished])
	t.Logf("  post_finalize: pending=%d started=%d finished=%d timed_out=%d",
		statusCounts[types.StatusPending], statusCounts[types.StatusStarted],
		statusCounts[types.StatusFinished], timedOutCount)
	t.Logf("")
	t.Logf("timeouts:")
	t.Logf("  dead-host pending inferences: %d", len(pendingDeadIDs))
	t.Logf("  timed out: %d", timedOutCount)
	t.Logf("  total missed: %d", totalMissed)
	t.Logf("")
	t.Logf("state:")
	t.Logf("  nonce: pre_finalize=%d post_finalize=%d (inferences=%d)",
		preFinNonce, postFinNonce, totalInf)
	t.Logf("  balance: pre=%d post=%d (timeout refund=%d)",
		expectedBalance, st.Balance, timedOutRefund)
	if expectSuccess {
		t.Logf("  finalize: succeeded (%d/%d alive >= threshold %d)", aliveHosts, faultNumHosts, threshold)
	} else {
		t.Logf("  finalize: failed as expected (%d/%d alive < threshold %d)", aliveHosts, faultNumHosts, threshold)
	}
	t.Logf("")
	t.Logf("signatures: %d/%d alive hosts signed", len(signedAlive), faultNumHosts-numDead)
	t.Logf("")
	t.Logf("host_stats:")
	for slot := uint32(0); slot < faultNumHosts; slot++ {
		hs := st.HostStats[slot]
		status := "alive"
		if deadSlots[slot] {
			status = "DEAD"
		}
		t.Logf("  slot %2d [%s]: cost=%d missed=%d invalid=%d req_val=%d comp_val=%d",
			slot, status, hs.Cost, hs.Missed, hs.Invalid, hs.RequiredValidations, hs.CompletedValidations)
	}
}
