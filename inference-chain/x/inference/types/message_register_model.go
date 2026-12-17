package types

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

var _ sdk.Msg = &MsgRegisterModel{}

func NewMsgRegisterModel(authority string, proposedBy string, id string, unitsOfComputePerToken uint64) *MsgRegisterModel {
	return &MsgRegisterModel{
		Authority:              authority,
		ProposedBy:             proposedBy,
		Id:                     id,
		UnitsOfComputePerToken: unitsOfComputePerToken,
	}
}

func (msg *MsgRegisterModel) ValidateBasic() error {
	_, err := sdk.AccAddressFromBech32(msg.Authority)
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "invalid authrority address (%s)", err)
	}
	_, err = sdk.AccAddressFromBech32(msg.ProposedBy)
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "invalid proposedBy address (%s)", err)
	}
	for _, d := range []*Decimal{msg.ValidationThreshold, msg.TapeFlipRate, msg.TapeEndGapLimit} {
		if err := d.Validate(); err != nil {
			return err
		}
	}
	// The bounds devshard holds an operator's settings to.
	if d := msg.TapeFlipRate; d != nil && (d.Value < 0 || d.ToFloat() >= 1) {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "tape_flip_rate must be in [0, 1)")
	}
	if d := msg.TapeEndGapLimit; d != nil && d.Value < 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "tape_end_gap_limit must not be negative")
	}
	return msg.UsageAllowance.Validate()
}
