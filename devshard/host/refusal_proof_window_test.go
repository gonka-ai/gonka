package host

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"
)

type proofWindowEvidence struct {
	dueEvidence
	closed bool
}

func (e proofWindowEvidence) RefusalProofClosed(uint64) bool { return e.closed }

// heldPeer holds every executor call open until the caller's deadline.
type heldPeer struct {
	progressPeer
	calls atomic.Int32
}

func (p *heldPeer) SessionHead(ctx context.Context) (uint64, []byte, error) {
	p.calls.Add(1)
	<-ctx.Done()
	return 0, nil, ctx.Err()
}

func (p *heldPeer) ChallengeReceipt(ctx context.Context, _ uint64, _ *InferencePayload, _ []types.Diff) ([]byte, []*types.DevshardTx, error) {
	p.calls.Add(1)
	<-ctx.Done()
	return nil, nil, ctx.Err()
}

func runHeld(t *testing.T, closed bool, mempool []*types.DevshardTx, g evidenceGroup) (*heldPeer, bool, error) {
	t.Helper()
	st := progressState(2)
	peer := &heldPeer{}
	journal := &progressJournal{diffs: progressDiffs(2, bytes.Repeat([]byte{1}, 32))}
	ev := proofWindowEvidence{dueEvidence: dueEvidence{inner: g.sm}, closed: closed}
	accept, err := VerifyRefusedProgress(context.Background(), st, 1, st.Inferences[1], testPayload(), mempool,
		peer, nil, ev, peer, journal, 50*time.Millisecond, 200*time.Millisecond, progressUnreachable)
	return peer, accept, err
}

// While the proof window is open, an executor that accepts SessionHead and never answers is absent, so the verifier votes yes on that read.
func TestRefusalProofWindowOpenSilentExecutorVotesYes(t *testing.T) {
	peer, accept, err := runHeld(t, false, nil, newEvidenceGroup(t))
	require.NoError(t, err)
	require.True(t, accept)
	require.Equal(t, int32(1), peer.calls.Load())
}

// Past the proof window the verifier votes without calling the executor.
func TestRefusalProofWindowClosedAcceptsWithoutExecutorCall(t *testing.T) {
	peer, accept, err := runHeld(t, true, nil, newEvidenceGroup(t))
	require.NoError(t, err)
	require.True(t, accept)
	require.Zero(t, peer.calls.Load())
}

func TestRefusalProofWindowClosedRejectsUnbindableFirstPage(t *testing.T) {
	st := progressState(2)
	diffs := progressDiffs(2, bytes.Repeat([]byte{1}, 32))
	diffs[0].Txs = nil
	peer := &heldPeer{}
	ev := proofWindowEvidence{dueEvidence: dueEvidence{inner: newEvidenceGroup(t).sm}, closed: true}
	accept, err := VerifyRefusedProgress(context.Background(), st, 1, st.Inferences[1], testPayload(), nil,
		peer, nil, ev, peer, &progressJournal{diffs: diffs}, 50*time.Millisecond, 200*time.Millisecond, progressUnreachable)
	require.NoError(t, err)
	require.False(t, accept)
	require.Zero(t, peer.calls.Load())

	st.HostStats = map[uint32]*types.HostStats{st.Inferences[1].ExecutorSlot: {Finished: 1, Cost: 10}}
	accept, err = VerifyRefusedProgress(context.Background(), st, 1, st.Inferences[1], testPayload(), nil,
		peer, nil, ev, peer, &progressJournal{diffs: diffs}, 50*time.Millisecond, 200*time.Millisecond, progressUnreachable)
	require.NoError(t, err)
	require.True(t, accept)
	require.Zero(t, peer.calls.Load())
}

