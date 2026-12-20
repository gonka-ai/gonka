package app

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"common/chainoracle/blocks"

	"devshard/bridge"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/heights"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

const (
	headerTimeEscrowID     = "1"
	headerTimeKeyEnv       = "HEADER_TIME_ESCROW_KEY"
	headerTimeEscrowAmount = 5_000_000_000
	headerTimeHostCount    = 4
	headerTimeFloorHeight  = 700
	headerTimeBlockMs      = 6_000
	headerTimeMaxTokens    = 64
	headerTimePromptTokens = 1
	headerTimeStampSkewMs  = 1
)

// stampedBlockMs is the time a host signs for a height, a millisecond off what the sources answer.
func stampedBlockMs(height uint64) int64 {
	return int64(height)*headerTimeBlockMs + headerTimeStampSkewMs
}

type sourceBlockTimes struct{}

func (sourceBlockTimes) HeaderTimeMs(height uint64, _ []byte) (int64, error) {
	return int64(height) * headerTimeBlockMs, nil
}

type healthyRPCOracle struct {
	blocks.BlockOracle
	hash []byte
}

func (rpc *healthyRPCOracle) AtWait(_ context.Context, height int64, _ time.Duration) (*blocks.Header, error) {
	return &blocks.Header{Height: height, BlockHash: rpc.hash, Time: time.UnixMilli(height * headerTimeBlockMs)}, nil
}

type downGRPCOracle struct {
	blocks.BlockOracle
	calls atomic.Int64
}

func (grpc *downGRPCOracle) HeaderAtWait(context.Context, int64, time.Duration) (*blocks.Header, error) {
	grpc.calls.Add(1)
	return nil, errors.New("chain grpc is unavailable")
}

type headerTimeFixture struct {
	hosts       []*signing.Secp256k1Signer
	user        signing.Signer
	chain       settledChain
	rows        rowLister
	storageRoot string
}

func newHeaderTimeFixture(t *testing.T) headerTimeFixture {
	t.Helper()
	keyHex := strings.Repeat("11", 32)
	t.Setenv(headerTimeKeyEnv, keyHex)
	creator, err := signing.SignerFromHex(keyHex)
	if err != nil {
		t.Fatalf("SignerFromHex() = %v, want nil", err)
	}
	hosts := make([]*signing.Secp256k1Signer, headerTimeHostCount)
	slots := make([]string, headerTimeHostCount)
	for index := range hosts {
		hosts[index] = testutil.MustGenerateKey(t)
		slots[index] = hosts[index].Address()
	}
	return headerTimeFixture{
		hosts:       hosts,
		user:        creator,
		chain:       settledChain{escrow: bridge.EscrowInfo{EscrowID: headerTimeEscrowID, CreatorAddress: creator.Address(), Slots: slots, Amount: headerTimeEscrowAmount, TokenPrice: 1}},
		rows:        rowLister{{EscrowID: headerTimeEscrowID, PrivateKeyEnv: headerTimeKeyEnv, Model: "model-a", Active: true}},
		storageRoot: t.TempDir(),
	}
}

