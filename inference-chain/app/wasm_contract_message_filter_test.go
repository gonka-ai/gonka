package app

import (
	"context"
	"errors"
	"testing"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmvmtypes "github.com/CosmWasm/wasmvm/v3/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	authz "github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	blstypes "github.com/productscience/inference/x/bls/types"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// recordingMessenger is the handler behind the filter. It records whether a
// message got through.
type recordingMessenger struct {
	dispatched int
}

func (m *recordingMessenger) DispatchMsg(sdk.Context, sdk.AccAddress, string, wasmvmtypes.CosmosMsg) ([]sdk.Event, [][]byte, [][]*codectypes.Any, error) {
	m.dispatched++
	return nil, nil, nil, nil
}

func anyCosmosMsg(t *testing.T, msg proto.Message) wasmvmtypes.CosmosMsg {
	t.Helper()
	value, err := proto.Marshal(msg)
	require.NoError(t, err)
	return wasmvmtypes.CosmosMsg{Any: &wasmvmtypes.AnyMsg{TypeURL: "/" + proto.MessageName(msg), Value: value}}
}

// dispatchThroughDutyFilter runs the filter without params, which leaves only
// its network-duty check.
func dispatchThroughDutyFilter(t *testing.T, msg wasmvmtypes.CosmosMsg) (dispatched bool, err error) {
	t.Helper()
	return dispatchThroughFilter(t, nil, msg)
}

func dispatchThroughFilter(t *testing.T, params TxAdmissionParamsKeeper, msg wasmvmtypes.CosmosMsg) (dispatched bool, err error) {
	t.Helper()
	next := &recordingMessenger{}
	filter := NewContractMessageFilter(testMsgCodec(t), params)(next)
	_, _, _, err = filter.DispatchMsg(sdk.Context{}, sdk.AccAddress("contract____________"), "", msg)
	return next.dispatched == 1, err
}

// fixedParams is the inference params the filter reads.
type fixedParams struct {
	params inferencetypes.Params
	err    error
}

func (p fixedParams) GetParams(context.Context) (inferencetypes.Params, error) {
	return p.params, p.err
}

// A message whose type URL starts with a governed prefix is refused, directly
// and inside authz MsgExec. Other messages pass, and the list is the param:
// an empty list blocks nothing, and missing params use the default list.
func TestContractMessageFilter_BlocksGovernedPrefixes(t *testing.T) {
	vesting := &vestingtypes.MsgCreatePeriodicVestingAccount{FromAddress: "from", ToAddress: "to"}
	send := &banktypes.MsgSend{FromAddress: "from", ToAddress: "to"}

	withPrefixes := func(prefixes ...string) fixedParams {
		return fixedParams{params: inferencetypes.Params{
			TxAdmissionParams: &inferencetypes.TxAdmissionParams{
				MaxSignerAccountBytes:      inferencetypes.DefaultMaxSignerAccountBytes,
				ContractBlockedMsgPrefixes: prefixes,
			},
		}}
	}

	testCases := []struct {
		name    string
		params  TxAdmissionParamsKeeper
		msg     proto.Message
		blocked bool
	}{
		{name: "blocked type", params: withPrefixes("/cosmos.vesting."), msg: vesting, blocked: true},
		{name: "blocked type inside MsgExec", params: withPrefixes("/cosmos.vesting."), msg: wrapExec(t, "grantee", vesting), blocked: true},
		{name: "blocked type inside nested MsgExec", params: withPrefixes("/cosmos.vesting."), msg: wrapExec(t, "grantee", wrapExec(t, "grantee", vesting)), blocked: true},
		{name: "other type", params: withPrefixes("/cosmos.vesting."), msg: send},
		{name: "other type inside MsgExec", params: withPrefixes("/cosmos.vesting."), msg: wrapExec(t, "grantee", send)},
		{name: "second prefix in the list", params: withPrefixes("/cosmos.vesting.", "/cosmos.bank."), msg: send, blocked: true},
		{name: "empty list blocks nothing", params: withPrefixes(), msg: vesting},
		{name: "missing params use the default list", params: fixedParams{}, msg: vesting, blocked: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dispatched, err := dispatchThroughFilter(t, tc.params, anyCosmosMsg(t, tc.msg))
			if tc.blocked {
				require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
				require.ErrorContains(t, err, "a contract cannot send message")
				require.False(t, dispatched)
				return
			}
			require.NoError(t, err)
			require.True(t, dispatched)
		})
	}

	t.Run("params that cannot be read refuse the message", func(t *testing.T) {
		dispatched, err := dispatchThroughFilter(t, fixedParams{err: errors.New("no params")}, anyCosmosMsg(t, send))
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.False(t, dispatched)
	})
}

