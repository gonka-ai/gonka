package state

import (
	"math"
	"testing"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
	"github.com/stretchr/testify/require"
)

func newInferenceAccountingSM(t *testing.T, balance uint64, version string) (*StateMachine, *signing.Secp256k1Signer) {
	t.Helper()
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	cfg := testutil.DefaultConfig(len(group))
	cfg.FeePerNonce = 7
	sm, err := NewStateMachine("escrow-1", cfg, group, balance, user.Address(), signing.NewSecp256k1Verifier(),
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), cfg, group, balance), WithStateRootAndProtocolVersion(version))
	require.NoError(t, err)
	seedFloor(t, sm, 100, []byte{0xaa})
	return sm, user
}

func inferenceStart(nonce uint64) *types.DevshardTx {
	return txStart(&types.MsgStartInference{InferenceId: nonce, Model: "llama", PromptHash: []byte("prompt"), InputLength: 100, MaxTokens: testutil.TestMaxTokens, ObservedHeight: 100, ObservedBlockHash: []byte{0xaa}, ObservedTimeMs: 100 * testutil.HeightClockBlockMs})
}

// Test flow:
//  1. Apply two Starts, empty service diffs and finalization through strict and best-effort paths.
//  2. Verify only Starts increase fees and assignments, including after all live inferences are sealed.
//  3. Round-trip the snapshot and replay the journal from genesis, then compare the retained counters and fees.
func TestInferenceAccounting_StartsOnlyAndReplay(t *testing.T) {
	for _, bestEffort := range []bool{false, true} {
		t.Run(map[bool]string{false: "strict", true: "best-effort"}[bestEffort], func(t *testing.T) {
			sm, user := newInferenceAccountingSM(t, 10000, types.DevshardStateRootAndProtocolVersion)
			before := sm.SnapshotState()
			for i, txs := range [][]*types.DevshardTx{{inferenceStart(1)}, nil, {inferenceStart(3)}, {txFinalize()}, nil, nil} {
				nonce := uint64(i + 1)
				if i == 3 {
					seedFloor(t, sm, 104, []byte{0xaa})
				}
				if bestEffort {
					_, _, err := sm.ApplyLocalBestEffort(nonce, txs)
					require.NoError(t, err)
				} else {
					_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
					require.NoError(t, err)
				}
				st := sm.SnapshotState()
				expected := uint64(1)
				if nonce >= 3 {
					expected = 2
				}
				require.Equal(t, before.Fees+7*expected, st.Fees)
				require.Equal(t, expected, st.HostStats[1].Assigned)
				require.Zero(t, st.HostStats[0].Assigned)
			}
			st := sm.SnapshotState()
			require.Equal(t, types.PhaseSettlement, st.Phase)
			require.Empty(t, st.Inferences)
			data, err := types.MarshalStateSnapshotProto(&st, nil, nil, nil)
			require.NoError(t, err)
			restored, _, _, _, err := types.UnmarshalStateSnapshotProto(data)
			require.NoError(t, err)
			require.Equal(t, st.HostStats, restored.HostStats)
			replay, _ := newInferenceAccountingSM(t, 10000, types.DevshardStateRootAndProtocolVersion)
			for i, txs := range [][]*types.DevshardTx{{inferenceStart(1)}, nil, {inferenceStart(3)}, {txFinalize()}, nil, nil} {
				if i == 3 {
					seedFloor(t, replay, 104, []byte{0xaa})
				}
				_, _, err := replay.ApplyLocalBestEffort(uint64(i+1), txs)
				require.NoError(t, err)
			}
			require.Equal(t, st.HostStats, replay.SnapshotState().HostStats)
			require.Equal(t, st.Fees, replay.SnapshotState().Fees)
		})
	}
}

