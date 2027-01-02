package v0_2_18

import (
	"context"
	"crypto/sha256"
	"testing"

	corestore "cosmossdk.io/core/store"
	"cosmossdk.io/log/v2"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/store/v2/prefix"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	v10 "github.com/cosmos/ibc-go/v11/modules/core/04-channel/migrations/v10"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	host "github.com/cosmos/ibc-go/v11/modules/core/24-host"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
	"github.com/stretchr/testify/require"
)

// --- channels left mid-upgrade ---

func TestIsUpgradeFlushState(t *testing.T) {
	require.True(t, isUpgradeFlushState(channeltypes.State(v10.FLUSHING)))
	require.True(t, isUpgradeFlushState(channeltypes.State(v10.FLUSHCOMPLETE)))
	require.False(t, isUpgradeFlushState(channeltypes.OPEN))
	require.False(t, isUpgradeFlushState(channeltypes.INIT))
	require.False(t, isUpgradeFlushState(channeltypes.TRYOPEN))
	require.False(t, isUpgradeFlushState(channeltypes.CLOSED))
}

// Test flow:
//  1. Store v8 channel ends, each with its own state and upgrade sequence, and the upgrade records of those with a proposal.
//  2. Run reopenUpgradingChannels once over all of them.
//  3. For each unfinished upgrade, check that the channel is OPEN with its other fields unchanged, the upgrade records are gone and the receipt has the upgrade sequence of that channel.
//  4. Check that the OPEN channel without a proposal and the CLOSED channel are stored as before and have no receipt.
func TestReopenUpgradingChannels(t *testing.T) {
	ibcKey := storetypes.NewKVStoreKey(ibcexported.StoreKey)
	ctx := testutil.DefaultContextWithKeys(
		map[string]*storetypes.KVStoreKey{ibcexported.StoreKey: ibcKey},
		nil, nil,
	)
	ibcStore := ctx.KVStore(ibcKey)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	channelBytes := func(state v10.State, upgradeSequence uint64) []byte {
		return cdc.MustMarshal(&v10.Channel{
			State:           state,
			Ordering:        v10.UNORDERED,
			Counterparty:    v10.Counterparty{PortId: "transfer", ChannelId: "channel-0"},
			ConnectionHops:  []string{"connection-0"},
			Version:         "ics20-1",
			UpgradeSequence: upgradeSequence,
		})
	}
	testCases := []struct {
		name            string
		channelID       string
		state           v10.State
		upgradeSequence uint64
		hasProposal     bool
		isCancelled     bool
	}{
		{"open after a finished upgrade", "channel-1", v10.OPEN, 3, false, false},
		{"open with a proposed upgrade", "channel-2", v10.OPEN, 4, true, true},
		{"flushing", "channel-3", v10.FLUSHING, 1, true, true},
		{"flush complete", "channel-4", v10.FLUSHCOMPLETE, 7, true, true},
		{"closed with a proposal left over", "channel-5", v10.CLOSED, 5, true, false},
	}
	for _, testCase := range testCases {
		ibcStore.Set(host.ChannelKey("transfer", testCase.channelID), channelBytes(testCase.state, testCase.upgradeSequence))
		if testCase.hasProposal {
			ibcStore.Set(v10.ChannelUpgradeKey("transfer", testCase.channelID), []byte("proposed upgrade"))
			ibcStore.Set(v10.ChannelCounterpartyUpgradeKey("transfer", testCase.channelID), []byte("counterparty upgrade"))
		}
	}

	require.NoError(t, reopenUpgradingChannels(
		ctx, rawChannelKeeper{store: ibcStore, cdc: cdc}, runtime.NewKVStoreService(ibcKey), discardLogger{},
	))

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			storedChannel := ibcStore.Get(host.ChannelKey("transfer", testCase.channelID))
			storedReceipt := ibcStore.Get(v10.ChannelUpgradeErrorKey("transfer", testCase.channelID))
			keepsProposal := testCase.hasProposal && !testCase.isCancelled
			require.Equal(t, keepsProposal, ibcStore.Has(v10.ChannelUpgradeKey("transfer", testCase.channelID)))
			require.Equal(t, keepsProposal, ibcStore.Has(v10.ChannelCounterpartyUpgradeKey("transfer", testCase.channelID)))
			if !testCase.isCancelled {
				require.Equal(t, channelBytes(testCase.state, testCase.upgradeSequence), storedChannel)
				require.Nil(t, storedReceipt)
				return
			}
			require.Equal(t, channelBytes(v10.OPEN, 0), storedChannel)
			require.Equal(t, cdc.MustMarshal(&v10.ErrorReceipt{
				Sequence: testCase.upgradeSequence,
				Message:  cancelledUpgradeMessage,
			}), storedReceipt)
		})
	}
}

