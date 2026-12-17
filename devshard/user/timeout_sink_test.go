package user

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

type sinkEvent struct {
	name   string
	nonce  uint64
	markMs int64
	floor  int64
	kind   types.TimeoutReason
}

type recordingSink struct {
	mu     sync.Mutex
	events []sinkEvent
}

func (r *recordingSink) add(ev sinkEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *recordingSink) Open(string) { r.add(sinkEvent{name: "open"}) }
func (r *recordingSink) FloorMoved(_ string, floorMs int64) {
	r.add(sinkEvent{name: "floor", floor: floorMs})
}
func (r *recordingSink) Handoff(_ string, nonce uint64, markMs int64, _ []types.SlotAssignment, _ uint32) {
	r.add(sinkEvent{name: "handoff", nonce: nonce, markMs: markMs})
}
func (r *recordingSink) Cancel(_ string, nonce uint64, kind types.TimeoutReason) {
	r.add(sinkEvent{name: "cancel", nonce: nonce, kind: kind})
}
func (r *recordingSink) Close(string) { r.add(sinkEvent{name: "close"}) }

func (*recordingSink) HoldUsageChallenge(string) (func(), bool) { return nil, false }
func (*recordingSink) RegisterUsageChallenge(string, uint64, types.UsageChallengeReason, int64, func()) bool {
	return false
}
func (*recordingSink) CancelUsageChallenge(string, uint64, string) {}
func (*recordingSink) ReportUsageChallenge(UsageChallengeEvent)    {}

func (r *recordingSink) Events() []sinkEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sinkEvent(nil), r.events...)
}

func (r *recordingSink) names() []string {
	var out []string
	for _, ev := range r.Events() {
		out = append(out, ev.name)
	}
	return out
}

