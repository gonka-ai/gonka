package types

import (
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/productscience/inference/testutil/sample"
	"github.com/stretchr/testify/require"
)

func TestMsgRegisterModel_ValidateBasic(t *testing.T) {
	tests := []struct {
		name string
		msg  MsgRegisterModel
		err  error
	}{
		{
			name: "invalid address",
			msg: MsgRegisterModel{
				Authority:           "invalid_address",
				ProposedBy:          "invalid_address",
				Id:                  "model-1",
				ValidationThreshold: &Decimal{Value: 85, Exponent: -2},
			},
			err: sdkerrors.ErrInvalidAddress,
		}, {
			name: "invalid validation threshold exponent",
			msg: MsgRegisterModel{
				Authority:           sample.AccAddress(),
				ProposedBy:          sample.AccAddress(),
				Id:                  "model-1",
				ValidationThreshold: &Decimal{Value: 85, Exponent: 19},
			},
			err: ErrInvalidDecimalExponent,
		}, {
			name: "valid address",
			msg: MsgRegisterModel{
				Authority:           sample.AccAddress(),
				ProposedBy:          sample.AccAddress(),
				Id:                  "model-1",
				ValidationThreshold: &Decimal{Value: 85, Exponent: -2},
			},
		}, {
			name: "valid tape thresholds",
			msg: MsgRegisterModel{
				Authority:       sample.AccAddress(),
				ProposedBy:      sample.AccAddress(),
				TapeFlipRate:    &Decimal{Value: 8, Exponent: -2},
				TapeEndGapLimit: &Decimal{Value: 10, Exponent: 0},
			},
		}, {
			name: "negative tape flip rate",
			msg: MsgRegisterModel{
				Authority:    sample.AccAddress(),
				ProposedBy:   sample.AccAddress(),
				TapeFlipRate: &Decimal{Value: -8, Exponent: -2},
			},
			err: sdkerrors.ErrInvalidRequest,
		}, {
			name: "tape flip rate of one or more",
			msg: MsgRegisterModel{
				Authority:    sample.AccAddress(),
				ProposedBy:   sample.AccAddress(),
				TapeFlipRate: &Decimal{Value: 15, Exponent: -1},
			},
			err: sdkerrors.ErrInvalidRequest,
		}, {
			name: "negative tape end gap limit",
			msg: MsgRegisterModel{
				Authority:       sample.AccAddress(),
				ProposedBy:      sample.AccAddress(),
				TapeEndGapLimit: &Decimal{Value: -10, Exponent: 0},
			},
			err: sdkerrors.ErrInvalidRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.msg.ValidateBasic()
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestMsgRegisterModel_ValidateBasicUsageAllowance(t *testing.T) {
	msg := MsgRegisterModel{
		Authority:  sample.AccAddress(),
		ProposedBy: sample.AccAddress(),
		Id:         "model",
	}
	t.Run("accepts_omitted_allowance", func(t *testing.T) {
		require.NoError(t, msg.ValidateBasic())
	})
	t.Run("accepts_positive_service_tokens", func(t *testing.T) {
		msg.UsageAllowance = &UsageAllowance{ServiceTokens: 1}
		require.NoError(t, msg.ValidateBasic())
	})
	t.Run("rejects_zero_service_tokens", func(t *testing.T) {
		msg.UsageAllowance = &UsageAllowance{PromptTemplate: 64}
		require.ErrorIs(t, msg.ValidateBasic(), sdkerrors.ErrInvalidRequest)
	})
}
