package types

import sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

var ErrAutomaticRewards = sdkerrors.ErrNotSupported.Wrap("rewards are distributed automatically")

func (*MsgClaimRewards) ValidateBasic() error { return ErrAutomaticRewards }
