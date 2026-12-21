package accounting

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Record signed assignments, Start fees, service diffs and the first finalize nonce.
//  2. Persist and reload the accounting book, then record another service diff.
//  3. Verify signed counts and fees survive restart and the restored finalize cutoff classifies the new diff.
func TestInferenceAccounting_SignedCountsAndFreeServiceSurviveRestart(t *testing.T) {
	book := schemaTestBook(t)

	require.NoError(t, book.ObserveLatestNonce("e1", 6))
	observeCharging(t, book, 7, 5)
	require.NoError(t, book.ObserveHostStats("e1", 1, types.HostStats{Assigned: 1, Missed: 1}))
	recordServiceNonce(t, book, 1, ServiceHeartbeat)
	recordServiceNonce(t, book, 3, ServiceFlush)
	recordServiceNonce(t, book, 5, ServiceFinalize)
	recordServiceNonce(t, book, 6, ServiceFlush)
	before := recordFor(t, book, "p1")
	require.Equal(t, uint64(1), before.AssignedInferences)
	require.NotNil(t, before.InferenceFee)
	require.Equal(t, uint64(7), *before.InferenceFee)
	require.Equal(t, uint64(3), before.Assigned, "diff accounting remains available separately")
	restored := saveAndReload(t, book, openTestStore(t))
	after := recordFor(t, restored, "p1")
	require.Equal(t, before.AssignedInferences, after.AssignedInferences)
	require.Equal(t, before.InferenceFee, after.InferenceFee)
	require.Equal(t, uint64(1), after.ServiceNonces[ServiceFinalize])
	require.Equal(t, uint64(5), restored.Snapshot().Escrows[0].FinalizeNonce)
	require.NoError(t, restored.RecordServiceNonce("e1", 7, ServiceFlush))
	require.Equal(t, uint64(2), recordFor(t, restored, "p1").ServiceNonces[ServiceFinalize])
}

// Test flow:
//  1. Record twenty Starts with two misses and two invalid results among one hundred diffs.
//  2. Classify the remaining eighty diffs as heartbeats and query the participant findings.
//  3. Verify both failure rates use twenty Starts as their denominator and reach critical severity.
func TestInferenceAccounting_FindingsUseStartsRatherThanDiffs(t *testing.T) {
	book := newTestBook(t, 1)
	require.NoError(t, book.ObserveLatestNonce(testEscrow, 100))
	require.NoError(t, book.ObserveHostStats(testEscrow, 0, types.HostStats{
		Assigned: 20, Missed: 2, Invalid: 2,
	}))
	for nonce := uint64(21); nonce <= 100; nonce++ {
		require.NoError(t, book.RecordServiceNonce(testEscrow, nonce, ServiceHeartbeat))
	}
	records := book.Query(QueryFilter{})
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, uint64(100), record.Assigned)
	require.Equal(t, uint64(20), record.AssignedInferences)
	require.Equal(t, uint64(80), record.ServiceNonces[ServiceHeartbeat])
	for _, code := range []string{FindingChainMisses, FindingChainInvalid} {
		finding := findingWithCode(t, record.Findings, code)
		require.Equal(t, uint64(2), finding.Part)
		require.Equal(t, uint64(20), finding.Whole, "service diffs must not dilute the inference failure rate")
		require.Equal(t, SeverityCritical, finding.Severity, "2 of 20 is 10%%, above the 5%% critical threshold")
	}
}

// Test flow:
//  1. Configure a Start fee and record one hundred heartbeats without a Start.
//  2. Persist and reload the accounting book.
//  3. Verify diff assignments remain visible while signed assignments and inference fees stay zero.
func TestInferenceAccounting_ServiceOnlyEscrowHasNoInferenceFees(t *testing.T) {
	book := newTestBook(t, 1)
	require.NoError(t, book.ObserveCharging(testEscrow, 7, 0))
	for nonce := uint64(1); nonce <= 100; nonce++ {
		require.NoError(t, book.RecordServiceNonce(testEscrow, nonce, ServiceHeartbeat))
	}
	restored := saveAndReload(t, book, openTestStore(t))
	records := restored.Query(QueryFilter{})
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, uint64(100), record.Assigned)
	require.Zero(t, record.AssignedInferences)
	require.NotNil(t, record.InferenceFee)
	require.Zero(t, *record.InferenceFee)
	for _, report := range []any{record, record.Slots[0], restored.Epochs(QueryFilter{})[0]} {
		data, err := json.Marshal(report)
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &fields))
		require.JSONEq(t, "0", string(fields["assigned_inferences"]))
		require.JSONEq(t, "0", string(fields["inference_fee"]))
	}
}