// A receipt the verifier already holds still rejects past the window.
func TestRefusalProofWindowClosedStillRejectsOnHeldReceipt(t *testing.T) {
	g := newEvidenceGroup(t)
	st := progressState(2)
	confirm, _ := signedConfirm(t, g.signers[1], st.EscrowID, st, 1, 2000)
	peer, accept, err := runHeld(t, true, []*types.DevshardTx{confirm}, g)
	require.NoError(t, err)
	require.False(t, accept)
	require.Zero(t, peer.calls.Load())
}

// The single-challenge path skips the executor the same way.
func TestRefusalProofWindowClosedSkipsSingleChallenge(t *testing.T) {
	st := stateWithPendingFull(1, 1)
	executor := &mockExecutorClient{challengeReceipt: []byte("receipt-sig")}
	ev := proofWindowEvidence{dueEvidence: dueEvidence{inner: newEvidenceGroup(t).sm}, closed: true}
	accept, err := VerifyRefusedTimeout(context.Background(), st, 1, st.Inferences[1], testPayload(), nil, executor, nil, ev)
	require.NoError(t, err)
	require.True(t, accept)
	require.Empty(t, executor.challengePages)
}

// The window closes at start + RefusalTimeout + RefusalProofWindowSeconds of
// floor block time, and only for a pending record.
func TestStateRefusalProofClosesOnFloorTime(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	config.RefusalTimeout = 1
	anchorAt := time.Unix(1_800_000_000, 0)
	window := time.Second + types.RefusalProofWindowSeconds*time.Second
	stampedAt := map[uint64]time.Time{100: anchorAt, 200: anchorAt.Add(window - time.Second), 300: anchorAt.Add(window)}
	chain := newHeaderChain()
	chain.add(100, []byte{0xaa}, anchorAt)
	chain.add(200, []byte{0xbb}, anchorAt.Add(window-time.Second))
	chain.add(300, []byte{0xcc}, anchorAt.Add(window))
	sm, err := state.NewStateMachine("escrow-1", config, group, 1_000_000, user.Address(), signing.NewSecp256k1Verifier(),
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 1_000_000),
		state.WithHeaderTimes(headertime.New(headertime.WithFiller(headertime.OracleFiller(chain, headertime.OriginChain, false)))))
	require.NoError(t, err)
	h, err := NewHost(sm, hosts[0], stub.NewInferenceEngine(), "escrow-1", group, nil, WithChainOracle(chain))
	require.NoError(t, err)

	heartbeat := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(len(hosts)), Reason: string(heightsync.ReasonQuietSession),
	}}}
	ack := func(ref, height uint64, blockHash []byte) *types.DevshardTx {
		msg := &types.MsgHeightAck{RefNonce: ref, SlotId: 2, ObservedHeight: height, ObservedBlockHash: blockHash,
			SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
			ObservedTimeMs: stampedAt[height].UnixMilli()}
		require.NoError(t, heightsync.SignAck(hosts[2], msg))
		return &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: msg}}
	}
	const id uint64 = 4
	start := testutil.StartTx(id)
	start.GetStartInference().ObservedHeight = 100
	start.GetStartInference().ObservedBlockHash = []byte{0xaa}
	start.GetStartInference().ObservedTimeMs = anchorAt.UnixMilli()
	apply := func(nonce uint64, txs ...*types.DevshardTx) {
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
		require.NoError(t, err)
	}
	apply(1, heartbeat)
	apply(2, ack(1, 100, []byte{0xaa}))
	apply(3, heartbeat)
	apply(4, start)
	require.False(t, h.RefusalProofClosed(id), "not due yet")

	apply(5, heartbeat)
	apply(6, ack(5, 200, []byte{0xbb}))
	require.NoError(t, h.TimeoutDue(id, types.TimeoutReason_TIMEOUT_REASON_REFUSED))
	require.False(t, h.RefusalProofClosed(id), "due, but one second of the proof window is left")

	apply(7, heartbeat)
	apply(8, ack(7, 300, []byte{0xcc}))
	require.True(t, h.RefusalProofClosed(id))
	require.False(t, h.RefusalProofClosed(id+1), "unknown inference")
}
