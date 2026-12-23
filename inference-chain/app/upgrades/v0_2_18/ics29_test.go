package v0_2_18

import (
	"context"
	"encoding/json"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/types"
)

const ics27Version = `{"version":"ics27-1","controller_connection_id":"connection-localhost","host_connection_id":"connection-localhost","encoding":"proto3","tx_type":"sdk_multi_msg"}`

func TestUnwrapICS29Version(t *testing.T) {
	quoted, err := json.Marshal(ics27Version)
	require.NoError(t, err)
	wrapped := `{"fee_version":"ics29-1","app_version":` + string(quoted) + `}`

	// A real fee wrapper is unwrapped to the inner application version.
	got, ok := unwrapICS29Version(wrapped)
	require.True(t, ok)
	require.Equal(t, ics27Version, got)

	// The v8 fee middleware decoded the version with gogoproto jsonpb. A
	// counterparty's ACK version is stored as sent, so every form jsonpb
	// accepted can be on a fee channel and is unwrapped the same way.
	for _, v := range []string{
		`{"feeVersion":"ics29-1","appVersion":"ics20-1"}`,                        // camelCase
		`{"fee_version":"ics29-1","appVersion":"ics20-1"}`,                       // mixed
		`{"fee_version":"ics29-1","app_version":"other","appVersion":"ics20-1"}`, // camelCase wins
		` {"fee_version":"ics29-1","app_version":"ics20-1"} {"trailing":1}`,      // first JSON value only
	} {
		got, ok = unwrapICS29Version(v)
		require.Truef(t, ok, "version %q", v)
		require.Equalf(t, "ics20-1", got, "version %q", v)
	}

	// Plain, non-wrapped versions are reported as not wrapped and left as is.
	for _, v := range []string{"ics20-1", ics27Version, "", "null"} {
		got, ok = unwrapICS29Version(v)
		require.Falsef(t, ok, "version %q", v)
		require.Empty(t, got)
	}

	// Anything else is reported as not wrapped and never errors, so a crafted
	// channel version cannot abort the upgrade.
	for _, v := range []string{
		`{"fee_version":"ics29-2","app_version":"ics20-1"}`,                   // wrong fee version
		`{"fee_version":"ics29-1"}`,                                           // no app version
		`{"fee_version":"ics29-1","app_version":""}`,                          // empty app version
		`{"fee_version":"ics29-1","app_version":null}`,                        // null app version
		`{"fee_version":"ics29-1","app_version":5}`,                           // app version not a string
		`{"fee_version":5,"app_version":"ics20-1"}`,                           // fee version not a string
		`{"fee_version":"ics29-1","app_version":"ics20-1","extra":1}`,         // unknown field
		`{"fee_version":"ics29-1","app_version":"ics20-1","fee_version":"x"}`, // last duplicate wins
		`{"fee_version":"ics29-1","app_version":"x"`,                          // not valid JSON
		`["ics29-1","ics20-1"]`,                                               // not an object
		`{}`,
		"not-json",
	} {
		got, ok = unwrapICS29Version(v)
		require.Falsef(t, ok, "version %q should not be treated as a wrapper", v)
		require.Empty(t, got)
	}
}

func TestUnwrapICS29ChannelVersions(t *testing.T) {
	wrapped := `{"fee_version":"ics29-1","app_version":"ics20-1"}`
	keeper := &fakeChannelKeeper{channels: []channeltypes.IdentifiedChannel{
		channelEnd("transfer", "channel-0", "ics20-1"),
		channelEnd("icahost", "channel-4", ics27Version),
		channelEnd("icacontroller-gonka1test", "channel-6", wrapped),
		channelEnd("icahost", "channel-7", wrapped),
	}}

	unwrapICS29ChannelVersions(sdk.Context{}, keeper, discardLogger{})

	_, rewrittenTransfer := keeper.saved["transfer/channel-0"]
	require.False(t, rewrittenTransfer)
	_, rewritten27 := keeper.saved["icahost/channel-4"]
	require.False(t, rewritten27)
	require.Equal(t, "ics20-1", keeper.saved["icacontroller-gonka1test/channel-6"].Version)
	require.Equal(t, "ics20-1", keeper.saved["icahost/channel-7"].Version)
	require.Equal(t, channeltypes.OPEN, keeper.saved["icahost/channel-7"].State)
	require.Equal(t, []string{"connection-localhost"}, keeper.saved["icahost/channel-7"].ConnectionHops)
}

