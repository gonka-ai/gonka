package app

import (
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// The ante step charges a msg_bytes rule for a message in the transaction
// and for the same message inside authz MsgExec, at any depth the fee
// classification unwraps.
func TestFeeGroupRepeatedLenDecorator_ChargesMsgBytes(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	// The test keeper's codec does not know the vesting messages yet.
	withRegistry, ok := k.Codec().(interface {
		InterfaceRegistry() codectypes.InterfaceRegistry
	})
	require.True(t, ok)
	vestingtypes.RegisterInterfaces(withRegistry.InterfaceRegistry())
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = inferencetypes.GenesisFeeParams()
	require.NoError(t, k.SetParams(ctx, params))

	create := &vestingtypes.MsgCreatePeriodicVestingAccount{
		FromAddress: sdk.AccAddress("from________________").String(),
		ToAddress:   sdk.AccAddress("to__________________").String(),
		StartTime:   1,
		VestingPeriods: []vestingtypes.Period{
			{Length: 1, Amount: sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1))},
			{Length: 1, Amount: sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1))},
		},
	}
	want := storetypes.Gas(proto.Size(create)) * inferencetypes.VestingGasPerMsgByte
	send := &banktypes.MsgSend{FromAddress: create.FromAddress, ToAddress: create.ToAddress}

	decorator := FeeGroupRepeatedLenDecorator{InferenceKeeper: &k}
	charge := func(msgs ...sdk.Msg) storetypes.Gas {
		rec := newExtraGasRecorder()
		_, err := decorator.AnteHandle(ctx.WithGasMeter(rec), testFeeTx{msgs: msgs}, false,
			func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) { return ctx, nil })
		require.NoError(t, err)
		return rec.extra
	}

	require.Equal(t, want, charge(create))
	require.Equal(t, want, charge(wrapExec(t, "grantee", create)), "inside MsgExec")
	require.Equal(t, want, charge(wrapExec(t, "grantee", wrapExec(t, "grantee", create))), "inside nested MsgExec")
	require.Equal(t, 2*want, charge(create, wrapExec(t, "grantee", create)), "every occurrence is charged")
	require.Zero(t, charge(send), "a message without the rule is not charged")
}