// TestChannelMigrationHaltsOnFlushingAndGuardFixesIt runs the real ibc-go v11
// channel migration (migrations/v10.MigrateStore) over a channel that a
// counterparty can leave in FLUSHING. It aborts the migration - the v0.2.18
// chain halt. After reopenUpgradingChannels runs, the same migration succeeds.
func TestChannelMigrationHaltsOnFlushingAndGuardFixesIt(t *testing.T) {
	ibcKey := storetypes.NewKVStoreKey(ibcexported.StoreKey)
	ctx := testutil.DefaultContextWithKeys(
		map[string]*storetypes.KVStoreKey{ibcexported.StoreKey: ibcKey},
		nil, nil,
	)
	svc := runtime.NewKVStoreService(ibcKey)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	rawStore := runtime.KVStoreAdapter(svc.OpenKVStore(ctx))

	// A channel pushed into FLUSHING by a permissionless MsgChannelUpgradeTry.
	flushing := v10.Channel{
		State:          v10.FLUSHING,
		Ordering:       v10.UNORDERED,
		Counterparty:   v10.Counterparty{PortId: "transfer", ChannelId: "channel-0"},
		ConnectionHops: []string{"connection-0"},
		Version:        "ics20-1",
	}
	rawStore.Set(host.ChannelKey("transfer", "channel-7"), cdc.MustMarshal(&flushing))

	// The real v11 migration aborts: this is the halt at the upgrade height.
	err := v10.MigrateStore(ctx, svc, cdc, &recordingChannelKeeper{})
	require.ErrorContains(t, err, "FLUSHING or FLUSHCOMPLETE")

	// Run the guard exactly as the upgrade handler does, over the same store.
	require.NoError(t, reopenUpgradingChannels(ctx, rawChannelKeeper{store: rawStore, cdc: cdc}, svc, discardLogger{}))

	// The migration now completes and yields an OPEN channel.
	recorder := &recordingChannelKeeper{}
	require.NoError(t, v10.MigrateStore(ctx, svc, cdc, recorder))
	require.Equal(t, channeltypes.OPEN, recorder.saved["transfer/channel-7"].State)
	require.Equal(t, "ics20-1", recorder.saved["transfer/channel-7"].Version)
}

// --- legacy denom traces ---

// Traces a counterparty can store on v0.2.17 that the v11 transfer
// migration panics on.
var (
	// Received denomination "uatom/channel-1": the whole string parses as a
	// trace path and the base denomination is empty.
	emptyBaseTrace = traceKV{"transfer/channel-7/uatom/channel-1", ""}
	// Received denomination "!!/07-tendermint-0/uatom": v11 reads the client id
	// as a hop, and its port "!!" is not a valid identifier.
	badHopTrace = traceKV{"transfer/channel-7", "!!/07-tendermint-0/uatom"}
	// Received denomination "ab/pool-1/uatom": "pool-1" has the format of a
	// client id, but it is too short to be the channel of a hop.
	shortChannelTrace = traceKV{"transfer/channel-7", "ab/pool-1/uatom"}
	// Received denomination "foo/07-tendermint-0": v8 stores it as the base,
	// v11 reads it as a hop and is left with an empty base denomination.
	clientIDBaseTrace = traceKV{"transfer/channel-7", "foo/07-tendermint-0"}
	// An ordinary name can have this shape too: "pool-1" has the format of a
	// client id.
	ordinaryNameTrace = traceKV{"transfer/channel-7", "lp/pool-1"}
	// Received denomination "foo/client-1/bar/client-2": v11 reads both pairs as
	// hops, and again no base is left.
	twoPairsTrace = traceKV{"transfer/channel-7", "foo/client-1/bar/client-2"}
)

