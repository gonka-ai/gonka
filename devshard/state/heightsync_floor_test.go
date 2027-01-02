package state

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func newFloorTestSM(t *testing.T, hosts []*signing.Secp256k1Signer, user *signing.Secp256k1Signer) *StateMachine {
	t.Helper()
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	sm, err := NewStateMachine("escrow-1", config, group, 1_000_000, user.Address(),
		signing.NewSecp256k1Verifier(),
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 1_000_000))
	require.NoError(t, err)
	return sm
}

func fourHosts(t *testing.T) []*signing.Secp256k1Signer {
	t.Helper()
	return []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
}

func TestHeightSyncFloor_HostClaimSetsLogicalTimeAtAnyDistance(t *testing.T) {
	hosts := fourHosts(t)
	sm, user := newTestSM(t, hosts, 1_000_000)
	src := newHeaderTimes()
	src.set(250, time.Hour)
	src.set(math.MaxUint64/2, 2*time.Hour)
	sm.headerTimes = src
	apply := func(nonce uint64, txs ...*types.DevshardTx) error {
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
		return err
	}
	good, far := []byte{0x02, 0x50}, []byte{0xff, 0xff}

	require.NoError(t, apply(1, divHeartbeatTx(0, nil)))
	require.NoError(t, apply(2,
		divAckTx(t, hosts[1], 1, 1, 1, 250, good, types.SyncState_SYNCED),
	), "the first host ack seeds F")
	require.NoError(t, apply(3,
		divAckTx(t, hosts[0], 1, 1, 0, math.MaxUint64/2, far, types.SyncState_SYNCED),
	))

	floor, hash, known := sm.HeightSyncFloorAsOf(4)
	require.True(t, known)
	require.Equal(t, uint64(math.MaxUint64/2), floor)
	require.Equal(t, far, hash)
	require.Empty(t, sm.HeightSyncMarks(),
		"distance is not evidence on this plane; the envelope that carried it is where it is judged")

	require.Equal(t, types.PhaseActive, sm.SnapshotState().Phase)
}

func TestHeightSyncFloor_PoisonedLowFloorIsRepairedByAnHonestHost(t *testing.T) {
	hosts := fourHosts(t)
	sm, user := newTestSM(t, hosts, 1_000_000)
	apply := func(nonce uint64, txs ...*types.DevshardTx) error {
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
		return err
	}
	genesis, live := []byte{0x00, 0x01}, []byte{0x27, 0x10}

	require.NoError(t, apply(1, divHeartbeatTx(0, nil)))
	require.NoError(t, apply(2, divAckTx(t, hosts[0], 1, 1, 0, 1, genesis, types.SyncState_SYNCED)))
	floor, _, _ := sm.HeightSyncFloorAsOf(3)
	require.Equal(t, uint64(1), floor)

	require.NoError(t, apply(3, divHeartbeatTx(1, genesis)), "the user carries F while it is wrong")
	require.NoError(t, apply(4, divAckTx(t, hosts[1], 2, 3, 1, 10_000, live, types.SyncState_SYNCED)))

	floor, hash, _ := sm.HeightSyncFloorAsOf(5)
	require.Equal(t, uint64(10_000), floor, "one honest host repairs the escrow's clock, alone")
	require.Equal(t, live, hash)
	require.Equal(t, types.PhaseActive, sm.SnapshotState().Phase)
}

func TestHeightSyncFloor_ReorgReturnsToTheLiveBranch(t *testing.T) {
	hosts := fourHosts(t)
	sm, user := newTestSM(t, hosts, 1_000_000)
	apply := func(nonce uint64, txs ...*types.DevshardTx) error {
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
		return err
	}
	dead, live := []byte{0xde, 0xad}, []byte{0x11, 0xfe}

	require.NoError(t, apply(1, divHeartbeatTx(250, dead)))
	acks := make([]*types.DevshardTx, 0, len(hosts))
	for i := range hosts {
		acks = append(acks, divAckTx(t, hosts[i], 1, 1, uint32(i), 250, dead, types.SyncState_SYNCED))
	}
	require.NoError(t, apply(2, acks...))
	floor, hash, _ := sm.HeightSyncFloorAsOf(3)
	require.Equal(t, uint64(250), floor)
	require.Equal(t, dead, hash)

	require.NoError(t, apply(3, divHeartbeatTx(250, dead)))
	acks = acks[:0]
	for i := range hosts {
		acks = append(acks, divAckTx(t, hosts[i], 2, 3, uint32(i), 250, dead, types.SyncState_CATCHING_UP))
	}
	require.NoError(t, apply(4, acks...), "a roster on a shorter branch must not wedge the escrow")
	require.Empty(t, sm.HeightSyncMarks(),
		"following a reorg is not misbehaviour; the stale pair is settled by L6 against its author")

	require.NoError(t, apply(5, divHeartbeatTx(250, dead)))
	acks = acks[:0]
	for i := range hosts {
		acks = append(acks, divAckTx(t, hosts[i], 3, 5, uint32(i), 260, live, types.SyncState_SYNCED))
	}
	require.NoError(t, apply(6, acks...))

	floor, hash, known := sm.HeightSyncFloorAsOf(7)
	require.True(t, known)
	require.Equal(t, uint64(260), floor)
	require.Equal(t, live, hash, "the escrow stamps the live branch again, with no new session")
	require.Equal(t, types.PhaseActive, sm.SnapshotState().Phase)
}

