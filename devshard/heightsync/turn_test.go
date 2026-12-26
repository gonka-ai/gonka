package heightsync

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Ask whether the window of a turn whose request height plus the ack deadline passes the uint64 bound has closed at the bound.
//  2. Assert it is open, while an ordinary passed deadline still closes one.
func TestAckDeadlineSaturatesAtTheUint64Bound(t *testing.T) {
	tracker := NewTurnTracker(4, 0, HeartbeatConfig{AckDeadlineBlocks: 4})

	require.False(t, tracker.windowClosed(&SyncTurnRecord{HReq: math.MaxUint64 - 1}, math.MaxUint64))
	require.True(t, tracker.windowClosed(&SyncTurnRecord{HReq: math.MaxUint64 - 10}, math.MaxUint64-5))
}

// Test flow:
//  1. Index a heartbeat whose request span would pass the uint64 bound, followed by one on the bound.
//  2. Assert the second belongs to the first turn.
func TestTurnIndexSpanSaturatesAtTheUint64Bound(t *testing.T) {
	heartbeat := &types.MsgHeartbeat{SlotsNum: 8}

	index := newTurnIndex([]heartbeatRef{{nonce: math.MaxUint64 - 2, hb: heartbeat}, {nonce: math.MaxUint64, hb: heartbeat}}, LogPlaneState{})

	require.Equal(t, uint64(math.MaxUint64-2), index.byHeartbeat[math.MaxUint64])
}
