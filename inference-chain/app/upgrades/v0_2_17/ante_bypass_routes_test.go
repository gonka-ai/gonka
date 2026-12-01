package v0_2_17

import (
	"context"
	"testing"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/group"
	icahosttypes "github.com/cosmos/ibc-go/v8/modules/apps/27-interchain-accounts/host/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v8/modules/core/04-channel/types"
	"github.com/stretchr/testify/require"

	blstypes "github.com/productscience/inference/x/bls/types"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

type fakeDisableList map[string]struct{}

func (l fakeDisableList) Set(_ context.Context, typeURL string) error {
	l[typeURL] = struct{}{}
	return nil
}

type fakeICAHost struct{ params icahosttypes.Params }

func (h *fakeICAHost) GetParams(sdk.Context) icahosttypes.Params { return h.params }

func (h *fakeICAHost) SetParams(_ sdk.Context, params icahosttypes.Params) { h.params = params }

func TestDisableGroupProposals_ListsOnlyProposalMessages(t *testing.T) {
	disabled := fakeDisableList{}
	require.NoError(t, DisableGroupProposals(context.Background(), disabled))
	require.NoError(t, DisableGroupProposals(context.Background(), disabled))

	require.Equal(t, fakeDisableList{
		"/cosmos.group.v1.MsgSubmitProposal": {},
		"/cosmos.group.v1.MsgVote":           {},
		"/cosmos.group.v1.MsgExec":           {},
	}, disabled)

	// The messages epoch groups are built from stay enabled.
	for _, msg := range []sdk.Msg{
		&group.MsgCreateGroupWithPolicy{},
		&group.MsgUpdateGroupMembers{},
		&group.MsgUpdateGroupMetadata{},
	} {
		require.NotContains(t, disabled, sdk.MsgTypeURL(msg))
	}
}

func TestRestrictICAHostMessages_ReplacesWildcard(t *testing.T) {
	for _, hostEnabled := range []bool{true, false} {
		host := &fakeICAHost{params: icahosttypes.NewParams(hostEnabled, []string{"*"})}
		require.NoError(t, RestrictICAHostMessages(sdk.Context{}, host))
		require.NoError(t, RestrictICAHostMessages(sdk.Context{}, host))
		require.Equal(t, hostEnabled, host.params.HostEnabled)
		require.Equal(t, ICAHostAllowMessages, host.params.AllowMessages)
	}

	allow := (&fakeICAHost{params: icahosttypes.NewParams(true, ICAHostAllowMessages)}).params.AllowMessages
	for _, msg := range []sdk.Msg{
		&banktypes.MsgSend{},
		&ibctransfertypes.MsgTransfer{},
		&wasmtypes.MsgExecuteContract{},
	} {
		require.True(t, icahosttypes.ContainsMsgType(allow, msg), sdk.MsgTypeURL(msg))
	}
	// Seen on mainnet through an interchain account, or able to hide one.
	for _, msg := range []sdk.Msg{
		&types.MsgPoCV2StoreCommit{},
		&types.MsgSubmitNewParticipant{},
		&types.MsgClaimRewards{},
		&blstypes.MsgSubmitDealerPart{},
		&authztypes.MsgExec{},
		&group.MsgSubmitProposal{},
		&wasmtypes.MsgStoreCode{},
		&wasmtypes.MsgInstantiateContract{},
		&wasmtypes.MsgMigrateContract{},
		&channeltypes.MsgRecvPacket{},
	} {
		require.False(t, icahosttypes.ContainsMsgType(allow, msg), sdk.MsgTypeURL(msg))
	}
}

func TestCreateUpgradeHandler_PanicsWithoutRouteKeepers(t *testing.T) {
	require.Panics(t, func() { CreateUpgradeHandler(nil, nil, keeper.Keeper{}, nil, &fakeICAHost{}) })
	require.Panics(t, func() { CreateUpgradeHandler(nil, nil, keeper.Keeper{}, fakeDisableList{}, nil) })
}
