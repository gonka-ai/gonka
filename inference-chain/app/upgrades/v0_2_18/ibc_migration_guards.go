package v0_2_18

import (
	"crypto/sha256"
	"fmt"

	corestore "cosmossdk.io/core/store"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/store/v2/prefix"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	v10 "github.com/cosmos/ibc-go/v11/modules/core/04-channel/migrations/v10"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	host "github.com/cosmos/ibc-go/v11/modules/core/24-host"

	"github.com/productscience/inference/x/inference/types"
)

// cancelledUpgradeMessage is the message ibc-go v8 stores in the error receipt of a cancelled channel upgrade.
const cancelledUpgradeMessage = "ABCI code: 28: restored channel to pre-upgrade state"

// reopenUpgradingChannels cancels every unfinished channel upgrade. The ibc-go v11 channel migration fails on a FLUSHING or FLUSHCOMPLETE channel, and on v0.2.17 any counterparty could leave one with MsgChannelUpgradeTry, which needs no authority.
// As an ibc-go v8 cancel does, it restores OPEN with the pre-upgrade fields, deletes the upgrade records and stores an error receipt with the upgrade sequence.
// A v8 counterparty in FLUSHCOMPLETE can cancel its side only with a proof of a receipt that has the same sequence.
func reopenUpgradingChannels(ctx sdk.Context, keeper ChannelVersionKeeper, ibcStoreService corestore.KVStoreService, logger upgradeLogger) error {
	ibcStore := runtime.KVStoreAdapter(ibcStoreService.OpenKVStore(ctx))
	cancelled := 0
	for _, identified := range keeper.GetAllChannels(ctx) {
		portID, channelID := identified.PortId, identified.ChannelId
		// A proposed upgrade leaves the channel OPEN. A CLOSED channel can keep its proposal and must stay CLOSED.
		hasProposal := identified.State == channeltypes.OPEN && ibcStore.Has(v10.ChannelUpgradeKey(portID, channelID))
		if !hasProposal && !isUpgradeFlushState(identified.State) {
			continue
		}

		// The v11 channel type has no upgrade sequence, so it is read from the stored v8 channel end.
		var legacyChannel v10.Channel
		if err := legacyChannel.Unmarshal(ibcStore.Get(host.ChannelKey(portID, channelID))); err != nil {
			return fmt.Errorf("decode channel %s/%s: %w", portID, channelID, err)
		}
		receipt := v10.ErrorReceipt{Sequence: legacyChannel.UpgradeSequence, Message: cancelledUpgradeMessage}
		receiptBytes, err := receipt.Marshal()
		if err != nil {
			return fmt.Errorf("encode upgrade error receipt for channel %s/%s: %w", portID, channelID, err)
		}

		keeper.SetChannel(ctx, portID, channelID, channeltypes.NewChannel(
			channeltypes.OPEN,
			identified.Ordering,
			identified.Counterparty,
			identified.ConnectionHops,
			identified.Version,
		))
		ibcStore.Delete(v10.ChannelUpgradeKey(portID, channelID))
		ibcStore.Delete(v10.ChannelCounterpartyUpgradeKey(portID, channelID))
		ibcStore.Set(v10.ChannelUpgradeErrorKey(portID, channelID), receiptBytes)
		cancelled++
		logger.LogInfo("cancelled unfinished channel upgrade", types.Upgrades,
			"port", portID,
			"channel", channelID,
			"previous_state", v10.State(identified.State).String(),
			"upgrade_sequence", legacyChannel.UpgradeSequence,
		)
	}
	logger.LogInfo("channel upgrade-state scan complete", types.Upgrades, "cancelled", cancelled)
	return nil
}

// isUpgradeFlushState reports whether state is one of the in-flight channel
// upgrade states (FLUSHING, FLUSHCOMPLETE) that ibc-go v11 removed. The values
// are taken from the migration package that defines them so the check cannot
// drift from the migration it guards.
func isUpgradeFlushState(state channeltypes.State) bool {
	return int32(state) == int32(v10.FLUSHING) || int32(state) == int32(v10.FLUSHCOMPLETE)
}