func TestHeightSyncFloor_AdmissionRefusalCannotSplitTheFloor(t *testing.T) {
	hosts := fourHosts(t)
	user := testutil.MustGenerateKey(t)
	edge := newFloorTestSM(t, hosts, user)
	replay := newFloorTestSM(t, hosts, user)

	good := []byte{0x02, 0x50}
	hb := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{divHeartbeatTx(250, good)})
	ackTxs := make([]*types.DevshardTx, 0, len(hosts))
	for i := range hosts {
		ackTxs = append(ackTxs, divAckTx(t, hosts[i], 1, 1, uint32(i), 250, good, types.SyncState_SYNCED))
	}
	ackDiff := testutil.SignDiff(t, user, "escrow-1", 2, ackTxs)

	edgeMarks := heightsync.CheckEnvelopeBinding(heightsync.LogPlaneInput{
		Nonce: 2,
		Txs:   ackDiff.Txs,
		Sec: &heightsync.HeightSyncSection{
			ProofType:           heightsync.AnchorProofType,
			MainnetHeight:       250,
			MainnetBlockHashHex: "0250",
			Direction:           "response",
		},
		LocalAligned: 50_000,
	}, heightsync.DefaultHeartbeatConfig())
	require.NotEmpty(t, edgeMarks, "fixture must actually exercise an admission-time refusal")

	for _, sm := range []*StateMachine{edge, replay} {
		_, err := sm.ApplyDiff(hb)
		require.NoError(t, err)
		_, err = sm.ApplyDiff(ackDiff)
		require.NoError(t, err)
	}

	for _, m := range []uint64{1, 2, 3, 4} {
		wantH, wantHash, wantKnown := edge.HeightSyncFloorAsOf(m)
		gotH, gotHash, gotKnown := replay.HeightSyncFloorAsOf(m)
		require.Equalf(t, wantH, gotH, "F(%d) must not depend on which path the diff arrived by", m)
		require.Equal(t, wantHash, gotHash)
		require.Equal(t, wantKnown, gotKnown)
	}
	require.Equal(t, edge.HeightSyncMarks(), replay.HeightSyncMarks(),
		"an admission decision is local evidence: it must not enter consensus state")

	low := testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{
		divHeartbeatTx(5, []byte{0x00, 0x05}),
	})
	_, edgeErr := edge.ApplyDiff(low)
	_, replayErr := replay.ApplyDiff(low)
	require.ErrorIs(t, edgeErr, heightsync.ErrHeightRegression)
	require.ErrorIs(t, replayErr, heightsync.ErrHeightRegression)
	require.Equal(t, edge.LatestNonce(), replay.LatestNonce())
}

func TestHeightSyncFloor_SequencerHeartbeatDoesNotRaise(t *testing.T) {
	hosts := fourHosts(t)
	user := testutil.MustGenerateKey(t)
	applySM := newFloorTestSM(t, hosts, user)
	gossipSM := newFloorTestSM(t, hosts, user)
	hash := []byte{0xaa}

	for _, sm := range []*StateMachine{applySM, gossipSM} {
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
			divHeartbeatTx(100, hash),
		}))
		require.NoError(t, err)
		_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{
			divAckTx(t, hosts[0], 1, 1, 0, 100, hash, types.SyncState_SYNCED),
		}))
		require.NoError(t, err)
		_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{
			divHeartbeatTx(180, hash),
		}))
		require.NoError(t, err)
		_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{
			divStartTx(4, 180, hash),
		}))
		require.ErrorIs(t, err, types.ErrStampNotFloor, "a start must carry exactly F")
	}

	for _, sm := range []*StateMachine{applySM, gossipSM} {
		floor, _, known := sm.HeightSyncFloorAsOf(4)
		require.True(t, known)
		require.Equal(t, uint64(100), floor, "a heartbeat above F must not raise")

		marks := sm.HeightSyncMarks()
		require.Len(t, marks, 1, "the heartbeat invented a height")
		require.Equal(t, heightsync.MarkHeightUnbacked, marks[0].Kind)
		require.Equal(t, uint64(3), marks[0].Nonce)
	}

	_, err := applySM.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{
		divAckTx(t, hosts[1], 2, 3, 1, 180, hash, types.SyncState_SYNCED),
	}))
	require.NoError(t, err)
	floor, _, _ := applySM.HeightSyncFloorAsOf(5)
	require.Equal(t, uint64(180), floor, "a host ack at that H does raise")
}