func TestDecodeLegacyDenomTrace(t *testing.T) {
	for _, c := range []traceKV{
		{"transfer/channel-0", "uatom"},
		{"", "ngonka"}, // no path
		emptyBaseTrace,
		badHopTrace,
		shortChannelTrace,
		clientIDBaseTrace,
		ordinaryNameTrace,
	} {
		path, base, err := decodeLegacyDenomTrace(encodeDenomTrace(c.path, c.base))
		require.NoErrorf(t, err, "path=%q base=%q", c.path, c.base)
		require.Equal(t, c.path, path)
		require.Equal(t, c.base, base)
	}

	// Unknown fields are skipped, as the generated Unmarshal does.
	bz := protowire.AppendTag(encodeDenomTrace("transfer/channel-0", "uatom"), 3, protowire.VarintType)
	bz = protowire.AppendVarint(bz, 7)
	path, base, err := decodeLegacyDenomTrace(bz)
	require.NoError(t, err)
	require.Equal(t, "transfer/channel-0", path)
	require.Equal(t, "uatom", base)

	// A truncated value or a wrong wire type for a known field does not decode.
	_, _, err = decodeLegacyDenomTrace([]byte{0x0a, 0x05, 'a'})
	require.Error(t, err)
	_, _, err = decodeLegacyDenomTrace(protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1))
	require.Error(t, err)
}

func TestCheckDenomTraceConverts(t *testing.T) {
	// Well-formed traces convert and are kept.
	require.NoError(t, checkDenomTraceConverts("transfer/channel-0", "uatom"))
	require.NoError(t, checkDenomTraceConverts("transfer/channel-0/transfer/channel-3", "uatom"))
	require.NoError(t, checkDenomTraceConverts("transfer/channel-0", "gamm/pool/1"))
	require.NoError(t, checkDenomTraceConverts("transfer/channel-0", "factory/foo/07-tendermint-0"))
	require.NoError(t, checkDenomTraceConverts("transfer/channel-0", "ab/07-tendermint-0/uatom"))
	require.NoError(t, checkDenomTraceConverts("", "ngonka"))

	// The migration also panics when a trace converts to another IBC denom.
	// v8 parses this hop itself and does not store such a trace.
	require.ErrorContains(t, checkDenomTraceConverts("", "customport/channel-0/uatom"), "IBC denom would change")

	// For the crafted traces the migration's own predicate fails, and the
	// guard reports them.
	for _, c := range []traceKV{emptyBaseTrace, badHopTrace, shortChannelTrace, clientIDBaseTrace, ordinaryNameTrace, twoPairsTrace} {
		full := legacyFullDenomPath(c.path, c.base)
		require.Errorf(t, transfertypes.ExtractDenomFromPath(full).Validate(), "migration must reject %q", full)
		require.Errorf(t, checkDenomTraceConverts(c.path, c.base), "guard must drop %q", full)
	}
}

// TestDropUnconvertibleDenomTraces writes well-formed and crafted traces into
// a real transfer store, runs the guard, and checks that only the traces the
// v11 migration cannot convert are removed.
func TestDropUnconvertibleDenomTraces(t *testing.T) {
	transferKey := storetypes.NewKVStoreKey(transfertypes.StoreKey)
	ctx := testutil.DefaultContextWithKeys(
		map[string]*storetypes.KVStoreKey{transfertypes.StoreKey: transferKey},
		nil, nil,
	)
	svc := runtime.NewKVStoreService(transferKey)
	denomStore := prefix.NewStore(runtime.KVStoreAdapter(svc.OpenKVStore(ctx)), transfertypes.DenomTraceKey)

	good := traceKV{"transfer/channel-0", "uatom"}
	for _, tr := range []traceKV{good, emptyBaseTrace, badHopTrace, shortChannelTrace, clientIDBaseTrace, ordinaryNameTrace, twoPairsTrace} {
		denomStore.Set(denomTraceHash(tr.path, tr.base), encodeDenomTrace(tr.path, tr.base))
	}
	// A value that does not decode must also be removed: the migration's
	// MustUnmarshal would panic on it.
	denomStore.Set(sha256sum("garbage"), []byte{0x0a, 0x05, 'a'})

	dropUnconvertibleDenomTraces(ctx, svc, discardLogger{})

	require.True(t, denomStore.Has(denomTraceHash(good.path, good.base)))
	require.False(t, denomStore.Has(denomTraceHash(emptyBaseTrace.path, emptyBaseTrace.base)))
	require.False(t, denomStore.Has(denomTraceHash(badHopTrace.path, badHopTrace.base)))
	require.False(t, denomStore.Has(denomTraceHash(shortChannelTrace.path, shortChannelTrace.base)))
	require.False(t, denomStore.Has(denomTraceHash(clientIDBaseTrace.path, clientIDBaseTrace.base)))
	require.False(t, denomStore.Has(denomTraceHash(ordinaryNameTrace.path, ordinaryNameTrace.base)))
	require.False(t, denomStore.Has(denomTraceHash(twoPairsTrace.path, twoPairsTrace.base)))
	require.False(t, denomStore.Has(sha256sum("garbage")))

	// Every trace left behind passes the migration's checks.
	iter := denomStore.Iterator(nil, nil)
	defer iter.Close()
	left := 0
	for ; iter.Valid(); iter.Next() {
		path, base, err := decodeLegacyDenomTrace(iter.Value())
		require.NoError(t, err)
		require.NoError(t, checkDenomTraceConverts(path, base))
		left++
	}
	require.Equal(t, 1, left)
}

