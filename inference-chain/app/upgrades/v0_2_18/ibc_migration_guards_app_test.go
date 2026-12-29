package v0_2_18_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/server"
	"github.com/cosmos/cosmos-sdk/store/v2/prefix"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	clienttypes "github.com/cosmos/ibc-go/v11/modules/core/02-client/types"
	v10 "github.com/cosmos/ibc-go/v11/modules/core/04-channel/migrations/v10"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	host "github.com/cosmos/ibc-go/v11/modules/core/24-host"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/productscience/inference/app"
	"github.com/productscience/inference/app/upgrades/v0_2_18"
	inferencemodule "github.com/productscience/inference/x/inference/module"
)

// This test runs the registered v0.2.18 upgrade handler on the real app over
// IBC state that v0.2.17 accepts from any account, written in the ibc-go v8
// encoding that mainnet stores. Only the ibc and transfer modules are behind,
// so RunMigrations runs exactly the ibc-go v11 migrations: ibc 6 -> 8 and
// transfer 5 -> 6.

const (
	guardsTestChainID = "v0218-ibc-guards-test"
	wasmPort          = "wasm.gonka1contract"

	// ICS-27 metadata of an interchain account channel, shaped like the
	// mainnet ones.
	icaVersion = `{"version":"ics27-1","controller_connection_id":"connection-localhost","host_connection_id":"connection-localhost","address":"gonka1interchainaccount","encoding":"proto3","tx_type":"sdk_multi_msg"}`

	// Versions a contract or a counterparty can store. An x/wasm
	// contract returns the first from its channel-open callback. A
	// counterparty sends the second in the ACK of a fee channel: the v8 fee
	// middleware accepts the camelCase field name and stores the version as
	// sent. A contract can return the third as well: when the proposed
	// version is not fee metadata, the v8 fee middleware passes the
	// contract's version through as is and does not enable fees on the
	// channel, so wasm reads the whole string.
	contractVersion = `{"fee_version":"ics29-2","app_version":"ics20-1"}`
	camelAckVersion = `{"fee_version":"ics29-1","appVersion":"ics20-1"}`
	emptyAppVersion = `{"fee_version":"ics29-1","app_version":""}`
)

// feeWrappedICAVersion is icaVersion as the ICS-29 fee middleware stored it.
var feeWrappedICAVersion = `{"fee_version":"ics29-1","app_version":` + strconv.Quote(icaVersion) + `}`

// mainnetDenomTraces are the denom traces stored on mainnet on 2026-12-19.
var mainnetDenomTraces = [][2]string{
	{"transfer/channel-0", "uaxl"},
	{"transfer/channel-0", "uusdc"},
	{"transfer/channel-0", "uusdt"},
	{"transfer/channel-2", "uaxl"},
	{"transfer/channel-3/transfer/channel-10/transfer/channel-208", "uusdc"},
	{"transfer/channel-3/transfer/channel-10/transfer/channel-208", "uusdt"},
	{"transfer/channel-3/transfer/channel-2", "uusdc"},
	{"transfer/channel-3/transfer/channel-2", "uusdt"},
	{"transfer/channel-5", "erc20/tether/usdt"},
	{"transfer/channel-5/transfer/channel-1", "factory/osmo1dnjr753vam6d35ktapv36fgfr7gw57e5lewkyu/ctfhote6ae2a90d1836ef1"},
	{"transfer/channel-8", "erc20:0xa00C59fF5a080D2b954d0c75e46E22a0c371235a"},
}