// Test flow:
//  1. Attempt a Start with enough balance for its reservation but not its fee in strict and best-effort modes.
//  2. Verify both failures preserve the complete state.
//  3. Preview a funded Start, commit it once and verify its assignment and fee are applied exactly once.
func TestInferenceAccounting_AtomicRollbackAndPreview(t *testing.T) {
	for _, bestEffort := range []bool{false, true} {
		sm, user := newInferenceAccountingSM(t, balanceForReservationWithoutFee, types.DevshardStateRootAndProtocolVersion)
		before := sm.SnapshotState()
		if bestEffort {
			_, _, err := sm.ApplyLocalBestEffort(1, []*types.DevshardTx{inferenceStart(1)})
			require.ErrorIs(t, err, types.ErrInsufficientBalance)
		} else {
			_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{inferenceStart(1)}))
			require.ErrorIs(t, err, types.ErrInsufficientBalance)
		}
		require.Equal(t, before, sm.SnapshotState())
	}
	sm, _ := newInferenceAccountingSM(t, 10000, types.DevshardStateRootAndProtocolVersion)
	before := sm.SnapshotState()
	preview, err := sm.PreviewLocalBestEffort(1, []*types.DevshardTx{inferenceStart(1)})
	require.NoError(t, err)
	require.Equal(t, before, sm.SnapshotState())
	require.True(t, sm.CommitValidated(preview))
	require.Equal(t, uint64(1), sm.SnapshotState().HostStats[1].Assigned)
	require.Equal(t, before.Fees+7, sm.SnapshotState().Fees)
	require.False(t, sm.CommitValidated(preview))
}

// Test flow:
//  1. Open fee-bearing state machines with release and development build labels.
//  2. Apply one Start between two empty service diffs for each label.
//  3. Verify every label charges one Start fee and counts one assignment.
func TestInferenceAccounting_IsIndependentOfBuildLabel(t *testing.T) {
	for _, version := range []string{"v7", "dev", "test-build"} {
		t.Run(version, func(t *testing.T) {
			sm, user := newInferenceAccountingSM(t, 10000, version)
			before := sm.SnapshotState()
			for i, txs := range [][]*types.DevshardTx{nil, {inferenceStart(2)}, nil} {
				_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", uint64(i+1), txs))
				require.NoError(t, err)
			}
			st := sm.SnapshotState()
			require.Equal(t, before.Fees+7, st.Fees)
			require.Equal(t, uint64(1), st.HostStats[0].Assigned)
		})
	}
}

// Test flow:
//  1. Apply a Start and sign its executor receipt and Finish.
//  2. Carry those messages either in a service diff or alongside the next Start.
//  3. Verify the inference finishes and only the Starts contribute assignments and fees.
func TestInferenceAccounting_QuietSettleAndPiggyback(t *testing.T) {
	for _, piggyback := range []bool{false, true} {
		t.Run(map[bool]string{false: "quiet-settle", true: "next-start"}[piggyback], func(t *testing.T) {
			hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
			sm, user := newTestSM(t, hosts, 10000)
			sm.state.StateRootAndProtocolVersion = types.DevshardStateRootAndProtocolVersion
			sm.state.Config.FeePerNonce = 7
			seedFloor(t, sm, 100, []byte{0xaa})
			_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{inferenceStart(1)}))
			require.NoError(t, err)
			receipt := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
			finish := &types.MsgFinishInference{InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash, InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1, EscrowId: "escrow-1"}
			finish.ProposerSig = testutil.SignProposerTx(t, hosts[1], finish)
			txs := []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: receipt}), txFinish(finish)}
			expected := uint64(1)
			if piggyback {
				txs = append(txs, inferenceStart(2))
				expected++
			}
			_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 2, restamp(t, sm, hosts, "escrow-1", 2, txs)))
			require.NoError(t, err)
			st := sm.SnapshotState()
			require.Equal(t, uint64(7)*expected, st.Fees)
			require.Equal(t, expected, st.HostStats[0].Assigned+st.HostStats[1].Assigned)
			require.Equal(t, types.StatusFinished, st.Inferences[1].Status)
		})
	}
}

