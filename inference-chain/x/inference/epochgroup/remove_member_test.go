package epochgroup

import (
	"context"
	"errors"
	"testing"
	"time"

	storetypes "cosmossdk.io/store/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/x/group"
	groupkeeper "github.com/cosmos/cosmos-sdk/x/group/keeper"
	groupmodule "github.com/cosmos/cosmos-sdk/x/group/module"
	grouptestutil "github.com/cosmos/cosmos-sdk/x/group/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/productscience/inference/x/inference/types"
)

type anyPrefixAddressCodec struct{}

func (anyPrefixAddressCodec) StringToBytes(s string) ([]byte, error) {
	_, bz, err := bech32.DecodeAndConvert(s)
	return bz, err
}

func (anyPrefixAddressCodec) BytesToString(bz []byte) (string, error) {
	return sdk.AccAddress(bz).String(), nil
}

func testAddress(_ *testing.T, b byte) string {
	addr := make(sdk.AccAddress, 20)
	addr[0] = b
	return addr.String()
}

type removeMemberFixture struct {
	ctx       sdk.Context
	gk        groupkeeper.Keeper
	authority string
}

func newRemoveMemberFixture(t *testing.T) removeMemberFixture {
	key := storetypes.NewKVStoreKey(group.StoreKey)
	ctx := sdktestutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("t_group")).Ctx.WithBlockTime(time.Unix(1_700_000_000, 0))
	ak := grouptestutil.NewMockAccountKeeper(gomock.NewController(t))
	ak.EXPECT().AddressCodec().Return(anyPrefixAddressCodec{}).AnyTimes()
	gk := groupkeeper.NewKeeper(key, moduletestutil.MakeTestEncodingConfig(groupmodule.AppModuleBasic{}).Codec,
		baseapp.NewMsgServiceRouter(), ak, group.DefaultConfig())
	return removeMemberFixture{ctx: ctx, gk: gk, authority: testAddress(t, 0xAA)}
}

func (f removeMemberFixture) createGroup(t *testing.T, members ...string) uint64 {
	reqs := make([]group.MemberRequest, len(members))
	for i, m := range members {
		reqs[i] = group.MemberRequest{Address: m, Weight: "10"}
	}
	res, err := f.gk.CreateGroup(f.ctx, &group.MsgCreateGroup{Admin: f.authority, Members: reqs})
	require.NoError(t, err)
	return res.GroupId
}

func (f removeMemberFixture) epochGroup(groupID uint64) *EpochGroup {
	return &EpochGroup{
		GroupKeeper: f.gk,
		Authority:   f.authority,
		Logger:      &mockLogger{},
		GroupData:   &types.EpochGroupData{EpochGroupId: groupID},
	}
}

func (f removeMemberFixture) state(t *testing.T, groupID uint64) (int, string, string) {
	members, err := f.gk.GroupMembers(f.ctx, &group.QueryGroupMembersRequest{GroupId: groupID})
	require.NoError(t, err)
	info, err := f.gk.GroupInfo(f.ctx, &group.QueryGroupInfoRequest{GroupId: groupID})
	require.NoError(t, err)
	return len(members.Members), info.Info.TotalWeight, info.Info.Metadata
}

func TestRemoveMember_KeepsLastMember(t *testing.T) {
	f := newRemoveMemberFixture(t)
	h1, h2 := testAddress(t, 1), testAddress(t, 2)
	id := f.createGroup(t, h1, h2)
	eg := f.epochGroup(id)

	require.NoError(t, eg.RemoveMember(f.ctx, &types.Participant{Address: h1}))
	rows, total, metadata := f.state(t, id)
	require.Equal(t, 1, rows)
	require.Equal(t, "10", total)
	require.Equal(t, "changed", metadata)

	require.NoError(t, eg.RemoveMember(f.ctx, &types.Participant{Address: h2}))
	rows, total, _ = f.state(t, id)
	require.Equal(t, 1, rows)
	require.Equal(t, "10", total)
}

func TestRemoveMember_SoleMemberLeavesGroupUnchanged(t *testing.T) {
	f := newRemoveMemberFixture(t)
	h1 := testAddress(t, 1)
	id := f.createGroup(t, h1)

	require.NoError(t, f.epochGroup(id).RemoveMember(f.ctx, &types.Participant{Address: h1}))
	rows, total, metadata := f.state(t, id)
	require.Equal(t, 1, rows)
	require.Equal(t, "10", total)
	require.Equal(t, "", metadata)
}

