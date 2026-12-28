package v0_2_18

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// productionVersionMap is the x/upgrade version map from the Gonka mainnet
// archive at height 7110407 on 2026-11-17. That binary is pre-v0.2.18.
// capability is present at version 1; this binary no longer registers it.
func productionVersionMap() module.VersionMap {
	return module.VersionMap{
		"06-solomachine":     0,
		"07-tendermint":      0,
		"auth":               5,
		"authz":              2,
		"bank":               4,
		"bls":                1,
		"bookkeeper":         1,
		"capability":         1,
		"circuit":            1,
		"collateral":         1,
		"consensus":          1,
		"crisis":             2,
		"distribution":       4,
		"evidence":           1,
		"feegrant":           2,
		"feeibc":             2,
		"genesistransfer":    1,
		"genutil":            1,
		"gov":                5,
		"group":              2,
		"ibc":                6,
		"inference":          15,
		"interchainaccounts": 3,
		"mint":               2,
		"nft":                1,
		"params":             1,
		"restrictions":       1,
		"runtime":            0,
		"slashing":           5,
		"staking":            6,
		"streamvesting":      1,
		"transfer":           5,
		"upgrade":            2,
		"vesting":            1,
		"wasm":               4,
	}
}

func TestHandlerOnProductionVersionMap(t *testing.T) {
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	cfg := module.NewConfigurator(cdc, nil, nil)
	// The new binary has no capability module. An empty manager still runs
	// RunMigrations, which only visits registered modules.
	manager := module.NewManager()
	require.NotContains(t, manager.Modules, "capability")

	const (
		unpoliciedVersion = "v4.1"
		listedModel       = "zai-org/GLM-5.3-Flash"
	)

	for _, name := range []string{"with capability entry", "without capability entry"} {
		t.Run(name, func(t *testing.T) {
			k, ctx := keepertest.InferenceKeeper(t)
			ctx = ctx.WithBlockHeight(7110407)
			params, err := k.GetParams(ctx)
			require.NoError(t, err)
			params.BridgeReissueParams = nil
			require.NoError(t, k.SetParams(ctx, params))
			require.NoError(t, k.SetApprovedVersion(ctx, types.DevshardApprovedVersion{
				Name:   unpoliciedVersion,
				Binary: "https://example.com/v4.1.zip",
				Sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			}))
			_, found, err := k.GetVersionPolicy(ctx, unpoliciedVersion)
			require.NoError(t, err)
			require.False(t, found)
			require.NoError(t, k.SetModel(ctx, &types.Model{Id: listedModel}))

			from := productionVersionMap()
			if name == "without capability entry" {
				delete(from, "capability")
			}
			channels := &fakeChannelKeeper{channels: []channeltypes.IdentifiedChannel{
				channelEnd("transfer", "channel-0", "ics20-1"),
				channelEnd("icahost", "channel-7", `{"fee_version":"ics29-1","app_version":"ics27-1"}`),
			}}
			fees := &fakeFeeParams{}
			handler := CreateUpgradeHandler(
				manager, cfg, k, channels,
				emptyStoreService(ibcexported.StoreKey), emptyStoreService(transfertypes.StoreKey),
				&fakeBank{}, &fakeDistr{}, fees,
			)

			to, err := handler(ctx, upgradetypes.Plan{Name: UpgradeName}, from)
			require.NoError(t, err)
			params, err = k.GetParams(ctx)
			require.NoError(t, err)
			require.NotNil(t, params.BridgeReissueParams)
			require.Empty(t, params.BridgeReissueParams.AllowedTargets)
			require.Contains(t, fees.params.FeeParams.EnabledFeeGroups, types.FeeGroupGovernance)
			require.NotContains(t, to, "capability")
			require.NotContains(t, to, "feeibc")
			_, plainKept := channels.saved["transfer/channel-0"]
			require.False(t, plainKept)
			require.Equal(t, "ics27-1", channels.saved["icahost/channel-7"].Version)

			pol, found, err := k.GetVersionPolicy(ctx, unpoliciedVersion)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED, pol.PassCount)

			model, found := k.GetGovernanceModel(ctx, listedModel)
			require.True(t, found)
			require.Equal(t, &types.Decimal{Value: 9, Exponent: -2}, model.TapeFlipRate)
			require.Equal(t, &types.Decimal{Value: 10, Exponent: 0}, model.TapeEndGapLimit)
		})
	}
}
