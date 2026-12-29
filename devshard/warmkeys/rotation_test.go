package warmkeys

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/bridge"
	"devshard/signing"
	"devshard/types"
)

type chainLog struct {
	bridge.WarmKeyLogFetcher
	entries []bridge.WarmKeyEntry
	through int64
}

func (s chainLog) FetchWarmKeyLogWithHeight(context.Context, string) ([]bridge.WarmKeyEntry, int64, error) {
	return s.entries, s.through, nil
}
func key(t *testing.T) *signing.Secp256k1Signer {
	t.Helper()
	s, err := signing.GenerateKey()
	require.NoError(t, err)
	return s
}

func TestRotateAndReplayFromLaterChainState(t *testing.T) {
	cold, old, next := key(t), key(t), key(t)
	group := []types.SlotAssignment{{SlotID: 0, ValidatorAddress: cold.Address()}}
	at := time.Unix(100, 123)
	entries := []bridge.WarmKeyEntry{
		{ID: 1, Granter: cold.Address(), Grantee: old.Address(), GrantedAtHeight: 10, RevokedAtHeight: 12, End: "REVOKED"},
		{ID: 2, Granter: cold.Address(), Grantee: next.Address(), GrantedAtHeight: 11, RevokedAtHeight: 13, End: "REPLACED"},
		{ID: 3, Granter: cold.Address(), Grantee: next.Address(), GrantedAtHeight: 13, ExpiresAtUnix: at.Add(3 * time.Second).UnixNano()},
	}
	source := bridge.NewWarmKeyLogCopy(chainLog{entries: entries, through: 20}, time.Minute)
	var history signing.WarmKeyHistory
	var journal [][]byte
	verifier := signing.NewSecp256k1Verifier()
	for i, tc := range []struct {
		allowOld, allowNext bool
		changes             int
	}{{true, false, 1}, {true, true, 1}, {false, true, 1}, {false, true, 2}, {false, false, 1}} {
		nonce := uint64(i + 1)
		v, err := At(source, "escrow", group, nonce, 10+int64(i), at.Add(time.Duration(i)*time.Second))
		require.NoError(t, err)
		txs, err := v.Plan(history)
		require.NoError(t, err)
		require.Len(t, txs, tc.changes)
		if i == 2 {
			require.False(t, v.Actors(history).Allows(0, old.Address()), "omitting the revoke does not keep a grant valid")
		}
		if i == 3 {
			require.Equal(t, uint64(2), txs[0].GetWarmKeyRevoke().GetGrantId())
			require.Equal(t, uint64(3), txs[1].GetWarmKeyBind().GetGrantId())
		}
		wire, err := types.CanonicalSignedBytes(&types.DiffContent{Nonce: nonce, EscrowId: "escrow", Txs: txs})
		require.NoError(t, err)
		journal = append(journal, wire)
		history, err = v.Apply(history, txs, verifier)
		require.NoError(t, err)
		actors := v.Actors(history)
		if i == 1 {
			require.Equal(t, []uint32{0}, v.SigningSlots(history, cold.Address(), old.Address()))
			require.Equal(t, []uint32{0}, v.SigningSlots(history, cold.Address(), next.Address()))
		}
		if i == 2 {
			require.Empty(t, v.SigningSlots(history, cold.Address(), old.Address()))
			require.Equal(t, []uint32{0}, v.SigningSlots(history, cold.Address(), next.Address()))
		}
		require.True(t, actors.Allows(0, cold.Address()))
		for _, check := range []struct {
			s       signing.Signer
			allowed bool
		}{{old, tc.allowOld}, {next, tc.allowNext}} {
			sig, err := check.s.Sign(wire)
			require.NoError(t, err)
			recovered, err := verifier.RecoverAddress(wire, sig)
			require.NoError(t, err)
			require.Equal(t, check.allowed, actors.Allows(0, recovered), "nonce %d", nonce)
		}
	}

	// A recovering host has never seen the events. Its first query sees the
	// old grant already revoked and the second one replaced.
	restored := bridge.NewWarmKeyLogCopy(chainLog{entries: entries, through: 30}, time.Minute)
	var replay signing.WarmKeyHistory
	for i, wire := range journal {
		var diff types.DiffContent
		require.NoError(t, proto.Unmarshal(wire, &diff))
		v, err := At(restored, diff.EscrowId, group, diff.Nonce, 10+int64(i), at.Add(time.Duration(i)*time.Second))
		require.NoError(t, err)
		replay, err = v.Apply(replay, diff.Txs, verifier)
		require.NoError(t, err)
		require.Equal(t, i < 2, v.Actors(replay).Allows(0, old.Address()))
	}
	require.Equal(t, history, replay)
}