// dropUnconvertibleDenomTraces deletes every legacy transfer denom trace that
// the ibc-go v11 transfer migration cannot convert, before that migration
// runs.
//
// The v11 transfer migration (MigrateDenomTraceToDenom) decodes each stored
// DenomTrace, rebuilds it with ExtractDenomFromPath, and panics if the result
// fails validation or would change the trace's IBC denom. On v0.2.17 a
// counterparty can store such a trace, because receiving a token records the
// parsed trace without validating it. A received denomination made only of
// port/channel pairs (for example "uatom/channel-1") leaves an empty base
// denomination. v11 also accepts client ids in hops, which v8 does not, and
// "pool-1" has the format of a client id. So it finds no base in
// "foo/07-tendermint-0" or "lp/pool-1", which v8 stored as the base. With a
// name left after the pair it reads a hop that must be valid. It is not in
// "!!/07-tendermint-0/uatom" (port) and "ab/pool-1/uatom" (a channel id has at
// least 8 characters).
//
// Removing such a trace lets the upgrade proceed. Vouchers minted for it stay
// in their accounts, but v11 cannot send them over IBC. Keeping a denom record
// would not change that: MsgTransfer parses the denom path the same way and
// rejects it. Refusing the upgrade would leave no way forward, because ibc-go
// v8 never deletes a trace, even after its last voucher is burned. The pass
// repeats the migration's checks, so it removes only the traces the migration
// would panic on; every other trace is left for the migration.
func dropUnconvertibleDenomTraces(ctx sdk.Context, storeService corestore.KVStoreService, logger upgradeLogger) {
	baseStore := runtime.KVStoreAdapter(storeService.OpenKVStore(ctx))
	denomStore := prefix.NewStore(baseStore, transfertypes.DenomTraceKey)

	var stale [][]byte
	iterator := storetypes.KVStorePrefixIterator(baseStore, transfertypes.DenomTraceKey)
	for ; iterator.Valid(); iterator.Next() {
		path, base, err := decodeLegacyDenomTrace(iterator.Value())
		if err == nil {
			err = checkDenomTraceConverts(path, base)
		}
		if err == nil {
			continue
		}
		key := append([]byte(nil), iterator.Key()[len(transfertypes.DenomTraceKey):]...)
		stale = append(stale, key)
		logger.LogInfo("dropping denom trace that the v11 transfer migration cannot convert", types.Upgrades,
			"full_denom_path", legacyFullDenomPath(path, base),
			"key", cmtbytes.HexBytes(key).String(),
			"reason", err.Error(),
		)
	}
	if err := iterator.Close(); err != nil {
		logger.LogInfo("closing the denom trace iterator failed", types.Upgrades, "error", err.Error())
	}

	// Delete only after the iterator is closed.
	for _, key := range stale {
		denomStore.Delete(key)
	}
	logger.LogInfo("denom trace scan complete", types.Upgrades, "dropped", len(stale))
}

// checkDenomTraceConverts returns why the v11 transfer migration would panic on
// the stored trace {path, base}, or nil if the trace converts. It repeats the
// migration's two checks: the rebuilt Denom must validate, and it must keep
// the trace's IBC denom.
func checkDenomTraceConverts(path, base string) error {
	denom := transfertypes.ExtractDenomFromPath(legacyFullDenomPath(path, base))
	if err := denom.Validate(); err != nil {
		return err
	}
	if want := legacyIBCDenom(path, base); denom.IBCDenom() != want {
		return fmt.Errorf("IBC denom would change from %s to %s", want, denom.IBCDenom())
	}
	return nil
}

// legacyFullDenomPath reproduces DenomTrace.GetFullDenomPath: "path/base", or
// just the base when there is no trace path.
func legacyFullDenomPath(path, base string) string {
	if path == "" {
		return base
	}
	return path + "/" + base
}

// legacyIBCDenom reproduces DenomTrace.IBCDenom: "ibc/{hash}" with the
// SHA-256 of the full denom path, or the base itself when there is no path.
func legacyIBCDenom(path, base string) string {
	if path == "" {
		return base
	}
	hash := sha256.Sum256([]byte(legacyFullDenomPath(path, base)))
	return fmt.Sprintf("%s/%s", transfertypes.DenomPrefix, cmtbytes.HexBytes(hash[:]))
}

// decodeLegacyDenomTrace decodes a stored ibc.applications.transfer.v1.DenomTrace
// (field 1 = path, field 2 = base_denom). The generated type is internal to
// ibc-go and cannot be imported, so the wire format is read with protowire the
// way the generated Unmarshal reads it: unknown fields are skipped, and a bad
// tag, a wrong wire type for a known field or a truncated value is an error.
// The migration's MustUnmarshal would panic on such a value, so the caller
// drops it as well.
func decodeLegacyDenomTrace(bz []byte) (path, base string, err error) {
	for len(bz) > 0 {
		num, typ, n := protowire.ConsumeTag(bz)
		if n < 0 {
			return "", "", protowire.ParseError(n)
		}
		bz = bz[n:]

		if num != 1 && num != 2 {
			n = protowire.ConsumeFieldValue(num, typ, bz)
			if n < 0 {
				return "", "", protowire.ParseError(n)
			}
			bz = bz[n:]
			continue
		}

		if typ != protowire.BytesType {
			return "", "", fmt.Errorf("field %d has wire type %d, want %d", num, typ, protowire.BytesType)
		}
		value, n := protowire.ConsumeBytes(bz)
		if n < 0 {
			return "", "", protowire.ParseError(n)
		}
		bz = bz[n:]
		if num == 1 {
			path = string(value)
		} else {
			base = string(value)
		}
	}
	return path, base, nil
}
