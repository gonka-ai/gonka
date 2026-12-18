package app

import (
	"strings"

	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmvmtypes "github.com/CosmWasm/wasmvm/v3/types"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authz "github.com/cosmos/cosmos-sdk/x/authz"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// contractMessageFilter keeps contracts from sending network-duty messages,
// and messages whose type governance has blocked.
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
//
// Fee rules also run in ante, so they do not price a message a contract
// sends. The filter therefore also refuses a message whose type URL starts
// with a prefix in tx_admission_params.contract_blocked_msg_prefixes. That
// list is a governance param, unlike the network-duty set.
type contractMessageFilter struct {
	next   wasmkeeper.Messenger
	cdc    codec.Codec
	params TxAdmissionParamsKeeper
}

// NewContractMessageFilter returns the decorator for
// wasmkeeper.WithMessageHandlerDecorator. params may be nil, which leaves
// only the network-duty check.
func NewContractMessageFilter(cdc codec.Codec, params TxAdmissionParamsKeeper) func(wasmkeeper.Messenger) wasmkeeper.Messenger {
	return func(next wasmkeeper.Messenger) wasmkeeper.Messenger {
		return contractMessageFilter{next: next, cdc: cdc, params: params}
	}
}

func (f contractMessageFilter) DispatchMsg(
	ctx sdk.Context,
	contractAddr sdk.AccAddress,
	contractIBCPortID string,
	msg wasmvmtypes.CosmosMsg,
) ([]sdk.Event, [][]byte, [][]*codectypes.Any, error) {
	// A chain message reaches a contract's output only as Any. wasmvm decodes
	// the older "stargate" spelling into the same field.
	if msg.Any != nil {
		blocked, err := f.blockedPrefixes(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := f.rejectBlocked(msg.Any.TypeURL, msg.Any.Value, 0, blocked); err != nil {
			return nil, nil, nil, err
		}
	}
	return f.next.DispatchMsg(ctx, contractAddr, contractIBCPortID, msg)
}

// blockedPrefixes reads the governed prefix list. The read is not metered, so
// the gas of a contract message that passes is the same as without it.
func (f contractMessageFilter) blockedPrefixes(ctx sdk.Context) ([]string, error) {
	if f.params == nil {
		return nil, nil
	}
	params, err := f.params.GetParams(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()))
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	return params.TxAdmissionParams.BlockedContractMsgPrefixes(), nil
}

// rejectBlocked fails for a network-duty message, for a message whose
// type URL starts with a blocked prefix, and for an authz MsgExec that
// carries either at any depth up to maxFeeExecDepth. A MsgExec that cannot
// be decoded, or is nested deeper than that, is rejected too.
func (f contractMessageFilter) rejectBlocked(typeURL string, value []byte, depth int, blocked []string) error {
	if f.isNetworkDuty(typeURL) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "a contract cannot send network-duty message %s", typeURL)
	}
	for _, prefix := range blocked {
		if strings.HasPrefix(typeURL, prefix) {
			return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "a contract cannot send message %s", typeURL)
		}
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
		if err := f.rejectBlocked(inner.TypeUrl, inner.Value, depth+1, blocked); err != nil {
			return err
		}
	}
	return nil
}

// isNetworkDuty resolves typeURL to its registered message type and asks
// IsNetworkDuty. A type the chain does not know is not a duty; wasmd rejects
// it when it decodes the message.
func (f contractMessageFilter) isNetworkDuty(typeURL string) bool {
	resolved, err := f.cdc.InterfaceRegistry().Resolve(typeURL)
	if err != nil {
		return false
	}
	msg, ok := resolved.(sdk.Msg)
	return ok && inferencetypes.IsNetworkDuty(msg)
}