// The filter and the fee exemption read one list. This test walks every
// registered message and checks the filter against IsNetworkDuty for each: a
// network duty is refused, directly and inside authz MsgExec, and everything
// else is passed on. A message added to IsNetworkDuty later is covered here
// without a change.
func TestContractMessageFilter_BlocksExactlyTheNetworkDuties(t *testing.T) {
	registry := testMsgCodec(t).InterfaceRegistry()
	// The test registry holds the message types but not the interface's name,
	// which ListImplementations looks up.
	registry.RegisterInterface(sdk.MsgInterfaceProtoName, (*sdk.Msg)(nil))

	duties := 0
	for _, typeURL := range registry.ListImplementations(sdk.MsgInterfaceProtoName) {
		resolved, err := registry.Resolve(typeURL)
		require.NoError(t, err)
		msg, ok := resolved.(sdk.Msg)
		require.True(t, ok)
		if _, isExec := msg.(*authz.MsgExec); isExec {
			// MsgExec is judged by what it carries; covered below.
			continue
		}

		direct, directErr := dispatchThroughDutyFilter(t, anyCosmosMsg(t, msg))
		wrapped, wrappedErr := dispatchThroughDutyFilter(t, anyCosmosMsg(t, wrapExec(t, "grantee", msg)))

		if inferencetypes.IsNetworkDuty(msg) {
			duties++
			require.ErrorIs(t, directErr, sdkerrors.ErrUnauthorized, typeURL)
			require.False(t, direct, typeURL)
			require.ErrorIs(t, wrappedErr, sdkerrors.ErrUnauthorized, typeURL)
			require.False(t, wrapped, typeURL)
			continue
		}
		require.NoError(t, directErr, typeURL)
		require.True(t, direct, typeURL)
		require.NoError(t, wrappedErr, typeURL)
		require.True(t, wrapped, typeURL)
	}
	// Zero would mean the registry walk above saw no duty at all.
	require.NotZero(t, duties)
}

func TestContractMessageFilter_SeesThroughNestedMsgExec(t *testing.T) {
	dealerPart := &blstypes.MsgSubmitDealerPart{Creator: "dealer", EpochId: 1}

	// A duty under several MsgExec layers is still found.
	nested := wrapExec(t, "grantee", dealerPart)
	for depth := 1; depth < maxFeeExecDepth; depth++ {
		nested = wrapExec(t, "grantee", nested)
	}
	dispatched, err := dispatchThroughDutyFilter(t, anyCosmosMsg(t, nested))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.ErrorContains(t, err, "network-duty message")
	require.False(t, dispatched)

	// Nesting past the depth limit is refused whatever it carries.
	tooDeep := wrapExec(t, "grantee", &inferencetypes.MsgPoCV2StoreCommit{})
	for depth := 0; depth < maxFeeExecDepth; depth++ {
		tooDeep = wrapExec(t, "grantee", tooDeep)
	}
	dispatched, err = dispatchThroughDutyFilter(t, anyCosmosMsg(t, tooDeep))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.ErrorContains(t, err, "nested deeper")
	require.False(t, dispatched)

	// A MsgExec the filter cannot read is refused, not passed on.
	dispatched, err = dispatchThroughDutyFilter(t, wasmvmtypes.CosmosMsg{Any: &wasmvmtypes.AnyMsg{
		TypeURL: sdk.MsgTypeURL(&authz.MsgExec{}),
		Value:   []byte{0xff, 0xff, 0xff},
	}})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.False(t, dispatched)
}

