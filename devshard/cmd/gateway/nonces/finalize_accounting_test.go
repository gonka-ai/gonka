package nonces

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/registry"
	"devshard/types"
)

// Test flow:
//  1. Read a routable session whose first finalize nonce precedes its latest nonce.
//  2. Record a heartbeat before the cutoff and a flush after it.
//  3. Verify accounting retains the cutoff, classifies the later diff as finalization and charges no inference fee.
func TestSweepRecordsTheFinalizeCutoffForAccounting(t *testing.T) {
	service, err := accounting.NewService(accounting.Settings{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	ledger := recorderFor(service)
	session := &scriptedSession{state: types.EscrowState{
		Group:       []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "host"}},
		LatestNonce: 100, FinalizeNonce: 91, Config: types.SessionConfig{FeePerNonce: 7},
	}}
	_, read := ledger.takeReadingIfRoutable(scriptedSource{session: session}, registry.EscrowState{ID: "escrow-1", Model: "llama"}, 7, true)
	require.True(t, read)
	ledger.RecordDiffFacts("escrow-1", []accounting.DiffFact{
		{Kind: accounting.DiffFactServiceNonce, Nonce: 2, Purpose: accounting.ServiceHeartbeat},
		{Kind: accounting.DiffFactServiceNonce, Nonce: 95, Purpose: accounting.ServiceFlush},
	})
	stored := service.Book.Snapshot().Escrows[0]
	require.Equal(t, uint64(91), stored.FinalizeNonce)
	records := service.Book.Query(accounting.QueryFilter{})
	require.Len(t, records, 1)
	require.Zero(t, records[0].InferenceFee)
	require.Equal(t, uint64(1), records[0].ServiceNonces[accounting.ServiceFinalize])
}
