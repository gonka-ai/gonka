package accounting

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

func TestInferenceAccounting_SignedCountsAndFreeServiceSurviveRestart(t *testing.T) {
	book := schemaTestBook(t)

	require.NoError(t, book.ObserveLatestNonce("e1", 6))
	observeCharging(t, book, 7, 0)
	require.NoError(t, book.ObserveHostStats("e1", 1, types.HostStats{AssignedInferences: 1, Missed: 1}))
	recordServiceNonce(t, book, 1, ServiceHeartbeat)
	recordServiceNonce(t, book, 3, ServiceFlush)
	before := recordFor(t, book, "p1")
	require.Equal(t, uint64(1), before.AssignedInferences)
	require.Equal(t, uint64(7), before.InferenceFee)
	require.Zero(t, before.ServiceFee)
	require.Equal(t, uint64(3), before.Assigned, "diff accounting remains available separately")
	after := recordFor(t, saveAndReload(t, book, openTestStore(t)), "p1")
	require.Equal(t, before.AssignedInferences, after.AssignedInferences)
	require.Equal(t, before.InferenceFee, after.InferenceFee)
	require.Zero(t, after.ServiceFee)
}

func TestInferenceAccounting_FindingsUseStartsRatherThanDiffs(t *testing.T) {
	book := newTestBook(t, 1)
	require.NoError(t, book.ObserveLatestNonce(testEscrow, 100))
	require.NoError(t, book.ObserveHostStats(testEscrow, 0, types.HostStats{
		AssignedInferences: 20, Missed: 2, Invalid: 2,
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
