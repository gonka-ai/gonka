package user

import (
	"context"
	"testing"
	"time"

	"devshard/chainoracle/blocks/headertime"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/testenv/mockdapi"
	"devshard/types"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// verifyingClient is a host that both serves and votes, which is what a deployed one is. The
// in-process client alone cannot vote, so a sweep over it would never post anything.
type verifyingClient struct {
	HostClient
	TimeoutVerifier
}

func setupSweepSession(t *testing.T, accept bool) (*Session, []*signing.Secp256k1Signer, *floorRig) {
	t.Helper()
	hosts := make([]*signing.Secp256k1Signer, 3)
	for index := range hosts {
		hosts[index] = testutil.MustGenerateKey(t)
	}
	userKey := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	configuration := testutil.DefaultConfig(len(hosts))
	configuration.HeightsyncTimeoutClock = true
	verifier := signing.NewSecp256k1Verifier()

	rig := &floorRig{}
	rig.height.Store(sweepStartHeight)
	rig.clock.Store(time.Now().UnixNano())
	rig.feed = mockdapi.NewHeightFeed()
	rig.gateway = headertime.New()
	rig.feed.ServeChain(rig.gateway)
	startHeaderPolls(t, rig)
	_, fresh := rig.feed.Progress(sweepStartHeight)
	require.True(t, fresh)
	rig.waitHeight(sweepStartHeight)
	require.True(t, rig.heightSynced(sweepStartHeight), "pollers store the starting height")
	oracles, own := sessionOracles(len(hosts), sweepStartHeight)
	rig.oracles = own
	clients := make([]HostClient, len(hosts))
	for index := range hosts {
		machine := statetest.MustStateMachine(t, "escrow-1", configuration, group, 1_000_000, userKey.Address(), verifier)
		served, err := host.NewHost(machine, hosts[index], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithChainOracle(oracles[index]))
		require.NoError(t, err)
		clients[index] = verifyingClient{
			HostClient:      &InProcessClient{Host: served},
			TimeoutVerifier: &mockTimeoutVerifier{accept: accept, signer: hosts[index], group: group, slotIdx: index},
		}
	}
	userMachine := statetest.MustStateMachine(t, "escrow-1", configuration, group, 1_000_000, userKey.Address(), verifier, state.WithHeaderTimes(rig.gateway))
	session, err := NewSession(userMachine, userKey, "escrow-1", group, clients, verifier,
		WithHeightSyncCadence(10, uint64(len(group))),
		WithHeartbeatClock(func() time.Time { return time.Unix(0, rig.clock.Load()) }),
		WithObservedHeight(func() (uint64, []byte, bool) { return rig.height.Load(), []byte{0xaa}, true }),
	)
	require.NoError(t, err)
	seedFloorByInference(t, session)
	return session, hosts, rig
}

const sweepStartHeight = 100

// startedNonceAged confirms a nonce with a stamp-only receipt whose carried
// time is the map time of the stamp height, the way a host signs it. The
// carried time is the record's timeout anchor.
func startedNonceAged(t *testing.T, session *Session, hosts []*signing.Secp256k1Signer, rig *floorRig, age time.Duration) uint64 {
	t.Helper()
	nonce := prepareNonce(t, session)
	record, tracked := session.sm.GetInference(nonce)
	require.True(t, tracked)
	stamp := floorStampOf(&record)
	stamp.TimeMs = headerStampMs(t, session.StateMachine(), stamp.Height, stamp.Hash)
	receipt, err := proto.MarshalOptions{Deterministic: true}.Marshal(&types.ExecutorReceiptContent{
		InferenceId:       nonce,
		PromptHash:        record.PromptHash,
		Model:             record.Model,
		InputLength:       record.InputLength,
		MaxTokens:         record.MaxTokens,
		EscrowId:          session.escrowID,
		ObservedHeight:    stamp.Height,
		ObservedBlockHash: stamp.Hash,
		ObservedTimeMs:    stamp.TimeMs,
		StartedAt:         record.StartedAt,
	})
	require.NoError(t, err)
	signature, err := hosts[record.ExecutorSlot].Sign(receipt)
	require.NoError(t, err)

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{
		Nonce: nonce, Receipt: signature,
		ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
	}, nonce))
	_, err = session.sendPendingDiff(context.Background(), nil, nil)
	require.NoError(t, err)

	started, tracked := session.sm.GetInference(nonce)
	require.True(t, tracked)
	require.Equal(t, types.StatusStarted, started.Status, "the fixture must reach the status it is named for")
	if age > 0 {
		rig.raise(t, session, sweepStartHeight+uint64(age/(testutil.HeightClockBlockMs*time.Millisecond)))
	}
	return nonce
}

// Test flow:
//  1. Attach a sink, then confirm a nonce at the current floor.
//  2. Assert the confirm handed the nonce to the sink.
//  3. Assert the record is open and the execution deadline is still ahead.
func TestAConfirmRegistersTheNonceAndAVoteInsideItsWindowIsNotDue(t *testing.T) {
	session, hosts, rig := setupSweepSession(t, true)
	sink := &recordingSink{}
	session.AttachTimeoutSink(sink)
	before := len(sink.Events())
	nonce := startedNonceAged(t, session, hosts, rig, 0)

	var handed bool
	for _, ev := range sink.Events()[before:] {
		if ev.name == "handoff" && ev.nonce == nonce && ev.markMs > 0 {
			handed = true
		}
	}
	require.True(t, handed, "a confirm registers the nonce with the schedule")
	check := session.TimeoutReady(context.Background(), nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.True(t, check.Ready)
	_, deadline := session.TimeoutDeadline(nonce, time.Now())
	require.True(t, deadline.After(time.Now()), "a vote inside its window is not due")
	record, tracked := session.sm.GetInference(nonce)
	require.True(t, tracked)
	require.Equal(t, types.StatusStarted, record.Status)
}

// Test flow:
//  1. Confirm a nonce, then attach the sink the way a recovered session is opened.
//  2. Assert the open hands that started nonce to the sink at its mark.
func TestARecoveredStartedNonceIsRegisteredWhenTheSessionOpens(t *testing.T) {
	session, hosts, rig := setupSweepSession(t, true)
	nonce := startedNonceAged(t, session, hosts, rig, 2*time.Hour)
	sink := &recordingSink{}

	session.AttachTimeoutSink(sink)

	var handed bool
	var mark int64
	for _, ev := range sink.Events() {
		if ev.name == "handoff" && ev.nonce == nonce {
			handed = true
			mark = ev.markMs
		}
	}
	require.True(t, handed, "session open registers the recovered nonce")
	require.NotZero(t, mark)
	record, tracked := session.sm.GetInference(nonce)
	require.True(t, tracked)
	require.Equal(t, types.StatusStarted, record.Status, "registering the nonce does not post it; the schedule does that at the mark")
}
