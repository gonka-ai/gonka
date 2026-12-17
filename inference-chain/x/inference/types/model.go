package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// Validate accepts an unset allowance. Every turn ends in a stop token, so an allowance without
// service tokens would accuse an honest empty answer.
func (a *UsageAllowance) Validate() error {
	if a != nil && a.ServiceTokens == 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "usage_allowance.service_tokens must cover at least the stop token")
	}
	return nil
}
