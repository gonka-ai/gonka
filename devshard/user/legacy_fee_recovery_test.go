package user

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

func TestRecoverSession_LegacyNonceFees(t *testing.T) {
	const escrowID = "legacy-fees"
	const initialBalance = uint64(10000)
	signer, err := signing.SignerFromHex(fmt.Sprintf("%064x", 1))
	require.NoError(t, err)
	hosts := make([]*signing.Secp256k1Signer, 2)
	for i := range hosts {
		hosts[i], err = signing.SignerFromHex(fmt.Sprintf("%064x", i+2))
		require.NoError(t, err)
	}
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(group))
	config.CreateDevshardFee = 11
	config.FeePerNonce = 7
	verifier := signing.NewSecp256k1Verifier()
	start := func(id uint64) *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			InferenceId: id, Model: "llama", PromptHash: []byte("prompt"), InputLength: 100, MaxTokens: 64, StartedAt: 1000,
		}}}
	}

	// Roots recorded with the per-nonce fee implementation at c1a16d70bcf758de250d50f105fb6e0692ebf901; recomputing them here would hide replay incompatibility.
	var roots [][]byte
	for _, encoded := range []string{
		"ecfcc67f929039bc6493cbcdbb3870b722e20d17805451a064e075422a764736",
		"cce1982e1afdcbb82f595cbb55a017becea033357b7007c317e94bdb3508cea6",
		"4264fc36bed0340de9a21e5a4b3d44de52348b3153406f7f49bc96f83d37990e",
		"14905d22eb9892aad989c928909ed17ad131ed275b15c6ec60e5dbb9f6fbf5a6",
	} {
		root, err := hex.DecodeString(encoded)
		require.NoError(t, err)
		roots = append(roots, root)
	}
	var records []types.DiffRecord
	for i, txs := range [][]*types.DevshardTx{{start(1)}, nil, {start(3)}} {
		records = append(records, types.DiffRecord{
			Diff:      testutil.SignDiffWithRoot(t, signer, escrowID, uint64(i+1), txs, roots[i]),
			StateHash: roots[i],
		})
	}

	for _, mode := range []struct {
		name     string
		snapshot bool
	}{{name: "journal"}, {name: "snapshot_and_tail", snapshot: true}} {
		t.Run(mode.name, func(t *testing.T) {
			store := storage.NewMemory()
			require.NoError(t, store.CreateSession(storage.CreateSessionParams{
				EscrowID: escrowID, Version: "v6", CreatorAddr: signer.Address(), Config: config, Group: group, InitialBalance: initialBalance,
			}))
			for _, record := range records {
				require.NoError(t, store.AppendDiff(escrowID, record))
			}
			if mode.snapshot {
				prefix, err := state.NewStateMachine(escrowID, config, group, initialBalance, signer.Address(), verifier, store, state.WithVersion("v6"))
				require.NoError(t, err)
				_, err = prefix.ApplyDiff(records[0].Diff)
				require.NoError(t, err)
				require.NoError(t, writeSnapshotErr(store, escrowID, 1, prefix.ExportState(), map[int]uint64{0: 1, 1: 1},
					prefix.ExportCommittedEntries(), prefix.ExportSealedNonces(), prefix.ExportHeightSyncFloor()))
			}

			spy := &replaySpyStore{Storage: store}
			recovered, sm, err := RecoverSession(spy, signer, verifier, escrowID, "v6", group, make([]HostClient, len(group)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, recovered.Close()) })
			if mode.snapshot {
				require.Equal(t, 2, spy.replayedRecords(1))
			}
			require.Equal(t, uint64(3), recovered.Nonce())
			st := sm.SnapshotState()
			require.Equal(t, uint64(32), st.Fees)
			require.Equal(t, uint64(9640), st.Balance)
			for _, stats := range st.HostStats {
				require.Zero(t, stats.Assigned)
			}
			root, err := sm.ComputeStateRoot()
			require.NoError(t, err)
			require.Equal(t, roots[2], root)

			recovered.mu.Lock()
			diff, _, err := recovered.composeDiffLocked(context.Background(), nil)
			recovered.mu.Unlock()
			require.NoError(t, err)
			require.Equal(t, uint64(4), diff.Nonce)
			require.Equal(t, roots[3], diff.PostStateRoot)
			require.Equal(t, uint64(39), sm.SnapshotState().Fees)
			require.Equal(t, uint64(9633), sm.Balance())
		})
	}
}
