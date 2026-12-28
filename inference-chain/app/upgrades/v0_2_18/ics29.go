package v0_2_18

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"

	"github.com/productscience/inference/x/inference/types"
)

// feeIBCModuleName is the ICS-29 module account name from ibc-go v8.
// The v0.2.18 binary no longer registers that module, but coins escrowed
// before the upgrade remain at its derived address.
const feeIBCModuleName = "feeibc"

// ics29FeeVersion is the only fee version this chain ever negotiated.
const ics29FeeVersion = "ics29-1"

// ChannelVersionKeeper reads and writes IBC channel ends. The upgrade handler
// uses it to unwrap ICS-29 versions and to reopen channels left mid-upgrade.
type ChannelVersionKeeper interface {
	GetAllChannels(ctx sdk.Context) []channeltypes.IdentifiedChannel
	SetChannel(ctx sdk.Context, portID, channelID string, channel channeltypes.Channel)
}

// BalanceKeeper reads the coins an account can send.
type BalanceKeeper interface {
	SpendableCoins(ctx context.Context, addr sdk.AccAddress) sdk.Coins
}

// CommunityPoolFunder moves coins from an account into the community pool.
type CommunityPoolFunder interface {
	FundCommunityPool(ctx context.Context, amount sdk.Coins, sender sdk.AccAddress) error
}

type upgradeLogger interface {
	LogInfo(msg string, subSystem types.SubSystem, keyvals ...interface{})
}

// unwrapICS29ChannelVersions replaces a stored ICS-29 wrapper with the inner
// application version. The fee middleware used to unwrap this on every read.
// Without it, ICA parses the wrapper as ICS-27 metadata and the packet fails.
// The scan runs at upgrade height, so a channel opened by the old binary in
// the block before the halt is included.
//
// The scan never fails. Counterparties and x/wasm contracts choose the version
// string stored on a channel end, so an error here would let a single crafted
// channel abort the upgrade. A version that is not ICS-29 metadata is left
// unchanged.
func unwrapICS29ChannelVersions(ctx sdk.Context, keeper ChannelVersionKeeper, logger upgradeLogger) {
	rewritten := 0
	for _, identified := range keeper.GetAllChannels(ctx) {
		appVersion, wrapped := unwrapICS29Version(identified.Version)
		if !wrapped {
			continue
		}
		keeper.SetChannel(ctx, identified.PortId, identified.ChannelId, channeltypes.NewChannel(
			identified.State,
			identified.Ordering,
			identified.Counterparty,
			identified.ConnectionHops,
			appVersion,
		))
		rewritten++
		logger.LogInfo("unwrapped ICS-29 channel version", types.Upgrades,
			"port", identified.PortId,
			"channel", identified.ChannelId,
			"app_version", appVersion,
		)
	}
	logger.LogInfo("ICS-29 channel version scan complete", types.Upgrades, "rewritten", rewritten)
}

// unwrapICS29Version reports the inner application version when version is
// ICS-29 metadata, and whether it was.
//
// A version is unwrapped when the ibc-go v8 fee middleware would parse it as
// fee metadata (29-fee MetadataFromVersion, a gogoproto jsonpb decode) with
// fee_version ics29-1 and a non-empty app_version. On a fee-enabled channel
// the result is the app version the middleware reported. Like jsonpb, the
// decode reads only the first JSON value, accepts the camelCase field names
// too (camelCase wins when both are present), reads null as an empty string,
// and rejects unknown fields. Anything else is reported as not wrapped.
func unwrapICS29Version(version string) (string, bool) {
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(strings.NewReader(version)).Decode(&fields); err != nil {
		return "", false
	}
	feeVersion, ok := takeJSONString(fields, "fee_version", "feeVersion")
	if !ok || feeVersion != ics29FeeVersion {
		return "", false
	}
	appVersion, ok := takeJSONString(fields, "app_version", "appVersion")
	// Only a wasm channel can have an empty app_version. No packet callback reads its version, and a channel close is proven only while both ends store the same one, so the wrapper stays.
	if !ok || appVersion == "" || len(fields) > 0 {
		return "", false
	}
	return appVersion, true
}

// takeJSONString removes a field, under either spelling, from fields and
// returns its value. As in jsonpb, the camelCase key wins when both are
// present, and a missing field or null is the empty string. It reports false
// when the value is not a JSON string.
func takeJSONString(fields map[string]json.RawMessage, name, camelName string) (string, bool) {
	value, found := fields[name]
	if camelValue, ok := fields[camelName]; ok {
		value, found = camelValue, true
	}
	delete(fields, name)
	delete(fields, camelName)
	if !found || string(value) == "null" {
		return "", true
	}
	var s string
	if err := json.Unmarshal(value, &s); err != nil {
		return "", false
	}
	return s, true
}

// sweepFeeIBCBalance sends the spendable coins of the ICS-29 module account to the community pool.
// The fee store is not consulted: those records are dropped with the module, and the bank balance is the only value that can still be paid out.
// Locked coins stay: while no account exists at the module address, anyone can create a vesting account there, and moving its locked coins would fail and stop the upgrade.
func sweepFeeIBCBalance(ctx context.Context, bank BalanceKeeper, distr CommunityPoolFunder, logger upgradeLogger) error {
	addr := authtypes.NewModuleAddress(feeIBCModuleName)
	spendable := bank.SpendableCoins(ctx, addr)
	if spendable.IsZero() {
		logger.LogInfo("ICS-29 module account has no spendable balance", types.Upgrades, "address", addr.String())
		return nil
	}
	if err := distr.FundCommunityPool(ctx, spendable, addr); err != nil {
		return fmt.Errorf("fund community pool from %s: %w", feeIBCModuleName, err)
	}
	logger.LogInfo("swept ICS-29 module account to the community pool", types.Upgrades,
		"address", addr.String(),
		"amount", spendable.String(),
	)
	return nil
}