// Test flow:
//  1. Apply a Start whose reservation and fee consume the entire balance.
//  2. Apply an empty service diff with no balance remaining.
//  3. Verify the service diff succeeds and adds no inference fee.
func TestInferenceAccounting_ServiceDiffDoesNotNeedFeeBalance(t *testing.T) {
	sm, user := newInferenceAccountingSM(t, balanceForReservationWithoutFee+7, types.DevshardStateRootAndProtocolVersion)
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{inferenceStart(1)}))
	require.NoError(t, err)
	require.Zero(t, sm.SnapshotState().Balance)
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 2, nil))
	require.NoError(t, err)
	require.Equal(t, uint64(7), sm.SnapshotState().Fees)
}

// Test flow:
//  1. Sign a Start diff with an incorrect post-state root.
//  2. Apply the diff and verify the error restores the complete state, including its assignment and fee.
func TestInferenceAccounting_RootMismatchRollsBackAssignment(t *testing.T) {
	sm, user := newInferenceAccountingSM(t, 10000, types.DevshardStateRootAndProtocolVersion)
	before := sm.SnapshotState()
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, []*types.DevshardTx{inferenceStart(1)}, make([]byte, 32))
	_, err := sm.ApplyDiff(diff)
	require.Error(t, err)
	require.Equal(t, before, sm.SnapshotState())
}

// Test flow:
//  1. Place a valid Start before a confirmation for a nonexistent inference in the same diff.
//  2. Apply that diff through strict and best-effort paths.
//  3. Verify strict apply rolls back the state and root while best-effort apply retains only the Start and its single reservation, fee and assignment.
func TestInferenceAccounting_ErrorAfterStart(t *testing.T) {
	for _, bestEffort := range []bool{false, true} {
		t.Run(map[bool]string{false: "strict", true: "best-effort"}[bestEffort], func(t *testing.T) {
			sm, user := newInferenceAccountingSM(t, 10000, types.DevshardStateRootAndProtocolVersion)
			before := sm.SnapshotState()
			beforeRoot, err := sm.ComputeStateRoot()
			require.NoError(t, err)
			start := inferenceStart(1)
			badReceipt := txConfirm(&types.MsgConfirmStart{InferenceId: 999})
			txs := []*types.DevshardTx{start, badReceipt}
			if bestEffort {
				_, applied, err := sm.ApplyLocalBestEffort(1, txs)
				require.NoError(t, err)
				require.Equal(t, []*types.DevshardTx{start}, applied)
				after := sm.SnapshotState()
				require.Equal(t, before.Fees+7, after.Fees)
				require.Equal(t, before.Balance-164-7, after.Balance)
				require.Equal(t, uint64(1), after.HostStats[1].Assigned)
				require.Zero(t, after.HostStats[0].Assigned)
				require.Len(t, after.Inferences, 1)
				require.Contains(t, after.Inferences, uint64(1))
				require.Equal(t, uint64(1), after.LatestNonce)
			} else {
				_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, txs))
				require.ErrorIs(t, err, types.ErrInferenceNotFound)
				require.Equal(t, before, sm.SnapshotState(), "the later error must undo the Start's fee, reservation and assignment")
				afterRoot, err := sm.ComputeStateRoot()
				require.NoError(t, err)
				require.Equal(t, beforeRoot, afterRoot)
			}
		})
	}
}

