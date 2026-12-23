package registry

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

const longResponseEscrowID = "escrow-1"

// acceptingVoter serves requests in process and signs an accepting timeout vote for every execution timeout it is asked about.
type acceptingVoter struct {
	user.HostClient
	signer *signing.Secp256k1Signer
	slot   uint32
}

func (v acceptingVoter) VerifyTimeout(_ context.Context, inferenceID uint64, reason types.TimeoutReason, _ *host.InferencePayload, _ []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	content, err := types.CanonicalSignedBytes(&types.TimeoutVoteContent{
		EscrowId:    longResponseEscrowID,
		InferenceId: inferenceID,
		Reason:      reason,
		Accept:      true,
	})
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	signature, err := v.signer.Sign(content)
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	return true, signature, v.slot, nil, "", nil
}

func (v acceptingVoter) VerifyErrorMiss(context.Context, uint64, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, nil, "not asked", nil
}

type longResponseEscrow struct {
	registry *Registry
	handle   sessionHandle
	session  *user.Session
	machine  *state.StateMachine
	signers  []*signing.Secp256k1Signer
	rig      *floorRig
}

func publishLongResponseEscrow(t *testing.T, servedBindings ...servedBindingObserver) longResponseEscrow {
	t.Helper()
	return publishVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter }, servedBindings...)
}

func publishVotingEscrow(t *testing.T, client func(acceptingVoter) user.HostClient, servedBindings ...servedBindingObserver) longResponseEscrow {
	t.Helper()
	escrow := newVotingEscrow(t, client)
	deps := Deps{
		ServingSessions: func(context.Context, string) (EscrowSession, error) { return escrow.handle, nil },
		Now:             fixedClock(),
	}
	if len(servedBindings) > 0 {
		deps.ServedBindings = servedBindings[0]
	}
	escrow.registry = New(deps)
	require.NoError(t, escrow.registry.Add(context.Background(), longResponseEscrowID, "llama"))
	return escrow
}

func newVotingEscrow(t *testing.T, client func(acceptingVoter) user.HostClient, hostOptions ...host.HostOption) longResponseEscrow {
	t.Helper()
	return buildVotingEscrow(t, client, nil, hostOptions...)
}

func buildVotingEscrow(t *testing.T, client func(acceptingVoter) user.HostClient, configure func(*types.SessionConfig), hostOptions ...host.HostOption) longResponseEscrow {
	t.Helper()
	signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(signers)
	config := testutil.DefaultConfig(len(group))
	if configure != nil {
		configure(&config)
	}
	creator := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()
	rig := newFloorRig(len(signers), floorStartHeight)
	clients := make([]user.HostClient, len(signers))
	for index, signer := range signers {
		hostMachine := statetest.MustStateMachine(t, longResponseEscrowID, config, group, 1_000_000, creator.Address(), verifier)
		hostNode, err := host.NewHost(hostMachine, signer, stub.NewInferenceEngine(), longResponseEscrowID, group, nil, append([]host.HostOption{host.WithGrace(100), host.WithChainOracle(rig.oracles[index])}, hostOptions...)...)
		require.NoError(t, err)
		clients[index] = client(acceptingVoter{HostClient: &user.InProcessClient{Host: hostNode}, signer: signer, slot: group[index].SlotID})
	}
	machine := statetest.MustStateMachine(t, longResponseEscrowID, config, group, 1_000_000, creator.Address(), verifier)
	session, err := user.NewSession(machine, creator, longResponseEscrowID, group, clients, verifier, rig.sessionOptions(len(signers))...)
	require.NoError(t, err)
	rig.seedFloor(t, session)
	t.Cleanup(func() { _ = session.Close() })
	handle := NewSessionHandle(session, machine).(sessionHandle)
	return longResponseEscrow{handle: handle, session: session, machine: machine, signers: signers, rig: rig}
}

const floorStartHeight = 100

func raiseFloor(t *testing.T, escrow longResponseEscrow, height uint64) {
	t.Helper()
	escrow.rig.raise(t, escrow.session, height)
}

func startedTwoHoursAgo(t *testing.T, escrow longResponseEscrow) uint64 {
	t.Helper()
	return startedConfirmedAt(t, escrow, time.Now().Add(-2*time.Hour).Unix(), false)
}

func startedTwoHoursAgoClaimed(t *testing.T, escrow longResponseEscrow, schedule *timeouts.Schedule) uint64 {
	t.Helper()
	confirmedAt := time.Now().Add(-2 * time.Hour).Unix()
	baseHeight, _, _ := escrow.machine.HeightSyncFloorAsOf(escrow.machine.LatestNonce() + 1)
	nonce := confirmStartedNonce(t, escrow, schedule, confirmedAt, false)
	if age := time.Now().Unix() - confirmedAt; age > 0 {
		raiseFloor(t, escrow, baseHeight+uint64(age))
	}
	return nonce
}

func startedConfirmedAt(t *testing.T, escrow longResponseEscrow, confirmedAt int64, delivered bool) uint64 {
	t.Helper()
	baseHeight, _, _ := escrow.machine.HeightSyncFloorAsOf(escrow.machine.LatestNonce() + 1)
	nonce := confirmOnTheCurrentFloor(t, escrow, confirmedAt, delivered)
	if age := time.Now().Unix() - confirmedAt; age > 0 {
		raiseFloor(t, escrow, baseHeight+uint64(age))
	}
	return nonce
}

// confirmOnTheCurrentFloor confirms a nonce with the given wall time and leaves the floor where it is.
func confirmOnTheCurrentFloor(t *testing.T, escrow longResponseEscrow, confirmedAt int64, delivered bool) uint64 {
	t.Helper()
	return confirmStartedNonce(t, escrow, nil, confirmedAt, delivered)
}

func confirmStartedNonce(t *testing.T, escrow longResponseEscrow, schedule *timeouts.Schedule, confirmedAt int64, delivered bool) uint64 {
	t.Helper()
	prepared, err := escrow.session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}, false, nil, nil
	})
	require.NoError(t, err)
	nonce := prepared.Nonce()
	if schedule != nil {
		t.Cleanup(schedule.Claim(longResponseEscrowID, nonce))
	}
	if delivered {
		_, err = escrow.session.SendOnly(context.Background(), prepared, io.Discard, nil)
		require.NoError(t, err)
	}
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	stamp := testutil.ReceiptStamp{Height: record.StartedAtHeight, Hash: []byte{0xaa}, TimeMs: int64(record.StartedAtHeight) * testutil.HeightClockBlockMs, StartedAt: record.StartedAt, ConfirmedAt: confirmedAt}
	signature := testutil.SignExecutorReceipt(t, escrow.signers[record.ExecutorSlot], longResponseEscrowID, nonce, record.PromptHash, record.Model, record.InputLength, record.MaxTokens, stamp)
	require.NoError(t, escrow.session.ProcessResponse(prepared.HostIdx(), &host.HostResponse{Nonce: nonce, Receipt: signature, ConfirmedAt: confirmedAt, ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs}, nonce))
	require.NoError(t, escrow.session.SendPendingDiff(context.Background()))
	started, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	require.Contains(t, []types.InferenceStatus{types.StatusStarted, types.StatusTimedOut}, started.Status, "the fixture must confirm the nonce; a schedule may already have posted its due vote")
	return nonce
}