func (fixture headerTimeFixture) openServing(t *testing.T, headerTimes state.HeaderTimeSource) *user.Session {
	t.Helper()
	handle, err := servingSessions(fixture.rows, fixture.storageRoot, fixture.chain, config.HeightSync{}, nil, headerTimes, nil, "/devshard/v2", nil, nil)(context.Background(), headerTimeEscrowID)
	if err != nil {
		t.Fatalf("serving session open = %v, want nil", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	return handle.UserSession()
}

func (fixture headerTimeFixture) raiseFloor(t *testing.T, machine *state.StateMachine, height uint64, hash []byte) {
	t.Helper()
	nonce := machine.LatestNonce() + 1
	heartbeat := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: headerTimeHostCount,
		Reason:   string(heightsync.ReasonQuietSession),
	}}}
	if _, err := machine.ApplyDiff(testutil.SignDiff(t, fixture.user, headerTimeEscrowID, nonce, []*types.DevshardTx{heartbeat})); err != nil {
		t.Fatalf("applying the heartbeat = %v, want nil", err)
	}
	const slot = 1
	ack := &types.MsgHeightAck{
		RefNonce:          nonce,
		SlotId:            slot,
		ObservedHeight:    height,
		ObservedBlockHash: hash,
		ObservedTimeMs:    stampedBlockMs(height),
		SyncState:         types.SyncState_SYNCED,
		PeerSeen:          []byte{0xff},
	}
	if err := heightsync.SignAck(fixture.hosts[slot], ack); err != nil {
		t.Fatalf("SignAck() = %v, want nil", err)
	}
	ackTx := &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}}
	if _, err := machine.ApplyDiff(testutil.SignDiff(t, fixture.user, headerTimeEscrowID, nonce+1, []*types.DevshardTx{ackTx})); err != nil {
		t.Fatalf("applying the host ack = %v, want nil", err)
	}
}

func requireFloorAt(t *testing.T, machine *state.StateMachine, height uint64) {
	t.Helper()
	point, known := machine.HeightSyncFloorPointAsOf(machine.LatestNonce() + 1)
	if !known || point.Height != height || point.TimeMs != stampedBlockMs(height) {
		t.Fatalf("HeightSyncFloorPointAsOf() = (%d at %d ms, %v), want %d at %d ms", point.Height, point.TimeMs, known, height, stampedBlockMs(height))
	}
}

// Test flow:
//  1. Open a serving session over a block-time source.
//  2. Apply a heartbeat and a host ack that claims a height above the floor, stamped a millisecond off the source's answer.
//  3. Assert the floor is the claimed height at the stamp's own time.
func TestAServingSessionRaisesTheFloorAtTheStampsOwnTime(t *testing.T) {
	fixture := newHeaderTimeFixture(t)
	machine := fixture.openServing(t, sourceBlockTimes{}).StateMachine()

	fixture.raiseFloor(t, machine, headerTimeFloorHeight, []byte{0xaa})

	requireFloorAt(t, machine, headerTimeFloorHeight)
}

// Test flow:
//  1. Open a serving session over a block-time source and raise the floor with a host ack.
//  2. Apply a start inference stamped with the floor and its time.
//  3. Assert the record's start anchor is the floor's stamped time.
//  4. Assert the refusal timeout is armed.
func TestAServingSessionArmsTheRefusalTimeoutAtTheStampedFloorTime(t *testing.T) {
	fixture := newHeaderTimeFixture(t)
	machine := fixture.openServing(t, sourceBlockTimes{}).StateMachine()
	hash := []byte{0xaa}
	fixture.raiseFloor(t, machine, headerTimeFloorHeight, hash)
	nonce := machine.LatestNonce() + 1
	start := &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
		InferenceId:       nonce,
		PromptHash:        []byte("prompt"),
		Model:             "model-a",
		InputLength:       headerTimePromptTokens,
		MaxTokens:         headerTimeMaxTokens,
		ObservedHeight:    headerTimeFloorHeight,
		ObservedBlockHash: hash,
		ObservedTimeMs:    stampedBlockMs(headerTimeFloorHeight),
	}}}

	if _, err := machine.ApplyDiff(testutil.SignDiff(t, fixture.user, headerTimeEscrowID, nonce, []*types.DevshardTx{start})); err != nil {
		t.Fatalf("applying the start = %v, want nil", err)
	}

	record, tracked := machine.GetInference(nonce)
	if !tracked || record.StartedAtTimeMs != stampedBlockMs(headerTimeFloorHeight) {
		t.Fatalf("start anchor = %d, tracked = %v, want %d", record.StartedAtTimeMs, tracked, stampedBlockMs(headerTimeFloorHeight))
	}
	if _, err := machine.TimeoutRemaining(nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED); err != nil {
		t.Fatalf("TimeoutRemaining(refused) = %v, want an armed timeout", err)
	}
}

