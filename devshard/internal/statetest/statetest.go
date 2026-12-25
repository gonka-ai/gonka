// Package statetest provides test helpers for state.StateMachine without
// creating an import cycle through devshard/internal/testutil.
package statetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"common/chainoracle/blocks"
	"common/chainoracle/blocks/lightproof"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

// MustStateMachine creates a StateMachine backed by an in-memory store for tests.
func MustStateMachine(
	t *testing.T,
	escrowID string,
	config types.SessionConfig,
	group []types.SlotAssignment,
	balance uint64,
	userAddr string,
	verifier signing.Verifier,
	opts ...state.SMOption,
) *state.StateMachine {
	t.Helper()
	// Production sessions use the v7 tag and reject a start while the floor
	// is empty. Fixtures that are not about that rule stay on v6, and a
	// version passed in opts still wins.
	opts = append([]state.SMOption{state.WithStateRootAndProtocolVersion("v6")}, opts...)
	sm, err := state.NewStateMachine(
		escrowID, config, group, balance, userAddr, verifier,
		testutil.MustMemoryStore(t, escrowID, userAddr, config, group, balance),
		opts...,
	)
	require.NoError(t, err)
	return sm
}

func ArmRefusalDue(t *testing.T, sm *state.StateMachine, inferenceID uint64) {
	t.Helper()
	const startHeight = 1
	st := sm.ExportState()
	rec, ok := st.Inferences[inferenceID]
	require.True(t, ok)
	rec.StartedAtHeight = startHeight
	rec.StartedAtBlockHash = []byte{0x01}
	rec.StartedAtTimeMs = startHeight * testutil.HeightClockBlockMs
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	if floor == nil {
		floor = heightsync.NewFloorIndex()
	}
	due := uint64(startHeight + st.Config.RefusalTimeout)
	// Carry TimeMs so TimeoutDue (StoredAt-only under lock) is armed without a map row.
	floor.Observe(st.LatestNonce, []heightsync.FloorClaim{{
		Signer: 0, Height: due, Hash: []byte{0x02},
		TimeMs: int64(due) * testutil.HeightClockBlockMs,
	}})
	require.NoError(t, sm.RestoreStateWithFloor(st, floor))
	require.NoError(t, sm.TimeoutDue(inferenceID, types.TimeoutReason_TIMEOUT_REASON_REFUSED))
}

// SeedStartFloor commits a one-slot heartbeat and its signed acknowledgment.
// Both replicas apply the same proof before the first start at nonce 3.
func SeedStartFloor(t *testing.T, sm *state.StateMachine, header *blocks.Header, source lightproof.Source, signer signing.Signer) {
	t.Helper()
	blocks, cp, err := lightproof.Build(t.Context(), sm.MainnetCheckpoint(), header.Height, source)
	require.NoError(t, err)
	proof := &types.DevshardTx{Tx: &types.DevshardTx_MainnetHeight{MainnetHeight: &types.MsgMainnetHeight{Height: header.Height, TimeUnixNano: cp.Time.UnixNano(), LightBlocks: blocks}}}
	_, err = sm.ApplyLocal(1, []*types.DevshardTx{proof, {Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{SlotsNum: 1, Reason: string(heightsync.ReasonQuietSession)}}}})
	require.NoError(t, err)
	ack := &types.MsgHeightAck{SlotId: 0, RefNonce: 1, ObservedHeight: uint64(header.Height), ObservedBlockHash: header.BlockHash, ObservedTimeMs: header.Time.UnixMilli(), SyncState: types.SyncState_SYNCED, PeerSeen: []byte{1}}
	require.NoError(t, heightsync.SignAck(signer, ack))
	repeat := &types.DevshardTx{Tx: &types.DevshardTx_MainnetHeight{MainnetHeight: &types.MsgMainnetHeight{Height: header.Height, TimeUnixNano: cp.Time.UnixNano()}}}
	_, err = sm.ApplyLocal(2, []*types.DevshardTx{repeat, {Tx: &types.DevshardTx_HeightAck{HeightAck: ack}}})
	require.NoError(t, err)
}

func StartAt(header *blocks.Header) *types.DevshardTx {
	tx := testutil.StartTxVersioned(3, "v7")
	start := tx.GetStartInference()
	start.ObservedHeight, start.ObservedBlockHash, start.ObservedTimeMs = uint64(header.Height), header.BlockHash, header.Time.UnixMilli()
	return tx
}

// StartFloorPair produces a heartbeat and the signed acknowledgment for
// the following diff. Include both in the journal before the first v7 start.
func StartFloorPair(t *testing.T, header *blocks.Header, signer signing.Signer, slots uint64) (*types.DevshardTx, *types.DevshardTx) {
	t.Helper()
	hb := &types.MsgHeartbeat{SlotsNum: slots, Reason: string(heightsync.ReasonQuietSession)}
	ack := &types.MsgHeightAck{SlotId: 0, RefNonce: 1, ObservedHeight: uint64(header.Height), ObservedBlockHash: header.BlockHash, ObservedTimeMs: header.Time.UnixMilli(), SyncState: types.SyncState_SYNCED, PeerSeen: []byte{1}}
	require.NoError(t, heightsync.SignAck(signer, ack))
	return &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: hb}}, &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}}
}

func StartAtNonce(header *blocks.Header, nonce uint64) *types.DevshardTx {
	tx := StartAt(header)
	tx.GetStartInference().InferenceId = nonce
	return tx
}
