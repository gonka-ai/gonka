package keeper_test

import (
	"context"
	"strconv"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/group"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// A voided record refuses new votes and is never completed, even after a
// member removal lowers the bar below the votes it already holds. The mocks
// have no bank expectation, so any release fails the test.
func TestVoidedBridgeTransaction_RefusesVotesAndNeverCompletes(t *testing.T) {
	k, ms, ctx, mocks := setupKeeperWithMocks(t)

	epochIndex := uint64(462)
	members := []struct {
		addr   string
		weight int64
	}{
		{sdk.AccAddress([]byte("bridge_voter_a______")).String(), 150},
		{sdk.AccAddress([]byte("bridge_voter_b______")).String(), 100},
		{sdk.AccAddress([]byte("bridge_voter_c______")).String(), 50},
	}
	var total int64
	vws := make([]*types.ValidationWeight, 0, len(members))
	parts := make([]*types.ActiveParticipant, 0, len(members))
	for _, m := range members {
		total += m.weight
		vws = append(vws, &types.ValidationWeight{MemberAddress: m.addr, Weight: m.weight})
		parts = append(parts, &types.ActiveParticipant{Index: m.addr})
		mocks.AccountKeeper.EXPECT().HasAccount(gomock.Any(), sdk.MustAccAddressFromBech32(m.addr)).Return(true).AnyTimes()
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, epochIndex))
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex: epochIndex, EpochGroupId: 1837, TotalWeight: total, ValidationWeights: vws,
	})
	require.NoError(t, k.SetActiveParticipants(ctx, types.ActiveParticipants{EpochId: epochIndex, Participants: parts}))

	removed := map[string]bool{}
	keepertest.ExpectLiveGroupInfo(mocks.GroupKeeper)
	mocks.GroupKeeper.EXPECT().GroupMembers(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, *group.QueryGroupMembersRequest) (*group.QueryGroupMembersResponse, error) {
			var out []*group.GroupMember
			for _, m := range members {
				if removed[m.addr] {
					continue
				}
				out = append(out, &group.GroupMember{GroupId: 1837, Member: &group.Member{Address: m.addr, Weight: strconv.FormatInt(m.weight, 10)}})
			}
			return &group.QueryGroupMembersResponse{Members: out}, nil
		}).AnyTimes()
	mocks.GroupKeeper.EXPECT().UpdateGroupMembers(gomock.Any(), gomock.Any()).Return(&group.MsgUpdateGroupMembersResponse{}, nil).AnyTimes()
	mocks.GroupKeeper.EXPECT().UpdateGroupMetadata(gomock.Any(), gomock.Any()).Return(&group.MsgUpdateGroupMetadataResponse{}, nil).AnyTimes()

	const contract = "0x972a7a92d92796a98801a8818bcf91f1648f2f68"
	recipient := sdk.AccAddress([]byte("bridge_recipient____")).String()
	k.SetBridgeContractAddress(ctx, types.BridgeContractAddress{Id: "1", ChainId: "ethereum", Address: contract})
	msg := func(v string) *types.MsgBridgeExchange {
		return &types.MsgBridgeExchange{
			OriginChain: "ethereum", ContractAddress: contract, OwnerAddress: recipient,
			Amount: "5000000000000", BlockNumber: "26443657", ReceiptIndex: "7", Validator: v,
		}
	}
	record := func() *types.BridgeTransaction {
		tx, found := k.GetBridgeTransactionByContent(ctx, &types.BridgeTransaction{
			ChainId: "ethereum", ContractAddress: contract, OwnerAddress: recipient,
			Amount: "5000000000000", BlockNumber: "26443657", ReceiptIndex: "7",
		})
		require.True(t, found)
		return tx
	}

	// 150 of 300: one short of the 151 majority.
	_, err := ms.BridgeExchange(ctx, msg(members[0].addr))
	require.NoError(t, err)
	require.Equal(t, types.BridgeTransactionStatus_BRIDGE_PENDING, record().Status)

	n, err := k.VoidPendingBridgeTransactions(ctx, []uint64{epochIndex}, "bridge incident 2026-11-18")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	voided := record()
	require.Equal(t, types.BridgeTransactionStatus_BRIDGE_VOIDED, voided.Status)
	require.Equal(t, []string{members[0].addr}, voided.Validators, "votes already cast stay on the record")

	// A new vote would have completed it (250 of 300). It is refused and not stored.
	_, err = ms.BridgeExchange(ctx, msg(members[1].addr))
	require.ErrorIs(t, err, types.ErrBridgeTransactionVoided)
	after := record()
	require.Equal(t, types.BridgeTransactionStatus_BRIDGE_VOIDED, after.Status)
	require.Equal(t, voided.TotalValidationPower, after.TotalValidationPower)
	require.Equal(t, []string{members[0].addr}, after.Validators)

	// Removing C lowers the bar to 126, below A's 150. The re-check must not complete it.
	eg, err := k.GetEpochGroup(ctx, epochIndex, "")
	require.NoError(t, err)
	require.NoError(t, eg.RemoveMember(ctx, &types.Participant{Address: members[2].addr}))
	removed[members[2].addr] = true
	k.MarkBridgeEpochForRecheck(ctx, epochIndex)
	k.RecheckPendingBridgeTransactions(ctx)
	require.Equal(t, types.BridgeTransactionStatus_BRIDGE_VOIDED, record().Status)

	// The backfill does not index it again.
	indexed, err := k.BackfillBridgePendingIndex(ctx)
	require.NoError(t, err)
	require.Zero(t, indexed)
}
