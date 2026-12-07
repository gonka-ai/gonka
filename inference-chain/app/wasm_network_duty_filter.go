package app

import (
	errorsmod "cosmossdk.io/errors"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmvmtypes "github.com/CosmWasm/wasmvm/v2/types"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authz "github.com/cosmos/cosmos-sdk/x/authz"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// networkDutyMessageFilter keeps contracts from sending network-duty messages.
//
// The ante handler runs on the messages of a transaction. A message a contract
// sends is created while the contract runs and goes straight to its handler,
// so the ante checks on a network duty are skipped for it: the PoC period
// checks, the MsgExec grant check, and the per-epoch cap on
// MsgSubmitDealerPart. A participant could grant a contract authz for a duty
// message and have the contract replay it without those checks.
//
// The blocked set is inferencetypes.IsNetworkDuty, the same list that exempts
// a message from fees. There is no second list: a message is a network duty or
// it is not. A contract therefore cannot claim a host's rewards either.
type networkDutyMessageFilter struct {
	next wasmkeeper.Messenger
	cdc  codec.Codec
}

// NewNetworkDutyMessageFilter returns the decorator for
// wasmkeeper.WithMessageHandlerDecorator.
func NewNetworkDutyMessageFilter(cdc codec.Codec) func(wasmkeeper.Messenger) wasmkeeper.Messenger {
	return func(next wasmkeeper.Messenger) wasmkeeper.Messenger {
		return networkDutyMessageFilter{next: next, cdc: cdc}
	}
}

func (f networkDutyMessageFilter) DispatchMsg(
	ctx sdk.Context,
	contractAddr sdk.AccAddress,
	contractIBCPortID string,
	msg wasmvmtypes.CosmosMsg,
) ([]sdk.Event, [][]byte, [][]*codectypes.Any, error) {
	// A chain message reaches a contract's output only as Any. wasmvm decodes
	// the older "stargate" spelling into the same field.
	if msg.Any != nil {
		if err := f.rejectNetworkDuty(msg.Any.TypeURL, msg.Any.Value, 0); err != nil {
			return nil, nil, nil, err
		}
	}
	return f.next.DispatchMsg(ctx, contractAddr, contractIBCPortID, msg)
}

// rejectNetworkDuty fails for a network-duty message and for an authz MsgExec
// that carries one at any depth up to maxFeeExecDepth. A MsgExec that cannot
// be decoded, or is nested deeper than that, is rejected too.
func (f networkDutyMessageFilter) rejectNetworkDuty(typeURL string, value []byte, depth int) error {
	if f.isNetworkDuty(typeURL) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "a contract cannot send network-duty message %s", typeURL)
	}
	if typeURL != sdk.MsgTypeURL(&authz.MsgExec{}) {
		return nil
	}
	if depth >= maxFeeExecDepth {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "MsgExec sent by a contract is nested deeper than %d", maxFeeExecDepth)
	}
	var exec authz.MsgExec
	if err := exec.Unmarshal(value); err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "cannot decode MsgExec sent by a contract: %v", err)
	}
	for _, inner := range exec.Msgs {
		if inner == nil {
			continue
		}
		if err := f.rejectNetworkDuty(inner.TypeUrl, inner.Value, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// isNetworkDuty resolves typeURL to its registered message type and asks
// IsNetworkDuty. A type the chain does not know is not a duty; wasmd rejects
// it when it decodes the message.
func (f networkDutyMessageFilter) isNetworkDuty(typeURL string) bool {
	resolved, err := f.cdc.InterfaceRegistry().Resolve(typeURL)
	if err != nil {
		return false
	}
	msg, ok := resolved.(sdk.Msg)
	return ok && inferencetypes.IsNetworkDuty(msg)
}
