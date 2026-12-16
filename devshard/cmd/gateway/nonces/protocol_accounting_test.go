package nonces

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/registry"
	"devshard/types"
)

func TestSweepRecordsTheFrozenProtocolForAccounting(t *testing.T) {
	for _, tc := range []struct {
		version    string
		serviceFee uint64
	}{{version: "v6", serviceFee: 7}, {version: "v7"}, {version: "dev"}} {
		t.Run(tc.version, func(t *testing.T) {
			service, err := accounting.NewService(accounting.Settings{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			ledger := recorderFor(service)
			session := &scriptedSession{state: types.EscrowState{
				StateRootAndProtocolVersion: tc.version,
				Group:                       []types.SlotAssignment{{SlotID: 0, ValidatorAddress: "host"}},
				LatestNonce:                 100, FinalizeNonce: 91, Config: types.SessionConfig{FeePerNonce: 7},
			}}
			_, read := ledger.takeReadingIfRoutable(scriptedSource{session: session}, registry.EscrowState{ID: "escrow-1", Model: "llama"}, 7, true)
			require.True(t, read)
			ledger.RecordDiffFacts("escrow-1", []accounting.DiffFact{
				{Kind: accounting.DiffFactServiceNonce, Nonce: 2, Purpose: accounting.ServiceHeartbeat},
				{Kind: accounting.DiffFactServiceNonce, Nonce: 95, Purpose: accounting.ServiceFlush},
			})
			stored := service.Book.Snapshot().Escrows[0]
			require.Equal(t, tc.version, stored.Metadata.ProtocolVersion)
			require.Equal(t, uint64(91), stored.FinalizeNonce)
			records := service.Book.Query(accounting.QueryFilter{})
			require.Len(t, records, 1)
			require.Equal(t, tc.serviceFee, records[0].ServiceFee)
			require.Equal(t, uint64(1), records[0].ServiceNonces[accounting.ServiceFinalize])
		})
	}
}