// Test flow:
//  1. Build Starts with incorrect or reused inference IDs, replayed nonces and multiple Starts in one diff.
//  2. Submit each case through strict and best-effort paths.
//  3. Verify the expected errors leave the complete state and root unchanged and apply no transactions.
func TestInferenceAccounting_RejectedStartDoesNotCharge(t *testing.T) {
	cases := []struct {
		name  string
		seed  bool
		nonce uint64
		txs   []*types.DevshardTx
		want  error
	}{
		{name: "wrong inference ID", nonce: 1, txs: []*types.DevshardTx{inferenceStart(2)}, want: types.ErrInvalidInferenceID},
		{name: "reused inference ID at new nonce", seed: true, nonce: 2, txs: []*types.DevshardTx{inferenceStart(1)}, want: types.ErrInvalidInferenceID},
		{name: "replayed Start diff", seed: true, nonce: 1, txs: []*types.DevshardTx{inferenceStart(1)}, want: types.ErrInvalidNonce},
		{name: "two Starts in one diff", nonce: 1, txs: []*types.DevshardTx{inferenceStart(1), inferenceStart(1)}, want: types.ErrMultipleStartMsgs},
	}
	for _, bestEffort := range []bool{false, true} {
		t.Run(map[bool]string{false: "strict", true: "best-effort"}[bestEffort], func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					sm, user := newInferenceAccountingSM(t, 10000, types.DevshardStateRootAndProtocolVersion)
					if tc.seed {
						_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{inferenceStart(1)}))
						require.NoError(t, err)
					}
					before := sm.SnapshotState()
					beforeRoot, err := sm.ComputeStateRoot()
					require.NoError(t, err)
					if bestEffort {
						_, applied, err := sm.ApplyLocalBestEffort(tc.nonce, tc.txs)
						require.ErrorIs(t, err, tc.want)
						require.Empty(t, applied)
					} else {
						_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", tc.nonce, tc.txs))
						require.ErrorIs(t, err, tc.want)
					}
					require.Equal(t, before, sm.SnapshotState(), "a rejected Start must not change fees, balance or assignments")
					afterRoot, err := sm.ComputeStateRoot()
					require.NoError(t, err)
					require.Equal(t, beforeRoot, afterRoot)
				})
			}
		})
	}
}

// Test flow:
//  1. Seed assignment and fee totals beyond normal nonce caps at their last representable values and at overflow boundaries.
//  2. Apply a Start through strict and best-effort paths, checking the typed overflow error and its context.
//  3. Verify failures preserve the complete state and root, while valid boundary values commit once.
func TestInferenceAccounting_ArithmeticLimits(t *testing.T) {
	cases := []struct {
		name           string
		assigned, fees uint64
		overflow       bool
		wantContext    string
	}{
		{name: "assignment overflow", assigned: math.MaxUint64, overflow: true, wantContext: "assigned inference count overflow for slot 1"},
		{name: "last representable assignment", assigned: math.MaxUint64 - 1},
		{name: "fee addition overflow", fees: math.MaxUint64 - 6, overflow: true, wantContext: "inference fee overflow"},
		{name: "last representable fee total", fees: math.MaxUint64 - 7},
	}
	for _, bestEffort := range []bool{false, true} {
		t.Run(map[bool]string{false: "strict", true: "best-effort"}[bestEffort], func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					sm, user := newInferenceAccountingSM(t, 10000, types.DevshardStateRootAndProtocolVersion)
					sm.state.HostStats[1].Assigned = tc.assigned
					sm.state.Fees = tc.fees
					before := sm.SnapshotState()
					beforeRoot, err := sm.ComputeStateRoot()
					require.NoError(t, err)
					txs := []*types.DevshardTx{inferenceStart(1)}
					var applyErr error
					if bestEffort {
						_, applied, err := sm.ApplyLocalBestEffort(1, txs)
						applyErr = err
						if tc.overflow {
							require.Empty(t, applied)
						} else {
							require.Equal(t, txs, applied)
						}
					} else {
						_, applyErr = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, txs))
					}
					if tc.overflow {
						require.ErrorIs(t, applyErr, types.ErrCostOverflow)
						require.ErrorContains(t, applyErr, tc.wantContext)
						require.Equal(t, before, sm.SnapshotState(), "overflow must roll back even the token reservation")
						afterRoot, err := sm.ComputeStateRoot()
						require.NoError(t, err)
						require.Equal(t, beforeRoot, afterRoot)
					} else {
						require.NoError(t, applyErr)
						after := sm.SnapshotState()
						require.Equal(t, tc.assigned+1, after.HostStats[1].Assigned)
						require.Equal(t, tc.fees+7, after.Fees)
						require.Equal(t, before.Balance-164-7, after.Balance)
					}
				})
			}
		})
	}
}
