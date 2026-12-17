package settlementwire

import (
	"encoding/hex"
	"slices"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/keeper"
	chain "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/bridge"
	"devshard/gatewayprotocol/settlement"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

// Test flow:
//  1. Run Starts, heartbeat service diffs and finalization under supported numeric protocol tags.
//  2. Build and sign the runtime settlement, then encode and decode the chain message.
//  3. Verify the runtime and settlement roots agree and chain verification accepts the signed assignments and Start fees.
func TestInferenceAccounting_SettlementFromRuntimeToChain(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")
	state.SetFallbackHeaderTimes(testutil.HeightClock{})
	for _, version := range []string{"v7", "v7.0.1", "v8"} {
		t.Run(version, func(t *testing.T) {
			testInferenceAccountingSettlementVersion(t, version)
		})
	}
}

// Test flow:
//  1. Bind runtime sessions from escrows with explicit, omitted and custom fees.
//  2. Run two Starts with service diffs, finalize and encode the signed settlement.
//  3. Verify the chain accepts the expected fees resolved from each escrow.
func TestInferenceAccounting_SettlementUsesBoundEscrowFees(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")
	state.SetFallbackHeaderTimes(testutil.HeightClock{})
	for _, version := range []string{"v7"} {
		for _, tc := range []struct {
			name                                 string
			createFee, feePerStart, expectedFees uint64
		}{
			{name: "defaults", createFee: 10_000, feePerStart: 1_000, expectedFees: 12_000},
			{name: "both omitted", expectedFees: 12_000},
			{name: "start fee omitted", createFee: 10_000, expectedFees: 12_000},
			{name: "create fee omitted", feePerStart: 1_000, expectedFees: 12_000},
			{name: "custom fees", createFee: 12_345, feePerStart: 19, expectedFees: 12_383},
		} {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				testInferenceAccountingSettlementFees(t, version, tc.createFee, tc.feePerStart, tc.expectedFees)
			})
		}
	}
}

func testInferenceAccountingSettlementVersion(t *testing.T, version string) {
	t.Helper()
	testInferenceAccountingSettlementFees(t, version, 10, 7, 24)
}

func testInferenceAccountingSettlementFees(t *testing.T, version string, createFee, feePerStart, expectedFees uint64) {
	t.Helper()
	user := testutil.MustGenerateKey(t)
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(hosts)
	const amount = 1_000_000
	escrow := chain.DevshardEscrow{Id: 1, Creator: user.Address(), Amount: amount, Slots: []string{hosts[0].Address(), hosts[1].Address()}, TokenPrice: 1, CreateDevshardFee: createFee, FeePerNonce: feePerStart}
	info, err := bridge.EscrowInfoFromQuery(escrow.Id, &escrow)
	require.NoError(t, err)
	cfg := bridge.SessionConfigAtBind(len(group), info)
	sm, err := state.NewStateMachine("1", cfg, group, amount, user.Address(), signing.NewSecp256k1Verifier(), testutil.MustMemoryStore(t, "1", user.Address(), cfg, group, amount), state.WithStateRootAndProtocolVersion(version))
	require.NoError(t, err)
	start := func(n uint64) *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{InferenceId: n, Model: "llama", PromptHash: []byte("prompt"), InputLength: 100, MaxTokens: testutil.TestMaxTokens, ObservedHeight: 100, ObservedBlockHash: []byte{0xaa}, ObservedTimeMs: 100 * testutil.HeightClockBlockMs}}}
	}
	heartbeat := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{SlotsNum: 2, Reason: string(heightsync.ReasonQuietSession)}}}
	ack := func(slot uint32, refNonce, height uint64) *types.DevshardTx {
		msg := &types.MsgHeightAck{RefNonce: refNonce, SlotId: slot, ObservedHeight: height, ObservedBlockHash: []byte{0xaa}, ObservedTimeMs: int64(height) * testutil.HeightClockBlockMs, SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff}}
		require.NoError(t, heightsync.SignAck(hosts[slot], msg))
		return &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: msg}}
	}
	advance := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{SlotsNum: 2, Reason: string(heightsync.ReasonQuietSession), ObservedHeight: 100, ObservedBlockHash: []byte{0xaa}, ObservedTimeMs: 100 * testutil.HeightClockBlockMs}}}
	finalize := &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}
	for i, txs := range [][]*types.DevshardTx{{heartbeat}, {ack(0, 1, 100)}, {ack(1, 1, 100)}, {start(4)}, nil, {start(6)}, {advance}, {ack(0, 7, 104)}, {ack(1, 7, 104)}, {finalize}, nil, nil} {
		_, _, err := sm.ApplyLocalBestEffort(uint64(i+1), txs)
		require.NoError(t, err)
	}
	st := sm.SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	payload, err := state.BuildSettlement("1", st, nil, st.LatestNonce)
	require.NoError(t, err)
	root, err := settlement.Root(*payload)
	require.NoError(t, err)
	runtimeRoot, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, runtimeRoot, root)
	msg := settlement.Message{EscrowID: 1, Version: st.StateRootAndProtocolVersion, Nonce: st.LatestNonce, Fees: st.Fees, RestHash: payload.RestHash, StateRoot: root, HostStats: settlement.HostStatsBySlot(st.HostStats)}
	sigBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(&types.StateSignatureContent{StateRoot: root, EscrowId: "1", Nonce: st.LatestNonce})
	require.NoError(t, err)
	for slot, host := range hosts {
		sig, err := host.Sign(sigBytes)
		require.NoError(t, err)
		msg.SlotSignatures = append(msg.SlotSignatures, settlement.SlotSignature{SlotID: uint32(slot), Signature: sig})
	}
	encoded, err := Marshal(user.Address(), msg)
	require.NoError(t, err)
	var decoded chain.MsgSettleDevshardEscrow
	require.NoError(t, decoded.Unmarshal(encoded))
	require.Equal(t, uint64(2), decoded.HostStats[0].Assigned)
	require.Equal(t, expectedFees, decoded.Fees)
	approved := []*chain.DevshardApprovedVersion{{Name: version}}
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, &decoded, &chain.DevshardEscrowParams{MaxNonce: 1000}, approved, nil))
}