func TestUpgradeHandlerOnPlantedIBCState(t *testing.T) {
	testApp, ctx := newGuardsTestApp(t)
	cdc := testApp.AppCodec()
	ibcStore := ctx.KVStore(testApp.GetKey(ibcexported.StoreKey))
	legacyTraces := prefix.NewStore(ctx.KVStore(testApp.GetKey(transfertypes.StoreKey)), transfertypes.DenomTraceKey)

	setV8Channel := func(port, channel string, state v10.State, version string, upgradeSequence uint64) {
		end := v10.Channel{
			State:           state,
			Ordering:        v10.UNORDERED,
			Counterparty:    v10.Counterparty{PortId: port, ChannelId: "channel-0"},
			ConnectionHops:  []string{"connection-0"},
			Version:         version,
			UpgradeSequence: upgradeSequence,
		}
		if state == v10.INIT {
			end.Counterparty.ChannelId = ""
		}
		if upgradeSequence != 0 {
			// An upgrade in flight: the upgrade sequence on the channel end
			// and the proposed upgrade, here a move to another connection.
			// FLUSHCOMPLETE also has the upgrade of the counterparty.
			upgrade := v10.Upgrade{Fields: v10.UpgradeFields{
				Ordering:       v10.UNORDERED,
				ConnectionHops: []string{"connection-1"},
				Version:        version,
			}}
			ibcStore.Set(v10.ChannelUpgradeKey(port, channel), cdc.MustMarshal(&upgrade))
			if state == v10.FLUSHCOMPLETE {
				ibcStore.Set(v10.ChannelCounterpartyUpgradeKey(port, channel), cdc.MustMarshal(&upgrade))
			}
		}
		ibcStore.Set(host.ChannelKey(port, channel), cdc.MustMarshal(&end))
	}

	// Channels shaped like the mainnet ones.
	setV8Channel("transfer", "channel-0", v10.OPEN, "ics20-1", 0)
	setV8Channel("icacontroller-gonka1owner", "channel-6", v10.OPEN, feeWrappedICAVersion, 0)
	// Channels a counterparty or a contract can create.
	setV8Channel("transfer", "channel-10", v10.FLUSHING, "ics20-1", 1)
	setV8Channel("icahost", "channel-11", v10.FLUSHCOMPLETE, feeWrappedICAVersion, 5)
	setV8Channel("transfer", "channel-12", v10.OPEN, camelAckVersion, 0)
	setV8Channel(wasmPort, "channel-13", v10.INIT, contractVersion, 0)
	setV8Channel(wasmPort, "channel-14", v10.OPEN, emptyAppVersion, 0)
	// A channel with an upgrade that governance only proposed.
	setV8Channel("transfer", "channel-15", v10.OPEN, "ics20-1", 2)

	// The mainnet traces and denominations that v11 reads as an invalid
	// hop or as one or more hops with no base left.
	plantedDenomTraces := [][2]string{
		{"transfer/channel-10/uatom/channel-1", ""},
		{"transfer/channel-10", "!!/07-tendermint-0/uatom"},
		{"transfer/channel-10", "ab/pool-1/uatom"},
		{"transfer/channel-10", "foo/07-tendermint-0"},
		{"transfer/channel-10", "lp/pool-1"},
		{"transfer/channel-10", "foo/client-1/bar/client-2"},
	}
	for _, tr := range append(plantedDenomTraces, mainnetDenomTraces...) {
		key := sha256.Sum256([]byte(tr[0] + "/" + tr[1]))
		legacyTraces.Set(key[:], legacyDenomTraceBytes(tr[0], tr[1]))
	}

	current := testApp.ModuleManager.GetVersionMap()
	behind := func(modules ...string) module.VersionMap {
		vm := module.VersionMap{}
		for name, version := range current {
			vm[name] = version
		}
		for _, name := range modules {
			switch name {
			case ibcexported.ModuleName:
				vm[name] = 6 // mainnet
			case transfertypes.ModuleName:
				vm[name] = 5 // mainnet
			}
		}
		return vm
	}

	// Without the guards the ibc-go v11 migrations cannot run over this state:
	// the channel migration returns an error and the transfer migration panics.
	cacheCtx, _ := ctx.CacheContext()
	_, err := testApp.ModuleManager.RunMigrations(cacheCtx, testApp.Configurator(), behind(ibcexported.ModuleName))
	require.ErrorContains(t, err, "FLUSHING or FLUSHCOMPLETE")

	cacheCtx, _ = ctx.CacheContext()
	require.Panics(t, func() {
		_, _ = testApp.ModuleManager.RunMigrations(cacheCtx, testApp.Configurator(), behind(transfertypes.ModuleName))
	})

	// reopenUpgradingChannels and dropUnconvertibleDenomTraces are each
	// needed: with the other preparation steps applied in handler order,
	// RunMigrations still fails the same way. With all three it passes.
	channels := testApp.IBCKeeper.ChannelKeeper
	ibcStoreService := runtime.NewKVStoreService(testApp.GetKey(ibcexported.StoreKey))
	transferStore := runtime.NewKVStoreService(testApp.GetKey(transfertypes.StoreKey))
	steps := []struct {
		name string
		run  func(sdk.Context)
	}{
		{"reopenUpgradingChannels", func(c sdk.Context) {
			require.NoError(t, v0_2_18.ReopenUpgradingChannelsForTesting(c, channels, ibcStoreService))
		}},
		{"unwrapICS29ChannelVersions", func(c sdk.Context) { v0_2_18.UnwrapICS29ChannelVersionsForTesting(c, channels) }},
		{"dropUnconvertibleDenomTraces", func(c sdk.Context) { v0_2_18.DropUnconvertibleDenomTracesForTesting(c, transferStore) }},
	}
	migrateWithout := func(skip string) error {
		stepCtx, _ := ctx.CacheContext()
		for _, step := range steps {
			if step.name != skip {
				step.run(stepCtx)
			}
		}
		_, err := testApp.ModuleManager.RunMigrations(stepCtx, testApp.Configurator(),
			behind(ibcexported.ModuleName, transfertypes.ModuleName))
		return err
	}
	require.ErrorContains(t, migrateWithout("reopenUpgradingChannels"), "FLUSHING or FLUSHCOMPLETE")
	require.PanicsWithError(t, "base denomination cannot be blank: invalid denomination for cross-chain transfer", func() {
		_ = migrateWithout("dropUnconvertibleDenomTraces")
	})
	require.NoError(t, migrateWithout(""))

	// The registered handler, run the way x/upgrade runs it at the upgrade
	// height.
	require.True(t, testApp.UpgradeKeeper.HasHandler(v0_2_18.UpgradeName))
	require.NoError(t, testApp.UpgradeKeeper.SetModuleVersionMap(ctx, behind(ibcexported.ModuleName, transfertypes.ModuleName)))
	require.NoError(t, testApp.UpgradeKeeper.ApplyUpgrade(ctx, upgradetypes.Plan{
		Name:   v0_2_18.UpgradeName,
		Height: ctx.BlockHeight(),
	}))

	vm, err := testApp.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, current[ibcexported.ModuleName], vm[ibcexported.ModuleName])
	require.Equal(t, current[transfertypes.ModuleName], vm[transfertypes.ModuleName])

	for _, want := range []struct {
		port, channel string
		state         channeltypes.State
		version       string
	}{
		{"transfer", "channel-0", channeltypes.OPEN, "ics20-1"},
		{"icacontroller-gonka1owner", "channel-6", channeltypes.OPEN, icaVersion},
		{"transfer", "channel-10", channeltypes.OPEN, "ics20-1"},
		{"icahost", "channel-11", channeltypes.OPEN, icaVersion},
		{"transfer", "channel-12", channeltypes.OPEN, "ics20-1"},
		{wasmPort, "channel-13", channeltypes.INIT, contractVersion},
		{wasmPort, "channel-14", channeltypes.OPEN, emptyAppVersion},
		{"transfer", "channel-15", channeltypes.OPEN, "ics20-1"},
	} {
		got, found := channels.GetChannel(ctx, want.port, want.channel)
		require.True(t, found, "%s/%s", want.port, want.channel)
		require.Equal(t, want.state, got.State, "%s/%s", want.port, want.channel)
		require.Equal(t, want.version, got.Version, "%s/%s", want.port, want.channel)
	}

	// wasm reads a channel's version with GetAppVersion of its ICS4Wrapper,
	// the channel keeper (app/legacy.go). No fee middleware is left to strip a
	// wrapper, so the contract still gets the whole string.
	appVersion, found := channels.GetAppVersion(ctx, wasmPort, "channel-14")
	require.True(t, found)
	require.Equal(t, emptyAppVersion, appVersion)

	// Each cancelled upgrade left the error receipt that ibc-go v8 stores, here
	// as literal v8 keys and bytes: field 1 is the upgrade sequence, field 2 the
	// message. A v8 counterparty needs them to prove the cancel. No other
	// upgrade record is left.
	upgradeRecords := map[string]string{}
	records := storetypes.KVStorePrefixIterator(ibcStore, []byte("channelUpgrades/"))
	for ; records.Valid(); records.Next() {
		upgradeRecords[string(records.Key())] = string(records.Value())
	}
	require.NoError(t, records.Close())
	require.Equal(t, map[string]string{
		"channelUpgrades/upgradeError/ports/transfer/channels/channel-10": "\x08\x01\x12\x34ABCI code: 28: restored channel to pre-upgrade state",
		"channelUpgrades/upgradeError/ports/icahost/channels/channel-11":  "\x08\x05\x12\x34ABCI code: 28: restored channel to pre-upgrade state",
		"channelUpgrades/upgradeError/ports/transfer/channels/channel-15": "\x08\x02\x12\x34ABCI code: 28: restored channel to pre-upgrade state",
	}, upgradeRecords)

	// Every mainnet trace was migrated and keeps its IBC denom. No legacy
	// trace is left.
	for _, tr := range mainnetDenomTraces {
		full := tr[0] + "/" + tr[1]
		migrated, found := testApp.TransferKeeper.GetDenom(ctx, transfertypes.ExtractDenomFromPath(full).Hash())
		require.True(t, found, full)
		hash := sha256.Sum256([]byte(full))
		require.Equal(t, "ibc/"+strings.ToUpper(hex.EncodeToString(hash[:])), migrated.IBCDenom(), full)
	}
	iter := legacyTraces.Iterator(nil, nil)
	defer iter.Close()
	require.False(t, iter.Valid(), "legacy denom traces left after the upgrade")

	// On receipt v11 parses the denomination alone and accepts a single
	// pair as the base. On send it parses the full path with the local hop
	// and rejects all these vouchers even with a denom record.
	testApp.TransferKeeper.SetParams(ctx, transfertypes.DefaultParams())
	transferModule, found := testApp.IBCKeeper.PortKeeper.Route(transfertypes.ModuleName)
	require.True(t, found)
	holder := sdk.AccAddress(make([]byte, 20)).String()
	for _, dropped := range []struct {
		denom      string
		sendError  string
		isAccepted bool
	}{
		{"foo/07-tendermint-0", "base denomination cannot be blank", true},
		{"uatom/channel-1", "base denomination cannot be blank", true},
		{"lp/pool-1", "base denomination cannot be blank", true},
		{"foo/client-1/bar/client-2", "base denomination cannot be blank", false},
		{"!!/07-tendermint-0/uatom", "invalid hop source port ID !!", false},
		{"ab/pool-1/uatom", "invalid hop source channel ID pool-1", false},
	} {
		voucher := transfertypes.NewDenom(dropped.denom, transfertypes.NewHop("transfer", "channel-10"))
		transfer := transfertypes.NewMsgTransfer("transfer", "channel-10", sdk.NewInt64Coin(voucher.IBCDenom(), 1),
			holder, "receiver", clienttypes.ZeroHeight(), 1, "")
		_, err = testApp.TransferKeeper.Transfer(ctx, transfer)
		require.ErrorIs(t, err, transfertypes.ErrDenomNotFound, dropped.denom)

		received := transfertypes.NewFungibleTokenPacketData(dropped.denom, "1", "sender", holder, "")
		packet := channeltypes.NewPacket(received.GetBytes(), 1, "transfer", "channel-0", "transfer", "channel-10", clienttypes.ZeroHeight(), 1)
		ack := transferModule.OnRecvPacket(ctx, transfertypes.V1, packet, nil)
		require.Equal(t, dropped.isAccepted, ack.Success(), dropped.denom)

		testApp.TransferKeeper.SetDenom(ctx, voucher)
		_, err = testApp.TransferKeeper.Transfer(ctx, transfer)
		require.ErrorContains(t, err, dropped.sendError)
	}
}

