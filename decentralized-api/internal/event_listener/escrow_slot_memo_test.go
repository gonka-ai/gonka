package event_listener

import (
	"strconv"
	"testing"

	"decentralized-api/apiconfig"

	abcitypes "github.com/cometbft/cometbft/abci/types"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/stretchr/testify/require"
)

func settledBlock(id string) *coretypes.ResultBlockResults {
	return &coretypes.ResultBlockResults{TxsResults: []*abcitypes.ExecTxResult{
		{Events: []abcitypes.Event{abciEvent(escrowSettledEvent, "", "escrow_id", id)}},
	}}
}

func TestHostEventFeed_SettledReusesMembershipFromCreated(t *testing.T) {
	for _, ours := range []bool{true, false} {
		escrow := &scriptEscrow{ours: map[string]bool{"5": ours}}
		rpc := newFeedRPC()
		rpc.results[4] = escrowBlock(5)
		rpc.results[5] = settledBlock("5")
		rpc.results[6] = settledBlock("5")
		f, _, ring := newTestFeed(t, rpc, defaultEpochs(), escrow)
		f.emitted.Store(3)

		f.bo.updateStatus(5, true)
		f.walk(t.Context())
		require.Equal(t, int32(1), escrow.calls["5"], "settle must not re-query slots fixed at create")
		want := []apiconfig.HostEventKind{apiconfig.HostEventKindBlock, apiconfig.HostEventKindBlock}
		if ours {
			want = []apiconfig.HostEventKind{
				apiconfig.HostEventKindEscrowCreated, apiconfig.HostEventKindBlock,
				apiconfig.HostEventKindEscrowSettled, apiconfig.HostEventKindBlock,
			}
		}
		require.Equal(t, want, kindsOf(ringEvents(t, ring)))

		// The memo is consumed: a repeated settle falls back to the chain.
		f.bo.updateStatus(6, true)
		f.walk(t.Context())
		require.Equal(t, int32(2), escrow.calls["5"])
	}
}

func TestHostEventFeed_UnresolvedMembershipIsNotMemoized(t *testing.T) {
	escrow := &scriptEscrow{ours: map[string]bool{"9": false}, resolved: map[string]bool{"9": false}}
	rpc := newFeedRPC()
	rpc.results[4] = escrowBlock(9)
	rpc.results[5] = settledBlock("9")
	f, _, _ := newTestFeed(t, rpc, defaultEpochs(), escrow)
	f.emitted.Store(3)
	f.bo.updateStatus(4, true)
	f.walk(t.Context())
	escrow.resolved["9"] = true
	f.bo.updateStatus(5, true)
	f.walk(t.Context())
	require.Equal(t, int32(2), escrow.calls["9"])
}

func TestEscrowSlotMemo_Bounded(t *testing.T) {
	var m escrowSlotMemo
	for i := 0; i < escrowSlotMemoCap+10; i++ {
		m.put(strconv.Itoa(i), true)
	}
	require.Len(t, m.holds, escrowSlotMemoCap)
	_, ok := m.take("0")
	require.False(t, ok)
	_, ok = m.take(strconv.Itoa(escrowSlotMemoCap + 9))
	require.True(t, ok)
}