// --- helpers ---

// emptyStoreService returns a store service backed by its own empty in-memory
// store, whatever context the handler runs with.
func emptyStoreService(storeKey string) corestore.KVStoreService {
	key := storetypes.NewKVStoreKey(storeKey)
	ctx := testutil.DefaultContextWithKeys(map[string]*storetypes.KVStoreKey{storeKey: key}, nil, nil)
	return fixedContextStoreService{ctx: ctx, service: runtime.NewKVStoreService(key)}
}

// fixedContextStoreService opens its store in a fixed context.
type fixedContextStoreService struct {
	ctx     sdk.Context
	service corestore.KVStoreService
}

func (s fixedContextStoreService) OpenKVStore(context.Context) corestore.KVStore {
	return s.service.OpenKVStore(s.ctx)
}

type traceKV struct{ path, base string }

// encodeDenomTrace builds the protobuf wire bytes of a legacy DenomTrace
// (field 1 = path, field 2 = base_denom) as the transfer keeper stores them.
// proto3 omits empty string fields.
func encodeDenomTrace(path, base string) []byte {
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

// denomTraceHash reproduces DenomTrace.Hash: sha256 of the full denom path,
// which is the store key the trace is written under.
func denomTraceHash(path, base string) []byte {
	return sha256sum(legacyFullDenomPath(path, base))
}

func sha256sum(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

// recordingChannelKeeper satisfies the v10 migration's ChannelKeeper interface
// and records the channels the migration writes.
type recordingChannelKeeper struct {
	saved map[string]channeltypes.Channel
}

func (r *recordingChannelKeeper) Logger(sdk.Context) log.Logger { return log.NewNopLogger() }

func (r *recordingChannelKeeper) SetChannel(_ sdk.Context, portID, channelID string, channel channeltypes.Channel) {
	if r.saved == nil {
		r.saved = map[string]channeltypes.Channel{}
	}
	r.saved[portID+"/"+channelID] = channel
}

// rawChannelKeeper adapts the raw IBC channel store to the ChannelKeeper
// interface the guard uses, so the production guard runs against a real store.
type rawChannelKeeper struct {
	store storetypes.KVStore
	cdc   codec.BinaryCodec
}

func (k rawChannelKeeper) GetAllChannels(sdk.Context) []channeltypes.IdentifiedChannel {
	var out []channeltypes.IdentifiedChannel
	iter := storetypes.KVStorePrefixIterator(k.store, []byte(host.KeyChannelEndPrefix))
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		var channel channeltypes.Channel
		k.cdc.MustUnmarshal(iter.Value(), &channel)
		portID, channelID := host.MustParseChannelPath(string(iter.Key()))
		out = append(out, channeltypes.IdentifiedChannel{
			State:          channel.State,
			Ordering:       channel.Ordering,
			Counterparty:   channel.Counterparty,
			ConnectionHops: channel.ConnectionHops,
			Version:        channel.Version,
			PortId:         portID,
			ChannelId:      channelID,
		})
	}
	return out
}

func (k rawChannelKeeper) SetChannel(_ sdk.Context, portID, channelID string, channel channeltypes.Channel) {
	k.store.Set(host.ChannelKey(portID, channelID), k.cdc.MustMarshal(&channel))
}
