package v0_2_17

import (
	"context"
	"fmt"
	"slices"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/group"
	icahosttypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/host/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
)

// Fees, group gas ceilings and the duty attempt caps are ante checks. Ante
// runs on a transaction's own messages. An x/group proposal and an
// interchain account both run messages that ante never saw, so they skip
// those checks. This upgrade closes the first route and narrows the second.

// GroupProposalMsgTypes are the x/group messages that can run a proposal's
// messages. They go on the circuit breaker's disable list, which the message
// router checks on every route. Epoch groups are not affected: the inference
// module creates and updates its groups through direct keeper calls and
// never submits, votes on or executes a proposal. Governance can remove a
// type from the list again.
var GroupProposalMsgTypes = []string{
	sdk.MsgTypeURL(&group.MsgSubmitProposal{}),
	sdk.MsgTypeURL(&group.MsgVote{}),
	sdk.MsgTypeURL(&group.MsgExec{}),
}

// ICAHostAllowMessages replaces the "*" allow list of the interchain account
// host. The host compares the type of each message in a packet with this
// list and does not look inside a message. The list therefore has no wrapper
// (authz MsgExec, x/group) and no inference or BLS message. A contract call
// stays allowed: the packet pays the ibc price, which equals the wasm price,
// under the ibc gas ceiling.
var ICAHostAllowMessages = []string{
	sdk.MsgTypeURL(&banktypes.MsgSend{}),
	sdk.MsgTypeURL(&ibctransfertypes.MsgTransfer{}),
	sdk.MsgTypeURL(&wasmtypes.MsgExecuteContract{}),
}

// MsgDisableList is the circuit breaker's set of message types the router
// refuses to run.
type MsgDisableList interface {
	Set(ctx context.Context, typeURL string) error
}

// ICAHostKeeper reads and writes the interchain account host params.
type ICAHostKeeper interface {
	GetParams(ctx sdk.Context) icahosttypes.Params
	SetParams(ctx sdk.Context, params icahosttypes.Params)
}

// DisableGroupProposals puts GroupProposalMsgTypes on the disable list.
func DisableGroupProposals(ctx context.Context, disabled MsgDisableList) error {
	for _, typeURL := range GroupProposalMsgTypes {
		if err := disabled.Set(ctx, typeURL); err != nil {
			return fmt.Errorf("disable %s: %w", typeURL, err)
		}
	}
	return nil
}

// RestrictICAHostMessages writes ICAHostAllowMessages. host_enabled is kept.
func RestrictICAHostMessages(ctx context.Context, host ICAHostKeeper) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	params := icahosttypes.NewParams(host.GetParams(sdkCtx).HostEnabled, slices.Clone(ICAHostAllowMessages))
	if err := params.Validate(); err != nil {
		return err
	}
	host.SetParams(sdkCtx, params)
	return nil
}
