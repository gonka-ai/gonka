package registry

import (
	"context"
	"testing"
	"time"

	"common/chainoracle/blocks"
	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

const floorGateEscrowID = "floor-gate-escrow"

// presentOracle answers one block mined at the moment the fixture was built.
type presentOracle struct {
	floorOracle
	header *blocks.Header
}

func (o *presentOracle) Latest(context.Context) (*blocks.Header, error) { return o.header, nil }

func (o *presentOracle) At(context.Context, int64) (*blocks.Header, error) { return o.header, nil }

// floorGateSession builds a session over in-process hosts that all see one present block.
func floorGateSession(t *testing.T, version string) (*user.Session, *state.StateMachine) {
	t.Helper()
	signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(signers)
	configuration := testutil.DefaultConfig(len(group))
	creator := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()
	header := blocks.HashOnlyHeader(floorStartHeight, time.Now(), floorChainID, []byte{floorBlockHashMarker})
	headers := headertime.New()
	headers.Observe(header, headertime.OriginChain, true)
	options := []state.SMOption{state.WithStateRootAndProtocolVersion(version), state.WithHeaderTimes(headers)}
	if types.RequiresMainnetHeightProof(version) {
		options = append(options, state.WithMainnetHeights(testutil.PinMainnet(t, &configuration)))
	}
	clients := make([]user.HostClient, len(signers))
	for index, signer := range signers {
		hostMachine := statetest.MustStateMachine(t, floorGateEscrowID, configuration, group, 1_000_000, creator.Address(), verifier, options...)
		hostNode, err := host.NewHost(hostMachine, signer, stub.NewInferenceEngine(), floorGateEscrowID, group, nil, host.WithGrace(100), host.WithChainOracle(&presentOracle{header: header}))
		require.NoError(t, err)
		clients[index] = &user.InProcessClient{Host: hostNode}
	}
	machine := statetest.MustStateMachine(t, floorGateEscrowID, configuration, group, 1_000_000, creator.Address(), verifier, options...)
	session, err := user.NewSession(machine, creator, floorGateEscrowID, group, clients, verifier,
		user.WithObservedHeight(func() (uint64, []byte, bool) { return floorStartHeight, []byte{floorBlockHashMarker}, true }))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session, machine
}

// Test flow:
//  1. Open a fresh v7 session behind the chat floor gate and assert the gate is closed.
//  2. Start its cadence and wait for the floor.
//  3. Assert the gate opened and the first start commits with the floor as its stamp.
func TestAFreshSessionHoldsItsFirstChatUntilItsFloorOpens(t *testing.T) {
	session, machine := floorGateSession(t, "v7")
	gate, gated := NewSessionHandle(session, machine, WithChatFloorGate()).(chatFloorSession)
	require.True(t, gated)
	require.False(t, gate.ChatFloorOpen(), "a fresh v7 escrow has no floor")

	session.StartHeartbeatLoop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, gate.AwaitChatFloor(ctx))

	require.True(t, gate.ChatFloorOpen())
	prepared, err := session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix()}, false, nil, nil
	})
	require.NoError(t, err)
	record, tracked := machine.GetInference(prepared.Nonce())
	require.True(t, tracked)
	require.Equal(t, types.StatusPending, record.Status)
	require.EqualValues(t, floorStartHeight, record.StartedAtHeight)
	require.Positive(t, record.StartedAtTimeMs)
}

// Test flow:
//  1. Open sessions that differ in protocol version and in whether the gate was asked for.
//  2. Assert only the floor requiring version behind the gate starts closed.
func TestOnlyAFloorRequiringSessionBehindTheGateStartsClosed(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		version string
		options []HandleOption
		open    bool
	}{
		{name: "v7 behind the gate", version: "v7", options: []HandleOption{WithChatFloorGate()}, open: false},
		{name: "v7 without the gate", version: "v7", open: true},
		{name: "v6 behind the gate", version: "v6", options: []HandleOption{WithChatFloorGate()}, open: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			session, machine := floorGateSession(t, testCase.version)

			gate, gated := NewSessionHandle(session, machine, testCase.options...).(chatFloorSession)

			require.True(t, gated)
			require.Equal(t, testCase.open, gate.ChatFloorOpen())
			require.Equal(t, testCase.open, newNonceStream(NewSessionHandle(session, machine, testCase.options...), "llama", time.Now).ChatFloorOpen())
		})
	}
}
