package protocol

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

func TestConfirmDrainAccounting_HostReceiptThroughGatewayToSettlement(t *testing.T) {
	for _, early := range []bool{false, true} {
		name := "consistent source"
		if early {
			name = "controlled earlier host source"
		}
		t.Run(name, func(t *testing.T) {
			config := testutil.DefaultConfig(3)
			config.ExecutionTimeout = 10
			config.ValidationRate = 0
			env, rig := setupArmedHTTPEnv(t, 3, 1_000_000, 100, config)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			before := env.session.StateMachine().SnapshotState()
			prepared, err := env.session.PrepareInference(ctx, defaultParams())
			require.NoError(t, err)
			rec, ok := env.session.StateMachine().GetInference(prepared.Nonce())
			require.True(t, ok)
			require.EqualValues(t, 164, rec.ReservedCost)
			if early {
				// Deliberately inconsistent fixture input, not evidence that a verified chain produces these times.
				rig.mu.Lock()
				rig.times[rec.StartedAtHeight] = rec.StartedAtTimeMs - 10_000
				rig.mu.Unlock()
			}
			env.session.StateMachine().SetHeaderTimes(headertime.New())
			// Keep the real execution job unrun so settlement must account for an unfinished record without a Finish.
			resp, err := env.hosts[prepared.HostIdx()].HandleRequest(ctx, host.HostRequest{
				Diffs: env.session.Diffs(), Nonce: prepared.Nonce(), Payload: prepared.Payload(),
			})
			require.NoError(t, err)
			require.NotEmpty(t, resp.Receipt)
			require.NotNil(t, resp.ExecutionJob)
			require.NoError(t, env.session.ProcessResponse(prepared.HostIdx(), resp, prepared.Nonce()))
			require.NoError(t, env.session.SendPendingDiff(ctx))
			started, ok := env.session.StateMachine().GetInference(prepared.Nonce())
			require.True(t, ok)
			wantRecordStatus := types.StatusStarted
			wantConfirmMs := rec.StartedAtTimeMs
			if early {
				wantRecordStatus = types.StatusPending
				wantConfirmMs = 0
				require.Empty(t, env.session.PendingTxs(), "the gateway must not queue the early host receipt")
			}
			require.Equal(t, wantRecordStatus, started.Status)
			require.Equal(t, wantConfirmMs, started.ConfirmedAtTimeMs)
			rig.mu.Lock()
			rig.times[rec.StartedAtHeight] = rec.StartedAtTimeMs
			rig.mu.Unlock()
			env.session.StateMachine().SetHeaderTimes(env.headers)
			rig.raise(t, env.session, rec.StartedAtHeight+100)
			require.NoError(t, env.session.Finalize(ctx))
			st := env.session.StateMachine().SnapshotState()
			require.Equal(t, types.PhaseSettlement, st.Phase)
			require.Empty(t, st.Inferences)
			sealed, ok := env.session.StateMachine().LookupSealedInference(prepared.Nonce())
			require.True(t, ok)
			wantCost := uint64(0)
			wantStatus := types.StatusTimedOut
			require.Equal(t, wantStatus, sealed.Status)
			require.Equal(t, wantCost, sealed.ActualCost)
			require.Equal(t, before.Balance-wantCost, st.Balance)
			require.Equal(t, before.Fees, st.Fees)
			var totalCost uint64
			for slot, stats := range st.HostStats {
				delta := uint64(0)
				if slot == rec.ExecutorSlot {
					delta = wantCost
				}
				require.Equal(t, before.HostStats[slot].Cost+delta, stats.Cost)
				require.Equal(t, before.HostStats[slot].Missed, stats.Missed)
				totalCost += stats.Cost
			}
			require.Equal(t, uint64(1_000_000), st.Balance+st.Fees+totalCost)
			payload, err := state.BuildSettlement("escrow-1", st, env.session.Signatures()[env.session.Nonce()], env.session.Nonce())
			require.NoError(t, err)
			root, err := state.VerifySettlement(*payload, env.group, signing.NewSecp256k1Verifier(), nil)
			require.NoError(t, err)
			localRoot, err := env.session.StateMachine().ComputeStateRoot()
			require.NoError(t, err)
			require.Equal(t, localRoot, root)
			for _, h := range env.hosts {
				peerRoot, err := h.StateRoot()
				require.NoError(t, err)
				require.Equal(t, localRoot, peerRoot)
			}
		})
	}
}
