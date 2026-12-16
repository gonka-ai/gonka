package accounting

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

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
	require.Equal(t, uint64(7), before.InferenceFee)
	require.Zero(t, before.ServiceFee)
	require.Equal(t, uint64(3), before.Assigned, "diff accounting remains available separately")
	restored := saveAndReload(t, book, openTestStore(t))
	after := recordFor(t, restored, "p1")
	require.Equal(t, before.AssignedInferences, after.AssignedInferences)
	require.Equal(t, before.InferenceFee, after.InferenceFee)
	require.Zero(t, after.ServiceFee)
	require.Equal(t, uint64(1), after.ServiceNonces[ServiceFinalize])
	require.Equal(t, uint64(5), restored.Snapshot().Escrows[0].FinalizeNonce)
	require.NoError(t, restored.RecordServiceNonce("e1", 7, ServiceFlush))
	require.Equal(t, uint64(2), recordFor(t, restored, "p1").ServiceNonces[ServiceFinalize])
}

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

func TestInferenceAccounting_ServiceOnlyEscrowHasNoInferenceFees(t *testing.T) {
	book := newTestBook(t, 1)
	require.NoError(t, book.ObserveCharging(testEscrow, 7, 0))
	for nonce := uint64(1); nonce <= 100; nonce++ {
		require.NoError(t, book.RecordServiceNonce(testEscrow, nonce, ServiceHeartbeat))
	}
	records := saveAndReload(t, book, openTestStore(t)).Query(QueryFilter{})
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, uint64(100), record.Assigned)
	require.Zero(t, record.AssignedInferences)
	require.Zero(t, record.InferenceFee)
	require.Zero(t, record.ServiceFee)
}