func TestLiveRevokeRequiresConsentForExactBinding(t *testing.T) {
	cold, warm, other := key(t), key(t), key(t)
	group := []types.SlotAssignment{{SlotID: 0, ValidatorAddress: cold.Address()}, {SlotID: 1, ValidatorAddress: cold.Address()}}
	log := chainLog{entries: []bridge.WarmKeyEntry{{ID: 1, Granter: cold.Address(), Grantee: warm.Address(), GrantedAtHeight: 8}}, through: 11}
	src := bridge.NewWarmKeyLogCopy(log, time.Minute)
	v, err := At(src, "E", group, 2, 10, time.Unix(50, 0))
	require.NoError(t, err)
	first, err := v.Plan(nil)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.Equal(t, uint32(0), first[0].GetWarmKeyBind().SlotId)
	verifier := signing.NewSecp256k1Verifier()
	before, err := v.Apply(nil, first, verifier)
	require.NoError(t, err)
	v, err = At(src, "E", group, 3, 11, time.Unix(51, 0))
	require.NoError(t, err)
	revoke := &types.MsgWarmKeyRevoke{Address: warm.Address(), GrantId: 1}
	tx := &types.DevshardTx{Tx: &types.DevshardTx_WarmKeyRevoke{WarmKeyRevoke: revoke}}
	for _, tc := range []struct {
		signer signing.Signer
		escrow string
		slot   uint32
		id     uint64
		valid  bool
	}{
		{nil, "E", 0, 1, false}, {other, "E", 0, 1, false}, {cold, "wrong", 0, 1, false},
		{warm, "E", 1, 1, false}, {warm, "E", 0, 2, false}, {cold, "E", 0, 1, true}, {warm, "E", 0, 1, true},
	} {
		data, err := types.WarmKeyRevokeSignBytes(tc.escrow, &types.MsgWarmKeyRevoke{SlotId: tc.slot, GrantId: tc.id, Address: warm.Address()})
		require.NoError(t, err)
		if tc.signer != nil {
			revoke.ParticipantSig, err = tc.signer.Sign(data)
			require.NoError(t, err)
		}
		after, err := v.Apply(before, []*types.DevshardTx{tx}, verifier)
		require.True(t, v.Actors(before).Allows(0, warm.Address()))
		if !tc.valid {
			require.Error(t, err)
			require.Nil(t, after)
			continue
		}
		require.NoError(t, err)
		require.False(t, v.Actors(after).Allows(0, warm.Address()), "sibling cannot undo slot revoke")
		require.True(t, v.Actors(after).Allows(1, warm.Address()))
		require.Equal(t, []uint32{1}, v.SigningSlots(after, cold.Address(), warm.Address()))
		require.Equal(t, []uint32{0, 1}, v.SigningSlots(after, cold.Address(), cold.Address()))
		require.Empty(t, v.SigningSlots(after, other.Address(), warm.Address()))
		plan, err := v.Plan(after)
		require.NoError(t, err)
		require.Empty(t, plan, "a live grant cannot undo signed consent")
		partial, err := v.Apply(before, []*types.DevshardTx{tx, first[0]}, verifier)
		require.ErrorIs(t, err, signing.ErrWarmKeyGrant)
		require.Nil(t, partial)
		require.True(t, v.Actors(before).Allows(0, warm.Address()))
	}
	_, err = At(src, "E", group, 4, 12, time.Unix(52, 0))
	require.ErrorIs(t, err, bridge.ErrWarmKeyViewBehind)
}

func TestSlotHistoryLimitStillAllowsRevocation(t *testing.T) {
	cold := key(t).Address()
	group := []types.SlotAssignment{{SlotID: 0, ValidatorAddress: cold}}
	var entries []bridge.WarmKeyEntry
	for i := 1; i <= signing.MaxBindingsPerSlot+1; i++ {
		entries = append(entries, bridge.WarmKeyEntry{ID: uint64(i), Granter: cold, Grantee: fmt.Sprintf("warm-%d", i), GrantedAtHeight: 1})
	}
	entries[0].RevokedAtHeight = 2
	source := bridge.NewWarmKeyLogCopy(chainLog{entries: entries, through: 2}, time.Minute)
	v, err := At(source, "escrow", group, 1, 1, time.Unix(1, 0))
	require.NoError(t, err)
	changes, err := v.Plan(nil)
	require.NoError(t, err)
	require.Len(t, changes, signing.MaxBindingsPerSlot)
	history, err := v.Apply(nil, changes, nil)
	require.NoError(t, err)
	v, err = At(source, "escrow", group, 2, 2, time.Unix(2, 0))
	require.NoError(t, err)
	changes, err = v.Plan(history)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.NotNil(t, changes[0].GetWarmKeyRevoke())
	history, err = v.Apply(history, changes, nil)
	require.NoError(t, err)
	require.ErrorIs(t, history.Bind(0, "later", 3, 999), signing.ErrWarmKeyLimit)
}

type partialLog struct {
	offline, warm string
	reads         map[string]int
}

func (l partialLog) WarmKeyLogAtHeight(cold string, height int64) (map[uint64]bridge.WarmKeyEntry, error) {
	l.reads[cold]++
	if cold == l.offline {
		return nil, bridge.ErrWarmKeyViewBehind
	}
	return map[uint64]bridge.WarmKeyEntry{1: {ID: 1, Granter: cold, Grantee: l.warm, GrantedAtHeight: height}}, nil
}

func TestPlanAtSkipsEverySlotOfUnavailableParticipant(t *testing.T) {
	offline, healthy := key(t).Address(), key(t).Address()
	src := partialLog{offline: offline, warm: key(t).Address(), reads: map[string]int{}}
	group := []types.SlotAssignment{
		{SlotID: 0, ValidatorAddress: offline},
		{SlotID: 1, ValidatorAddress: healthy},
		{SlotID: 2, ValidatorAddress: offline},
	}
	history := make(signing.WarmKeyHistory)
	require.NoError(t, history.Bind(2, key(t).Address(), 1, 1))
	at := time.Unix(100, 0)
	changes, unavailable, err := PlanAt(src, "escrow", group, 2, 10, at, history)
	require.NoError(t, err)
	require.Equal(t, map[string]int{offline: 1, healthy: 1}, src.reads)
	require.Len(t, unavailable, 1)
	require.ErrorIs(t, unavailable[offline], bridge.ErrWarmKeyViewBehind)
	require.Len(t, changes, 1)
	require.Equal(t, uint32(1), changes[0].GetWarmKeyBind().SlotId)
	require.Equal(t, src.warm, changes[0].GetWarmKeyBind().Address)

	// A partial view is only safe for proposal discovery.
	_, err = At(src, "escrow", group, 2, 10, at)
	require.ErrorIs(t, err, bridge.ErrWarmKeyViewBehind)
}