// Test flow:
//  1. Open and close a serving session, so the escrow has stored session metadata.
//  2. Open a read-only session over the same storage with a block-time source.
//  3. Apply a heartbeat and a host ack that claims a height above the floor.
//  4. Assert the floor is the claimed height at the stamp's own time.
func TestAReadOnlySessionRaisesTheFloorAtTheStampsOwnTime(t *testing.T) {
	fixture := newHeaderTimeFixture(t)
	if err := fixture.openServing(t, nil).Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}

	readOnly, err := readOnlySessions(fixture.rows, fixture.storageRoot, sourceBlockTimes{}, nil)(context.Background(), headerTimeEscrowID)

	if err != nil {
		t.Fatalf("read-only session open = %v, want nil", err)
	}
	t.Cleanup(func() { _ = readOnly.Close() })
	machine := readOnly.UserSession().StateMachine()
	fixture.raiseFloor(t, machine, headerTimeFloorHeight, []byte{0xaa})
	requireFloorAt(t, machine, headerTimeFloorHeight)
}

// Test flow:
//  1. Open a serving session over a header time source whose RPC oracle is healthy and whose gRPC oracle always fails, then raise the floor with a host ack.
//  2. Close it and reopen the serving session over a fresh source built the same way, as a restarted gateway would, and raise the floor to the next height.
//  3. Close that and open a read-only session over a third fresh source, and raise the floor once more.
//  4. Assert each session holds the height it raised at the stamp's time, and the gRPC oracle was never called.
func TestSessionsOpenAndReopenWithChainGRPCDownAndRPCHealthy(t *testing.T) {
	fixture := newHeaderTimeFixture(t)
	hash := []byte{0xaa}
	grpc := &downGRPCOracle{}
	raiseFloorAndCheck := func(machine *state.StateMachine, height uint64) {
		t.Helper()
		fixture.raiseFloor(t, machine, height, hash)
		requireFloorAt(t, machine, height)
	}
	firstRPC := &healthyRPCOracle{hash: hash}
	first := fixture.openServing(t, heights.NewHeaderTimes(&heights.Oracle{BlockOracle: grpc}, nil, firstRPC))
	raiseFloorAndCheck(first.StateMachine(), headerTimeFloorHeight)
	if err := first.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}

	secondRPC := &healthyRPCOracle{hash: hash}
	second := fixture.openServing(t, heights.NewHeaderTimes(&heights.Oracle{BlockOracle: grpc}, nil, secondRPC))
	raiseFloorAndCheck(second.StateMachine(), headerTimeFloorHeight+1)
	if err := second.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}

	thirdRPC := &healthyRPCOracle{hash: hash}
	readOnly, err := readOnlySessions(fixture.rows, fixture.storageRoot, heights.NewHeaderTimes(&heights.Oracle{BlockOracle: grpc}, nil, thirdRPC), nil)(context.Background(), headerTimeEscrowID)
	if err != nil {
		t.Fatalf("read-only session open = %v, want nil", err)
	}
	t.Cleanup(func() { _ = readOnly.Close() })
	raiseFloorAndCheck(readOnly.UserSession().StateMachine(), headerTimeFloorHeight+2)

	if calls := grpc.calls.Load(); calls != 0 {
		t.Fatalf("the gRPC oracle was called %d times, want 0", calls)
	}
}

// Test flow:
//  1. Open a serving session with the default height-sync settings, as the gateway does.
//  2. Ask it for a heartbeat.
//  3. Assert it composed one: the quiet-escrow heartbeat is always on and no setting turns it off.
func TestAServingSessionComposesTheHeartbeatWithTheDefaultSettings(t *testing.T) {
	fixture := newHeaderTimeFixture(t)
	session := fixture.openServing(t, sourceBlockTimes{})
	before := session.Nonce()

	_ = session.MaybeHeartbeat(t.Context())

	if after := session.Nonce(); after <= before {
		t.Fatalf("Nonce() after MaybeHeartbeat = %d, want past %d", after, before)
	}
}