// Test flow:
//  1. Open a session that already holds one started record, one pending record, and one started record with no anchor.
//  2. Read the sink.
//  3. Assert the floor is reported before the one hand-off, and neither the pending nor the unanchored record is registered.
func TestTimeoutSinkRegistersStartedRecordsWhenTheSessionOpens(t *testing.T) {
	session, hosts, user, rig := setupArmedSession(t, 3, 100000, 10)
	rig.raise(t, session, 100_000)
	started := prepareNonce(t, session)
	require.NoError(t, confirmNonce(t, session, hosts, started))
	pending := prepareNonce(t, session)
	unanchored := prepareNonce(t, session)
	require.NoError(t, confirmNonce(t, session, hosts, unanchored))

	sm := session.StateMachine()
	exported := sm.ExportState()
	exported.Inferences[unanchored].ConfirmedAtTimeMs = 0
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	restored := statetest.MustStateMachine(t, "escrow-1", sm.Config(), session.group, 100000, user.Address(), signing.NewSecp256k1Verifier())
	require.NoError(t, restored.RestoreStateWithFloor(exported, floor))

	sink := &recordingSink{}
	opened, err := NewSession(restored, user, "escrow-1", session.group, make([]HostClient, len(session.group)), signing.NewSecp256k1Verifier(), WithTimeoutSink(sink))
	require.NoError(t, err)
	t.Cleanup(func() { _ = opened.Close() })

	events := sink.Events()
	require.GreaterOrEqual(t, len(events), 3)
	require.Equal(t, "open", events[0].name)
	require.Equal(t, "floor", events[1].name)
	require.Equal(t, "handoff", events[2].name)
	require.Equal(t, started, events[2].nonce)
	mark, err := state.TimeoutMarkMs(exported.Inferences[started], sm.Config(), types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	require.Equal(t, mark, events[2].markMs)
	for _, ev := range events {
		require.NotEqual(t, pending, ev.nonce, "a pending record is not an execution vote")
		require.NotEqual(t, unanchored, ev.nonce, "a record with no anchor is not registered")
	}
}

// Test flow:
//  1. Confirm a pending nonce, then finish it, and notify the sink of an applied timeout for another started nonce.
//  2. Close the session twice.
//  3. Assert the confirm hands off, the finish and the timeout each cancel both kinds, and the lane closes once.
func TestTimeoutSinkHandsOffOnConfirmAndCancelsWhenTheNonceCloses(t *testing.T) {
	sink := &recordingSink{}
	session, hosts, _, rig := setupArmedSession(t, 3, 100000, 10, WithTimeoutSink(sink))
	require.Equal(t, "open", sink.Events()[0].name)
	from := len(sink.Events())
	rig.raise(t, session, 100_000)
	require.Equal(t, "floor", sink.Events()[from].name)

	nonce := prepareNonce(t, session)
	require.NoError(t, confirmNonce(t, session, hosts, nonce))
	handoff := lastEvent(t, sink, "handoff")
	require.Equal(t, nonce, handoff.nonce)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	mark, err := state.TimeoutMarkMs(&rec, session.StateMachine().Config(), types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	require.Equal(t, mark, handoff.markMs)

	finished, ok := session.StateMachine().Inference(nonce)
	require.True(t, ok)
	exec := hosts[finished.ExecutorSlot]
	require.NoError(t, session.ProcessResponse(int(finished.ExecutorSlot), &host.HostResponse{Mempool: []*types.DevshardTx{
		finishTxFor(t, exec, nonce, finished.ExecutorSlot, testutil.TestResponseHash),
	}}, nonce))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	require.Equal(t, []types.TimeoutReason{
		types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
	}, cancelKinds(sink, nonce))

	other := prepareNonce(t, session)
	require.NoError(t, confirmNonce(t, session, hosts, other))
	session.mu.Lock()
	session.noteTimeoutDiffLocked([]*types.DevshardTx{{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{InferenceId: other}}}})
	session.mu.Unlock()
	require.Equal(t, []types.TimeoutReason{
		types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
	}, cancelKinds(sink, other))

	require.NoError(t, session.Close())
	require.NoError(t, session.Close())
	closes := 0
	for _, ev := range sink.Events() {
		if ev.name == "close" {
			closes++
		}
	}
	require.Equal(t, 1, closes)
}

// Test flow:
//  1. Open a session the way settlement rehydrates one, then close it.
//  2. Assert the lane opened and closed.
func TestARehydratedSessionOpensAndClosesItsLane(t *testing.T) {
	const escrowID = "escrow-effect"
	hostSigners := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	verifier := signing.NewSecp256k1Verifier()
	machine, err := state.NewStateMachine(escrowID, types.SessionConfig{
		RefusalTimeout: 1, ExecutionTimeout: 1200, TokenPrice: 1, VoteThreshold: 1,
	}, group, 1_000_000, userKey.Address(), verifier, testutil.MustMemoryStore(t, escrowID, userKey.Address(), types.SessionConfig{
		RefusalTimeout: 1, ExecutionTimeout: 1200, TokenPrice: 1, VoteThreshold: 1,
	}, group, 1_000_000))
	require.NoError(t, err)
	sink := &recordingSink{}
	session, err := NewSession(machine, userKey, escrowID, group, make([]HostClient, len(group)), verifier, WithTimeoutSink(sink))
	require.NoError(t, err)

	require.NoError(t, session.Close())
	require.NoError(t, session.Close())
	require.Equal(t, []string{"open", "close"}, sink.names())
}

func confirmNonce(t *testing.T, session *Session, hosts []*signing.Secp256k1Signer, nonce uint64) error {
	t.Helper()
	resp, _ := stampedReceiptResponse(t, session, hosts[executorOf(t, session, nonce)], nonce)
	require.True(t, session.confirmStartOnReceipt(nonce, resp))
	return session.SendPendingDiff(context.Background())
}

func lastEvent(t *testing.T, sink *recordingSink, name string) sinkEvent {
	t.Helper()
	var found sinkEvent
	ok := false
	for _, ev := range sink.Events() {
		if ev.name == name {
			found = ev
			ok = true
		}
	}
	require.True(t, ok, "no %s event", name)
	return found
}

func cancelKinds(sink *recordingSink, nonce uint64) []types.TimeoutReason {
	var kinds []types.TimeoutReason
	for _, ev := range sink.Events() {
		if ev.name == "cancel" && ev.nonce == nonce {
			kinds = append(kinds, ev.kind)
		}
	}
	return kinds
}
