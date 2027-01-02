//go:build settlementintegration

package settlementwire

import (
	"encoding/json"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/keeper"
	chainTypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/gatewayprotocol/settlement"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

// Test flow:
// 1. Build a settlement payload whose host stats carry `Assigned` for three slots, and sign its root.
// 2. Write it as a settlement file and as the chain message.
// 3. Require both outputs to keep `Assigned` per slot, and the chain to accept the signed settlement.
func TestAssignedSettlementRuntimeToChain(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	payload := &state.SettlementPayload{
		EscrowID: "42", StateRootAndProtocolVersion: "v7", Nonce: 100,
		RestHash: make([]byte, 32),
		HostStats: map[uint32]*types.HostStats{
			0: {Assigned: 0},
			1: {Assigned: 3, Missed: 1, Invalid: 1, Cost: 10, Validated: 1, Finished: 2},
			2: {Assigned: 1, Cost: 20, Validated: 1, Finished: 1},
		},
		Signatures: map[uint32][]byte{},
	}
	root, err := settlement.Root(*payload)
	require.NoError(t, err)
	signBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(&types.StateSignatureContent{
		StateRoot: root, EscrowId: "42", Nonce: payload.Nonce,
	})
	require.NoError(t, err)
	slots := make([]string, len(keys))
	for i, key := range keys {
		payload.Signatures[uint32(i)], err = key.Sign(signBytes)
		require.NoError(t, err)
		slots[i] = key.Address()
	}
	input := settlement.Message{
		EscrowID:       42,
		StateRoot:      root,
		Nonce:          payload.Nonce,
		RestHash:       payload.RestHash,
		HostStats:      settlement.HostStatsBySlot(payload.HostStats),
		SlotSignatures: settlement.SignaturesBySlot(payload.Signatures),
		Fees:           payload.Fees,
		Version:        payload.StateRootAndProtocolVersion,
	}
	wireJSON, err := json.Marshal(settlement.NewFile(input))
	require.NoError(t, err)
	var parsed settlement.File
	require.NoError(t, json.Unmarshal(wireJSON, &parsed))
	wantAssigned := map[uint32]uint64{0: 0, 1: 3, 2: 1}
	fileAssigned := make(map[uint32]uint64, len(parsed.HostStats))
	for _, hs := range parsed.HostStats {
		fileAssigned[hs.SlotID] = hs.Assigned
	}
	require.Equal(t, wantAssigned, fileAssigned, "settlement file must retain Assigned for each slot")

	encoded, err := Marshal(slots[0], input)
	require.NoError(t, err)
	var msg chainTypes.MsgSettleDevshardEscrow
	require.NoError(t, msg.Unmarshal(encoded))
	chainAssigned := make(map[uint32]uint64, len(msg.HostStats))
	for _, hs := range msg.HostStats {
		chainAssigned[hs.SlotId] = hs.Assigned
	}
	require.Equal(t, wantAssigned, chainAssigned)
	hash, err := state.ComputeHostStatsHash(payload.HostStats)
	require.NoError(t, err)
	chainHash, err := keeper.ComputeDevshardHostStatsHash(msg.HostStats)
	require.NoError(t, err)
	require.Equal(t, hash, chainHash)
	escrow := chainTypes.DevshardEscrow{Id: 42, Creator: slots[0], Amount: 10000, Slots: slots}
	limits := &chainTypes.DevshardEscrowParams{MaxNonce: chainTypes.DefaultDevshardMaxNonce}
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, &msg, limits, nil, nil))
	for _, hs := range msg.HostStats {
		if hs.SlotId == 1 {
			hs.Assigned++
		}
	}
	require.ErrorContains(t, keeper.VerifyDevshardSettlement(escrow, &msg, limits, nil, nil), "state_root mismatch")

}