func TestUnwrapICS29ChannelVersionsLeavesCraftedVersionsUntouched(t *testing.T) {
	// A permissionless actor (an x/wasm contract, a counterparty) can store
	// any string as a channel version. None of these may abort the upgrade;
	// each is left unchanged.
	keeper := &fakeChannelKeeper{channels: []channeltypes.IdentifiedChannel{
		channelEnd("wasm.contract", "channel-9", `{"fee_version":"ics29-9","app_version":"ics20-1"}`),
		channelEnd("wasm.contract", "channel-10", `{"fee_version":"ics29-1"}`),
		channelEnd("wasm.contract", "channel-11", `{"fee_version":"ics29-1","app_version":""}`),
		channelEnd("wasm.contract", "channel-12", `{"fee_version":5,"app_version":"ics20-1"}`),
		channelEnd("wasm.contract", "channel-13", `{"fee_version":"ics29-1","app_version":"ics20-1","extra":1}`),
		channelEnd("wasm.contract", "channel-14", `{"garbage":true}`),
	}}

	require.NotPanics(t, func() {
		unwrapICS29ChannelVersions(sdk.Context{}, keeper, discardLogger{})
	})
	require.Empty(t, keeper.saved) // nothing recognized as a wrapper, nothing rewritten
}

func TestSweepFeeIBCBalance(t *testing.T) {
	bank := &fakeBank{spendable: sdk.NewCoins(sdk.NewInt64Coin("ngonka", 25))}
	distr := &fakeDistr{}

	require.NoError(t, sweepFeeIBCBalance(context.Background(), bank, distr, discardLogger{}))
	require.Equal(t, "25ngonka", distr.amount.String())
	require.True(t, distr.sender.Equals(authtypes.NewModuleAddress(feeIBCModuleName)))

	bank.spendable = sdk.NewCoins()
	distr.amount = nil
	distr.sender = nil
	require.NoError(t, sweepFeeIBCBalance(context.Background(), bank, distr, discardLogger{}))
	require.Nil(t, distr.sender)
}

type fakeChannelKeeper struct {
	channels []channeltypes.IdentifiedChannel
	saved    map[string]channeltypes.Channel
}

func (f *fakeChannelKeeper) GetAllChannels(sdk.Context) []channeltypes.IdentifiedChannel {
	return f.channels
}

func (f *fakeChannelKeeper) SetChannel(_ sdk.Context, portID, channelID string, channel channeltypes.Channel) {
	if f.saved == nil {
		f.saved = map[string]channeltypes.Channel{}
	}
	f.saved[portID+"/"+channelID] = channel
}

func channelEnd(portID, channelID, version string) channeltypes.IdentifiedChannel {
	return channeltypes.IdentifiedChannel{
		State:          channeltypes.OPEN,
		Ordering:       channeltypes.UNORDERED,
		ConnectionHops: []string{"connection-localhost"},
		Version:        version,
		PortId:         portID,
		ChannelId:      channelID,
	}
}

type fakeBank struct {
	spendable sdk.Coins
}

func (f *fakeBank) SpendableCoins(context.Context, sdk.AccAddress) sdk.Coins {
	return f.spendable
}

type fakeDistr struct {
	amount sdk.Coins
	sender sdk.AccAddress
}

func (f *fakeDistr) FundCommunityPool(_ context.Context, amount sdk.Coins, sender sdk.AccAddress) error {
	f.amount = amount
	f.sender = sender
	return nil
}

type discardLogger struct{}

func (discardLogger) LogInfo(string, types.SubSystem, ...interface{}) {}
