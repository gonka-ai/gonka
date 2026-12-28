package app

import (
	"strings"

	errorsmod "cosmossdk.io/errors"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmvmtypes "github.com/CosmWasm/wasmvm/v3/types"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authz "github.com/cosmos/cosmos-sdk/x/authz"
	"google.golang.org/protobuf/encoding/protowire"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// contractMessageFilter keeps contracts from sending network-duty and blocked
// messages. See proposals/transaction-fees/contract-message-filter.md.
type contractMessageFilter struct {
	next   wasmkeeper.Messenger
	cdc    codec.Codec
	params TxAdmissionParamsKeeper
}

// NewContractMessageFilter returns the wasmd decorator; nil params leave only the duty check.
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
	// Duty and prefix checks run on Any. Typed CosmWasm variants skip them; see proposals/transaction-fees/contract-message-filter.md.
	if msg.Any != nil {
		blocked, err := f.blockedPrefixes(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		remaining := codectypes.MaxUnpackAnySubCalls - outerExecSubCalls
		if err := f.rejectBlocked(msg.Any.TypeURL, msg.Any.Value, 0, blocked, &remaining); err != nil {
			return nil, nil, nil, err
		}
	}
	return f.next.DispatchMsg(ctx, contractAddr, contractIBCPortID, msg)
}

// blockedPrefixes reads the governed prefix list without metering gas.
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

// rejectBlocked fails for a duty or blocked message, also inside nested MsgExec.
func (f contractMessageFilter) rejectBlocked(typeURL string, value []byte, depth int, blocked []string, remaining *int) error {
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
	count, err := checkExecSize(value, *remaining)
	if err != nil {
		return err
	}
	*remaining -= count
	var exec authz.MsgExec
	if err := exec.Unmarshal(value); err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "cannot decode MsgExec sent by a contract: %v", err)
	}
	for _, inner := range exec.Msgs {
		if inner == nil {
			continue
		}
		if err := f.rejectBlocked(inner.TypeUrl, inner.Value, depth+1, blocked, remaining); err != nil {
			return err
		}
	}
	return nil
}

// MsgExec.msgs in cosmos/authz/v1beta1/tx.proto.
const execMsgsFieldNumber = 2

// outerExecSubCalls is the outer MsgExec's share of the tree's sub-call budget.
const outerExecSubCalls = 1

// checkExecSize bounds a MsgExec before Unmarshal and returns its message count.
func checkExecSize(value []byte, remaining int) (int, error) {
	if len(value) > wasmkeeper.MaxAnyMsgValueSize {
		return 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "MsgExec sent by a contract is %d bytes, more than %d", len(value), wasmkeeper.MaxAnyMsgValueSize)
	}
	count, err := countExecMsgs(value)
	if err != nil {
		return 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "cannot decode MsgExec sent by a contract: %v", err)
	}
	if count > remaining {
		return 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "MsgExec sent by a contract carries %d messages, more than the %d left of the %d sub-calls for one contract message", count, remaining, codectypes.MaxUnpackAnySubCalls)
	}
	return count, nil
}

func countExecMsgs(value []byte) (int, error) {
	count := 0
	for len(value) > 0 {
		num, typ, n := protowire.ConsumeTag(value)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		value = value[n:]
		n = protowire.ConsumeFieldValue(num, typ, value)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		value = value[n:]
		if num == execMsgsFieldNumber {
			count++
		}
	}
	return count, nil
}

// isNetworkDuty reports whether typeURL is a network duty; an unknown type is not.
func (f contractMessageFilter) isNetworkDuty(typeURL string) bool {
	resolved, err := f.cdc.InterfaceRegistry().Resolve(typeURL)
	if err != nil {
		return false
	}
	msg, ok := resolved.(sdk.Msg)
	return ok && inferencetypes.IsNetworkDuty(msg)
}
