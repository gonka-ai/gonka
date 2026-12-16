package accounting

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

func TestProtocolAccounting_FeesAndFindingsSurviveRestart(t *testing.T) {
	for _, tc := range []struct {
		version string
		legacy  bool
	}{
		{version: "v1", legacy: true},
		{version: "v6", legacy: true},
		{version: "6.9.1", legacy: true},
		{version: "v7"},
		{version: "v7.0.1"},
		{version: "v8"},
		{version: "dev"},
		{version: "testapp"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			book := NewBook(nil)
			require.NoError(t, book.OpenEscrow(EscrowMetadata{
				EscrowID: testEscrow, Model: testModel, CreationEpoch: testEpoch, ProtocolVersion: tc.version,
				Slots: []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "host"}},
			}))
			require.NoError(t, book.ObserveLatestNonce(testEscrow, 100))
			require.NoError(t, book.ObserveCharging(testEscrow, 7, 91))
			stats := types.HostStats{Assigned: 20, Missed: 2, Invalid: 1}
			var inferenceFee, serviceFee uint64 = 140, 0
			denominator := uint64(20)
			if tc.legacy {
				stats = types.HostStats{Missed: 30, Invalid: 10}
				inferenceFee, serviceFee, denominator = 0, 14, 100
			}
			require.NoError(t, book.ObserveHostStats(testEscrow, 0, stats))
			for _, service := range []struct {
				nonce   uint64
				purpose ServicePurpose
			}{{2, ServiceHeartbeat}, {4, ServiceFlush}, {91, ServiceFinalize}, {95, ServiceFlush}} {
				require.NoError(t, book.RecordServiceNonce(testEscrow, service.nonce, service.purpose))
			}
			check := func(book *Book) {
				t.Helper()
				records := book.Query(QueryFilter{})
				require.Len(t, records, 1)
				record := records[0]
				require.Equal(t, uint64(100), record.Assigned)
				require.Equal(t, stats.Assigned, record.AssignedInferences)
				require.Equal(t, inferenceFee, record.InferenceFee)
				require.Equal(t, serviceFee, record.ServiceFee)
				require.Equal(t, serviceFee, record.Slots[0].ServiceFee)
				for code, part := range map[string]uint64{FindingChainMisses: uint64(stats.Missed), FindingChainInvalid: uint64(stats.Invalid)} {
					finding := findingWithCode(t, record.Findings, code)
					require.Equal(t, part, finding.Part)
					require.Equal(t, denominator, finding.Whole)
					require.Equal(t, SeverityCritical, finding.Severity)
				}
				epochs := book.Epochs(QueryFilter{})
				require.Len(t, epochs, 1)
				require.Equal(t, serviceFee, epochs[0].ServiceFee)
				require.Equal(t, inferenceFee, epochs[0].InferenceFee)
			}
			check(book)
			restored := saveAndReload(t, book, openTestStore(t))
			check(restored)
			stored := restored.Snapshot().Escrows[0]
			require.Equal(t, tc.version, stored.Metadata.ProtocolVersion)
			require.Equal(t, uint64(91), stored.FinalizeNonce)
			require.NoError(t, restored.RecordServiceNonce(testEscrow, 99, ServiceFlush))
			check(restored)
			require.Equal(t, uint64(3), restored.Query(QueryFilter{})[0].ServiceNonces[ServiceFinalize])
		})
	}
}

func TestProtocolAccounting_MixedProtocolsUseTheirOwnDenominators(t *testing.T) {
	book := NewBook(nil)
	for _, escrow := range []struct {
		id, version string
		stats       types.HostStats
	}{
		{id: "legacy", version: "v6", stats: types.HostStats{Missed: 30, Invalid: 10}},
		{id: "current", version: "v7", stats: types.HostStats{Assigned: 20, Missed: 2, Invalid: 1}},
		{id: "service-only", version: "v7"},
	} {
		require.NoError(t, book.OpenEscrow(EscrowMetadata{
			EscrowID: escrow.id, Model: testModel, CreationEpoch: testEpoch, ProtocolVersion: escrow.version,
			Slots: []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "host"}},
		}))
		require.NoError(t, book.ObserveLatestNonce(escrow.id, 100))
		require.NoError(t, book.ObserveCharging(escrow.id, 7, 0))
		require.NoError(t, book.ObserveHostStats(escrow.id, 0, escrow.stats))
		require.NoError(t, book.RecordServiceNonce(escrow.id, 2, ServiceHeartbeat))
	}
	check := func(book *Book) {
		t.Helper()
		records := book.Query(QueryFilter{})
		require.Len(t, records, 1)
		record := records[0]
		require.Len(t, record.Slots, 3)
		require.Equal(t, uint64(300), record.Assigned)
		require.Equal(t, uint64(20), record.AssignedInferences)
		require.Equal(t, uint64(140), record.InferenceFee)
		require.Equal(t, uint64(7), record.ServiceFee)
		for code, part := range map[string]uint64{FindingChainMisses: 32, FindingChainInvalid: 11} {
			finding := findingWithCode(t, record.Findings, code)
			require.Equal(t, part, finding.Part)
			require.Equal(t, uint64(120), finding.Whole)
		}
	}
	check(book)
	check(saveAndReload(t, book, openTestStore(t)))
}

func TestProtocolAccounting_ZeroStartsAreNotLegacyAssignments(t *testing.T) {
	book := NewBook(nil)
	require.NoError(t, book.OpenEscrow(EscrowMetadata{
		EscrowID: testEscrow, ProtocolVersion: "v7", Slots: []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "host"}},
	}))
	require.NoError(t, book.ObserveLatestNonce(testEscrow, 100))
	require.NoError(t, book.ObserveCharging(testEscrow, 7, 0))
	require.NoError(t, book.RecordServiceNonce(testEscrow, 1, ServiceHeartbeat))
	records := book.Query(QueryFilter{})
	require.Len(t, records, 1)
	require.Zero(t, records[0].AssignedInferences)
	require.Zero(t, records[0].InferenceFee)
	require.Zero(t, records[0].ServiceFee)
}

func TestProtocolAccounting_ReopeningWithoutAVersionKeepsTheKnownProtocol(t *testing.T) {
	book := NewBook(nil)
	metadata := EscrowMetadata{
		EscrowID: testEscrow, ProtocolVersion: "v6", Slots: []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "host"}},
	}
	require.NoError(t, book.OpenEscrow(metadata))
	metadata.ProtocolVersion = ""
	require.NoError(t, book.OpenEscrow(metadata))
	require.NoError(t, book.ObserveCharging(testEscrow, 7, 0))
	require.NoError(t, book.RecordServiceNonce(testEscrow, 1, ServiceHeartbeat))
	require.Equal(t, "v6", book.Snapshot().Escrows[0].Metadata.ProtocolVersion)
	records := book.Query(QueryFilter{})
	require.Len(t, records, 1)
	require.Equal(t, uint64(7), records[0].ServiceFee)
}