// Test flow:
//  1. Hash host statistics with zero and nonzero Validated, Finished and Assigned counters against the legacy fields 1–6 golden.
//  2. Encode the statistics for chain verification and compare runtime and chain hashes.
//  3. Reverse slot order and map insertion order and verify the hashes remain unchanged.
func TestInferenceAccounting_HashMatchesChainIncludingAllCounters(t *testing.T) {
	const legacyHash = "a3231da94dd50999b9f609263ab7b666431576806437944779c10f8124579fd1"
	cases := []struct {
		name                string
		validated, finished uint32
		assigned            uint64
	}{
		{name: "legacy zero counters"},
		{name: "validated", validated: 3},
		{name: "finished", finished: 4},
		{name: "assigned", assigned: 1 << 40},
		{name: "all counters", validated: 3, finished: 4, assigned: 1 << 40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stats := map[uint32]*types.HostStats{
				0: {Missed: 1, Cost: 100, RequiredValidations: 10, CompletedValidations: 9,
					Validated: tc.validated, Finished: tc.finished, Assigned: tc.assigned},
				1: {Invalid: 1, Cost: 200, RequiredValidations: 10, CompletedValidations: 8},
			}
			hostHash, err := state.ComputeHostStatsHash(stats)
			require.NoError(t, err)
			if tc.validated == 0 && tc.finished == 0 && tc.assigned == 0 {
				assert.Equal(t, legacyHash, hex.EncodeToString(hostHash), "zero counters must retain the legacy hash")
			} else {
				assert.NotEqual(t, legacyHash, hex.EncodeToString(hostHash), "each nonzero counter must enter the hash")
			}

			encoded, err := Marshal("creator", settlement.Message{HostStats: settlement.HostStatsBySlot(stats)})
			require.NoError(t, err)
			var decoded chain.MsgSettleDevshardEscrow
			require.NoError(t, decoded.Unmarshal(encoded))
			chainHash, err := keeper.ComputeDevshardHostStatsHash(decoded.HostStats)
			require.NoError(t, err)
			assert.Equal(t, hostHash, chainHash, "runtime and chain must hash the same counters")

			slices.Reverse(decoded.HostStats)
			reorderedChainHash, err := keeper.ComputeDevshardHostStatsHash(decoded.HostStats)
			require.NoError(t, err)
			assert.Equal(t, hostHash, reorderedChainHash, "chain hashing must ignore slot input order")

			reordered := make(map[uint32]*types.HostStats, len(stats))
			for _, slot := range []uint32{1, 0} {
				reordered[slot] = stats[slot]
			}
			reorderedHostHash, err := state.ComputeHostStatsHash(reordered)
			require.NoError(t, err)
			assert.Equal(t, hostHash, reorderedHostHash, "runtime hashing must ignore map insertion order")
		})
	}
}