func TestRemoveMember_SubGroupRemovesLastMember(t *testing.T) {
	f := newRemoveMemberFixture(t)
	h1, h2 := testAddress(t, 1), testAddress(t, 2)
	id := f.createGroup(t, h1, h2)
	eg := f.epochGroup(id)
	eg.GroupData.ModelId = "model-a"

	require.NoError(t, eg.RemoveMember(f.ctx, &types.Participant{Address: h1}))
	require.NoError(t, eg.RemoveMember(f.ctx, &types.Participant{Address: h2}))
	rows, total, metadata := f.state(t, id)
	require.Equal(t, 0, rows)
	require.Equal(t, "0", total)
	require.Equal(t, "", metadata)
}

func TestRemoveMember_RejectsForeignAdmin(t *testing.T) {
	f := newRemoveMemberFixture(t)
	h1, h2 := testAddress(t, 1), testAddress(t, 2)
	id := f.createGroup(t, h1, h2)
	eg := f.epochGroup(id)
	eg.Authority = testAddress(t, 0xBB)

	require.Error(t, eg.RemoveMember(f.ctx, &types.Participant{Address: h1}))
	rows, total, _ := f.state(t, id)
	require.Equal(t, 2, rows)
	require.Equal(t, "20", total)
}

type failingMetadataKeeper struct {
	groupkeeper.Keeper
}

func (failingMetadataKeeper) UpdateGroupMetadata(context.Context, *group.MsgUpdateGroupMetadata) (*group.MsgUpdateGroupMetadataResponse, error) {
	return nil, errors.New("metadata update failed")
}

func TestRemoveMember_RollsBackLeaveWhenMarkChangedFails(t *testing.T) {
	f := newRemoveMemberFixture(t)
	h1, h2 := testAddress(t, 1), testAddress(t, 2)
	id := f.createGroup(t, h1, h2)
	eg := f.epochGroup(id)
	eg.GroupKeeper = failingMetadataKeeper{f.gk}

	require.Error(t, eg.RemoveMember(f.ctx, &types.Participant{Address: h1}))
	rows, total, _ := f.state(t, id)
	require.Equal(t, 2, rows)
	require.Equal(t, "20", total)
}

func TestRemoveMember_AlreadyLeftIsNoOp(t *testing.T) {
	f := newRemoveMemberFixture(t)
	h1, h2, h3 := testAddress(t, 1), testAddress(t, 2), testAddress(t, 3)
	id := f.createGroup(t, h1, h2, h3)
	_, err := f.gk.LeaveGroup(f.ctx, &group.MsgLeaveGroup{Address: h1, GroupId: id})
	require.NoError(t, err)
	before, err := f.gk.GroupInfo(f.ctx, &group.QueryGroupInfoRequest{GroupId: id})
	require.NoError(t, err)

	require.NoError(t, f.epochGroup(id).RemoveMember(f.ctx, &types.Participant{Address: h1}))
	after, err := f.gk.GroupInfo(f.ctx, &group.QueryGroupInfoRequest{GroupId: id})
	require.NoError(t, err)
	require.Equal(t, before.Info, after.Info)
	rows, total, _ := f.state(t, id)
	require.Equal(t, 2, rows)
	require.Equal(t, "20", total)
}

func TestRemoveMember_AbsentFromSingleMemberRootIsNoOp(t *testing.T) {
	f := newRemoveMemberFixture(t)
	h1, h2 := testAddress(t, 1), testAddress(t, 2)
	id := f.createGroup(t, h1)

	require.NoError(t, f.epochGroup(id).RemoveMember(f.ctx, &types.Participant{Address: h2}))
	rows, total, metadata := f.state(t, id)
	require.Equal(t, 1, rows)
	require.Equal(t, "10", total)
	require.Equal(t, "", metadata)
}

func TestRemoveMember_MissingGroupReturnsError(t *testing.T) {
	f := newRemoveMemberFixture(t)
	err := f.epochGroup(42).RemoveMember(f.ctx, &types.Participant{Address: testAddress(t, 1)})
	require.Error(t, err)
}