// The message limit is one budget for the whole MsgExec tree.
func TestContractMessageFilter_BoundsMsgExecBeforeDecode(t *testing.T) {
	// The outer MsgExec takes one sub-call.
	limit := codectypes.MaxUnpackAnySubCalls - 1
	const innerExecs = 3
	sendsPerInnerExec := (limit - innerExecs) / innerExecs
	require.Equal(t, limit, innerExecs+innerExecs*sendsPerInnerExec)

	execOf := func(inner sdk.Msg, count int) *authz.MsgExec {
		exec := wrapExec(t, "grantee", inner)
		for len(exec.Msgs) < count {
			exec.Msgs = append(exec.Msgs, exec.Msgs[0])
		}
		return exec
	}
	send := &banktypes.MsgSend{FromAddress: "from", ToAddress: "to"}
	execMsg := func(exec *authz.MsgExec) wasmvmtypes.CosmosMsg {
		return anyCosmosMsg(t, exec)
	}

	atLimitNested := execOf(execOf(send, sendsPerInnerExec), innerExecs)
	// One send over budget, with no single level over it.
	overLimitNested := execOf(execOf(send, sendsPerInnerExec), innerExecs)
	overLimitNested.Msgs[innerExecs-1] = wrapExec(t, "grantee", execOf(send, sendsPerInnerExec+1)).Msgs[0]

	testCases := []struct {
		name    string
		msg     wasmvmtypes.CosmosMsg
		refused string
	}{
		{name: "flat MsgExec at the limit", msg: execMsg(execOf(send, limit))},
		{name: "flat MsgExec over the limit", msg: execMsg(execOf(send, limit+1)), refused: "messages, more than"},
		{name: "nested MsgExec with the total at the limit", msg: execMsg(atLimitNested)},
		{name: "nested MsgExec with every level under the limit and the total over it", msg: execMsg(overLimitNested), refused: "messages, more than"},
		{
			name: "value over the size limit",
			msg: wasmvmtypes.CosmosMsg{Any: &wasmvmtypes.AnyMsg{
				TypeURL: sdk.MsgTypeURL(&authz.MsgExec{}),
				Value:   make([]byte, wasmkeeper.MaxAnyMsgValueSize+1),
			}},
			refused: "bytes, more than",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dispatched, err := dispatchThroughDutyFilter(t, tc.msg)
			if tc.refused != "" {
				require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
				require.ErrorContains(t, err, tc.refused)
				require.False(t, dispatched)
				return
			}
			require.NoError(t, err)
			require.True(t, dispatched)
		})
	}
}

func TestContractMessageFilter_PassesNonChainMessages(t *testing.T) {
	passes := map[string]wasmvmtypes.CosmosMsg{
		"bank send":              {Bank: &wasmvmtypes.BankMsg{Send: &wasmvmtypes.SendMsg{ToAddress: "gonka1recipient"}}},
		"wasm execute":           {Wasm: &wasmvmtypes.WasmMsg{Execute: &wasmvmtypes.ExecuteMsg{ContractAddr: "gonka1contract"}}},
		"type the chain ignores": {Any: &wasmvmtypes.AnyMsg{TypeURL: "/not.registered.Msg", Value: []byte{1}}},
	}

	for name, msg := range passes {
		t.Run(name, func(t *testing.T) {
			dispatched, err := dispatchThroughDutyFilter(t, msg)
			require.NoError(t, err)
			require.True(t, dispatched)
		})
	}
}

type fundingRouter struct{ called bool }

func (r *fundingRouter) Handler(msg sdk.Msg) baseapp.MsgServiceHandler {
	if _, ok := msg.(*inferencetypes.MsgFundAdditionalWorkCoins); !ok {
		return nil
	}
	return func(sdk.Context, sdk.Msg) (*sdk.Result, error) {
		r.called = true
		return &sdk.Result{}, nil
	}
}

func TestContractFundsOnlyItsOwnWorkCoins(t *testing.T) {
	cdc := testMsgCodec(t)
	router := new(fundingRouter)
	ctx := sdk.Context{}.WithGasMeter(storetypes.NewInfiniteGasMeter())
	handler := wasmkeeper.NewSDKMessageHandler(cdc, router, wasmkeeper.DefaultEncoders(cdc, nil))
	filter := NewContractMessageFilter(cdc, fixedParams{})(handler)
	contract := sdk.AccAddress(make([]byte, 32))
	sender, err := sdk.Bech32ifyAddressBytes("gonka", contract)
	require.NoError(t, err)
	msg := anyCosmosMsg(t, &inferencetypes.MsgFundAdditionalWorkCoins{Sender: sender, ModelId: "M", ProtocolVersion: "v6", Epoch: 42, Amount: 1000})
	_, _, _, err = filter.DispatchMsg(ctx, sdk.AccAddress(make([]byte, 20)), "", msg)
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.False(t, router.called)
	_, _, _, err = filter.DispatchMsg(ctx, contract, "", msg)
	require.NoError(t, err)
	require.True(t, router.called)
}