// newGuardsTestApp builds the app on an empty in-memory store, the same way
// the v0.2.17 app tests do. No genesis is run: the test writes the state it
// reads.
func newGuardsTestApp(t *testing.T) (*app.App, sdk.Context) {
	t.Helper()

	inferencemodule.IgnoreDuplicateDenomRegistration = true

	cacheEnabled := sdk.IsAddrCacheEnabled()
	sdk.SetAddrCacheEnabled(false)
	t.Cleanup(func() { sdk.SetAddrCacheEnabled(cacheEnabled) })

	config := sdk.GetConfig()
	config.SetBech32PrefixForAccount("gonka", "gonkapub")
	config.SetBech32PrefixForValidator("gonkavaloper", "gonkavaloperpub")
	config.SetBech32PrefixForConsensusNode("gonkavalcons", "gonkavalconspub")

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = t.TempDir()
	appOptions[server.FlagInvCheckPeriod] = uint(0)

	testApp, err := app.New(
		log.NewNopLogger(), dbm.NewMemDB(), true, appOptions, []wasmkeeper.Option(nil),
		baseapp.SetChainID(guardsTestChainID),
	)
	require.NoError(t, err)

	ctx := testApp.BaseApp.NewUncachedContext(false, cmtproto.Header{
		ChainID: guardsTestChainID, Height: 100, Time: time.Unix(1_700_000_000, 0),
	})
	return testApp, ctx
}

// legacyDenomTraceBytes encodes an ibc-go v8 DenomTrace (field 1 = path,
// field 2 = base_denom) the way the v8 transfer keeper stores it.
func legacyDenomTraceBytes(path, base string) []byte {
	var bz []byte
	if path != "" {
		bz = protowire.AppendTag(bz, 1, protowire.BytesType)
		bz = protowire.AppendString(bz, path)
	}
	if base != "" {
		bz = protowire.AppendTag(bz, 2, protowire.BytesType)
		bz = protowire.AppendString(bz, base)
	}
	return bz
}
