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
