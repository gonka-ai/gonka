package keeper_test

import (
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func periodicVestingMsg(periods int) *vestingtypes.MsgCreatePeriodicVestingAccount {
	msg := &vestingtypes.MsgCreatePeriodicVestingAccount{
		FromAddress: sdk.AccAddress("from________________").String(),
		ToAddress:   sdk.AccAddress("to__________________").String(),
		StartTime:   1,
	}
	for i := 0; i < periods; i++ {
		msg.VestingPeriods = append(msg.VestingPeriods, vestingtypes.Period{
			Length: 1,
			Amount: sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 1)),
		})
	}
	return msg
}

// A msg_bytes rule charges its rate for every byte of the encoded message,
// so a longer message of the same type costs more.
func TestChargeMessageRuleGas_MsgBytes(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.GenesisFeeParams()
	require.NoError(t, k.SetParams(ctx, params))

	charge := func(msg sdk.Msg) storetypes.Gas {
		rec := newExtraGasRecorder()
		require.NoError(t, k.ChargeMessageRuleGas(ctx.WithGasMeter(rec), msg))
		return rec.extra
	}

	short, long := periodicVestingMsg(1), periodicVestingMsg(50)
	require.Greater(t, proto.Size(long), proto.Size(short))
	require.Equal(t, storetypes.Gas(proto.Size(short))*types.VestingGasPerMsgByte, charge(short))
	require.Equal(t, storetypes.Gas(proto.Size(long))*types.VestingGasPerMsgByte, charge(long))

	// The size is the encoded message, whatever fills it.
	bz, err := proto.Marshal(long)
	require.NoError(t, err)
	require.Equal(t, storetypes.Gas(len(bz))*types.VestingGasPerMsgByte, charge(long))

	// The other two vesting-create messages carry the rule too.
	continuous := &vestingtypes.MsgCreateVestingAccount{
		FromAddress: short.FromAddress,
		ToAddress:   short.ToAddress,
		Amount:      sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 1)),
		EndTime:     10,
	}
	require.Equal(t, storetypes.Gas(proto.Size(continuous))*types.VestingGasPerMsgByte, charge(continuous))
	locked := &vestingtypes.MsgCreatePermanentLockedAccount{
		FromAddress: short.FromAddress,
		ToAddress:   short.ToAddress,
		Amount:      sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 1)),
	}
	require.Equal(t, storetypes.Gas(proto.Size(locked))*types.VestingGasPerMsgByte, charge(locked))

	// A message with no rule is not charged.
	require.Zero(t, charge(&banktypes.MsgSend{FromAddress: short.FromAddress, ToAddress: short.ToAddress}))
}

// The ante step reads the params once per message, as it did before
// msg_bytes existed, so the gas of a message without that rule is unchanged.
func TestChargeMessageRuleGas_OneParamsRead(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.GenesisFeeParams()
	require.NoError(t, k.SetParams(ctx, params))
	send := &banktypes.MsgSend{
		FromAddress: sdk.AccAddress("from________________").String(),
		ToAddress:   sdk.AccAddress("to__________________").String(),
	}

	oneRead := storetypes.NewGasMeter(1_000_000_000)
	require.NoError(t, k.ChargeExtraGas(ctx.WithGasMeter(oneRead), nil, send, 0, false))
	require.NotZero(t, oneRead.GasConsumed(), "the params read is metered")

	anteStep := storetypes.NewGasMeter(1_000_000_000)
	require.NoError(t, k.ChargeMessageRuleGas(ctx.WithGasMeter(anteStep), send))
	require.Equal(t, oneRead.GasConsumed(), anteStep.GasConsumed())
}

// A zero rate charges nothing, and the rule is found when it is not the
// first rule of its message type.
func TestChargeMessageRuleGas_MsgBytesRatePosition(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	periodic := sdk.MsgTypeURL(&vestingtypes.MsgCreatePeriodicVestingAccount{})
	msg := periodicVestingMsg(3)

	setRules := func(rules ...*types.MsgGasRule) {
		fp := types.DefaultFeeParams()
		fp.Groups = append(fp.Groups, &types.FeeGroup{Name: types.FeeGroupVesting, MinGasPrice: 1, Msgs: rules})
		require.NoError(t, fp.Validate())
		params.FeeParams = fp
		require.NoError(t, k.SetParams(ctx, params))
	}
	charge := func() storetypes.Gas {
		rec := newExtraGasRecorder()
		require.NoError(t, k.ChargeMessageRuleGas(ctx.WithGasMeter(rec), msg))
		return rec.extra
	}
	byBytes := func(rate uint64) *types.MsgGasRule {
		return &types.MsgGasRule{
			TypeUrl: periodic,
			Func:    &types.MsgGasRule_MsgBytes{MsgBytes: &types.MsgBytesParams{GasPerUnit: rate}},
		}
	}

	setRules(byBytes(0))
	require.Zero(t, charge())

	// repeated_len first, msg_bytes second: both are charged.
	setRules(
		&types.MsgGasRule{
			TypeUrl: periodic,
			Func: &types.MsgGasRule_RepeatedLen{
				RepeatedLen: &types.RepeatedLenParams{GasPerUnit: 7, Field: "vesting_periods"},
			},
		},
		byBytes(5),
	)
	require.Equal(t, storetypes.Gas(3*7+proto.Size(msg)*5), charge())
}
