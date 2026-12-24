//go:build devshard_test

package transport_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcserver"
	"devshard/types"
)

type usageChallengeRPCValidator struct {
	cpuCalls atomic.Int32
	mlCalls  atomic.Int32
}

func (*usageChallengeRPCValidator) CanValidate(string) bool { return false }

func (v *usageChallengeRPCValidator) Validate(context.Context, devshard.ValidateRequest) (*devshard.ValidateResult, error) {
	v.mlCalls.Add(1)
	return nil, errors.New("ML validation is unavailable")
}

func (v *usageChallengeRPCValidator) CheckUsageChallenge(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
	v.cpuCalls.Add(1)
	return devshard.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID,
	}, nil
}

// Test flow:
//  1. Call verification before and after the opening reaches the host.
//  2. Check admission and replay of the saved answer.
func TestVerifyUsageChallengeRPCCatchUpAdmissionAndReplay(t *testing.T) {
	for _, reason := range []types.UsageChallengeReason{
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED,
	} {
		t.Run(reason.String(), func(t *testing.T) { verifyUsageChallengeRPCCatchUpAdmissionAndReplay(t, reason) })
	}
}

func verifyUsageChallengeRPCCatchUpAdmissionAndReplay(t *testing.T, reason types.UsageChallengeReason) {
	const escrowID, version = "escrow-1", "v7"
	const balance, epoch = 1_000_000, 1
	owner := testutil.MustGenerateKey(t)
	signers := make([]*signing.Secp256k1Signer, 4)
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	group := testutil.MakeGroup(signers)
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	newState := func(store storage.Storage) *state.StateMachine {
		t.Helper()
		sm, err := state.NewStateMachine(escrowID, config, group, balance, owner.Address(), verifier, store,
			state.WithVersion(version), state.WithHeaderTimes(headertime.New()),
			state.WithHeartbeatConfig(heightsync.HeartbeatConfig{}))
		require.NoError(t, err)
		return sm
	}
	params := storage.CreateSessionParams{
		EscrowID: escrowID, EpochID: epoch, Version: version, CreatorAddr: owner.Address(),
		Config: config, Group: group, InitialBalance: balance,
	}
	memory := storage.NewMemory()
	require.NoError(t, memory.CreateSession(params))
	ownerState := newState(memory)
	diffs, id := usageChallengeOpenDiffs(t, ownerState, owner, signers, reason)
	record, ok := ownerState.Inference(id)
	require.True(t, ok)
	require.Len(t, record.UsageChallengeQueue, 3)
	slotFor := func(address string) int {
		t.Helper()
		slot := slices.IndexFunc(group, func(assignment types.SlotAssignment) bool {
			return assignment.ValidatorAddress == address
		})
		require.NotEqual(t, -1, slot)
		return slot
	}
	firstSlot := slotFor(record.UsageChallengeQueue[0])
	secondSlot := slotFor(record.UsageChallengeQueue[1])

	newHost := func(sm *state.StateMachine, store storage.Storage, slot int, validator *usageChallengeRPCValidator) *transport.Server {
		t.Helper()
		h, err := host.NewHost(sm, signers[slot], nil, escrowID, group, nil,
			host.WithStorage(store), host.WithEpochID(epoch), host.WithValidator(validator))
		require.NoError(t, err)
		t.Cleanup(h.Close)
		srv, err := transport.NewServer(h, store, verifier, owner.Address())
		require.NoError(t, err)
		return srv
	}
	newClient := func(srv *transport.Server, caller *signing.Secp256k1Signer) *transport.RPCClient {
		t.Helper()
		lookup := rpcserver.AdaptLookup(func(string) (*transport.Server, error) { return srv, nil })
		address := srv.Host().Signer().Address()
		client, _ := newUsageChallengeClient(t, address, caller, lookup, transport.DefaultClientConfig(), nil)
		return client
	}
	signedVoteDiff := func(sm *state.StateMachine, vote *types.UsageChallengeVote, failures []*types.UsageChallengeRPCFailure) types.Diff {
		t.Helper()
		tx := &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
			InferenceId: id, Vote: vote, RpcFailures: failures,
		}}}
		return testutil.SignDiff(t, owner, escrowID, sm.LatestNonce()+1, []*types.DevshardTx{tx})
	}
	voteBytes := func(vote *types.UsageChallengeVote) []byte {
		t.Helper()
		require.NotNil(t, vote)
		data, err := proto.MarshalOptions{Deterministic: true}.Marshal(vote)
		require.NoError(t, err)
		return data
	}

	dbDir := t.TempDir()
	store, err := storage.NewSQLite(dbDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.CreateSession(params))
	firstState := newState(store)
	firstValidator := new(usageChallengeRPCValidator)
	firstServer := newHost(firstState, store, firstSlot, firstValidator)
	first := newClient(firstServer, owner)
	require.Zero(t, firstState.LatestNonce())
	vote, err := first.VerifyUsageChallenge(t.Context(), id, diffs, nil)
	require.NoError(t, err)
	require.NotNil(t, vote)
	require.Equal(t, uint32(firstSlot), vote.VoterSlot)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, vote.Outcome)
	require.Equal(t, diffs[len(diffs)-1].Nonce, firstState.LatestNonce())
	require.Empty(t, firstServer.Host().MempoolTxs())
	accepted := signedVoteDiff(ownerState, vote, nil)
	_, err = ownerState.ApplyDiff(accepted)
	require.NoError(t, err)

	firstBytes := voteBytes(vote)
	persistedVote, err := store.LoadUsageChallengeVote(t.Context(), escrowID, id)
	require.NoError(t, err)
	require.Equal(t, firstBytes, persistedVote)
	repeat, err := first.VerifyUsageChallenge(t.Context(), id, nil, nil)
	require.NoError(t, err)
	require.Equal(t, firstBytes, voteBytes(repeat))
	require.EqualValues(t, 1, firstValidator.cpuCalls.Load())
	require.Zero(t, firstValidator.mlCalls.Load())
	firstServer.Host().ApplyCatchUpDiffs([]types.Diff{accepted})
	closed, ok := firstState.Inference(id)
	require.True(t, ok)
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, closed.UsageChallengeClosure)
	require.Equal(t, reason, closed.UsageChallengeReason)
	require.Equal(t, types.StatusFinished, closed.Status)
	require.Equal(t, record.ActualCost, closed.ActualCost)
	first.Close()
	firstServer.Host().Close()
	require.NoError(t, store.Close())

	reopened, err := storage.NewSQLite(dbDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	recoveredState := newState(reopened)
	persisted, err := reopened.GetDiffs(escrowID, 1, accepted.Nonce)
	require.NoError(t, err)
	require.Len(t, persisted, int(accepted.Nonce))
	for _, row := range persisted {
		_, err = recoveredState.ApplyDiff(row.Diff)
		require.NoError(t, err)
	}
	recoveredValidator := new(usageChallengeRPCValidator)
	recoveredServer := newHost(recoveredState, reopened, firstSlot, recoveredValidator)
	recovered := newClient(recoveredServer, owner)
	replay, err := recovered.VerifyUsageChallenge(t.Context(), id, nil, nil)
	require.NoError(t, err)
	require.Equal(t, firstBytes, voteBytes(replay))
	require.Zero(t, recoveredValidator.cpuCalls.Load())

	unauthorized := newClient(recoveredServer, signers[secondSlot])
	forbidden, err := unauthorized.VerifyUsageChallenge(t.Context(), id, nil, nil)
	require.Error(t, err)
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	require.Nil(t, forbidden)

	secondStore := storage.NewMemory()
	require.NoError(t, secondStore.CreateSession(params))
	secondState := newState(secondStore)
	secondValidator := new(usageChallengeRPCValidator)
	second := newClient(newHost(secondState, secondStore, secondSlot, secondValidator), owner)
	rejected, err := second.VerifyUsageChallenge(t.Context(), id, diffs, nil)
	require.Error(t, err)
	require.NotEqual(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.NotEqual(t, connect.CodeUnimplemented, connect.CodeOf(err))
	require.Nil(t, rejected)
	require.Zero(t, secondValidator.cpuCalls.Load())

	asOf := secondState.LatestNonce() + 1
	floor, ok := secondState.HeightSyncFloorPointAsOf(asOf)
	require.True(t, ok)
	require.Positive(t, floor.TimeMs)
	failures := []*types.UsageChallengeRPCFailure{{
		Address: group[firstSlot].ValidatorAddress, FloorAsOfNonce: asOf, FloorTimeMs: floor.TimeMs,
		Code: types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED,
	}}
	secondVote, err := second.VerifyUsageChallenge(t.Context(), id, nil, failures)
	require.NoError(t, err)
	require.NotNil(t, secondVote)
	require.Equal(t, uint32(secondSlot), secondVote.VoterSlot)
	_, err = secondState.ApplyDiff(signedVoteDiff(secondState, secondVote, failures))
	require.NoError(t, err)
	require.EqualValues(t, 1, secondValidator.cpuCalls.Load())
	require.Zero(t, secondValidator.mlCalls.Load())
}

func usageChallengeOpenDiffs(t *testing.T, sm *state.StateMachine, owner *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, reason types.UsageChallengeReason) ([]types.Diff, uint64) {
	t.Helper()
	const escrowID, version = "escrow-1", "v7"
	const height uint64 = 100
	const timeMs int64 = 1_700_000_000_000
	block := []byte{0xaa}
	var diffs []types.Diff
	next := func() uint64 { return sm.LatestNonce() + 1 }
	apply := func(tx *types.DevshardTx) {
		t.Helper()
		diff := testutil.SignDiff(t, owner, escrowID, next(), []*types.DevshardTx{tx})
		_, err := sm.ApplyDiff(diff)
		require.NoError(t, err)
		diffs = append(diffs, diff)
	}
	ref := next()
	apply(&types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(len(hosts)), Reason: string(heightsync.ReasonQuietSession),
	}}})
	const responder = 1
	ack := &types.MsgHeightAck{
		RefNonce: ref, SlotId: responder, ObservedHeight: height, ObservedBlockHash: block,
		ObservedTimeMs: timeMs, SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(hosts[responder], ack))
	apply(&types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}})

	id := next()
	start := testutil.StartTxVersioned(id, version)
	msg := start.GetStartInference()
	msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs = height, block, timeMs
	apply(start)
	record, ok := sm.Inference(id)
	require.True(t, ok)
	executor := hosts[record.ExecutorSlot]
	receipt := testutil.SignExecutorReceipt(t, executor, escrowID, id, record.PromptHash, record.Model,
		record.InputLength, record.MaxTokens, testutil.ReceiptStamp{Height: height, Hash: block, TimeMs: timeMs})
	apply(&types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: id, ExecutorSig: receipt, ObservedHeight: height, ObservedBlockHash: block, ObservedTimeMs: timeMs,
	}}})
	finish := &types.MsgFinishInference{
		InferenceId: id, EscrowId: escrowID, ExecutorSlot: record.ExecutorSlot,
		ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ObservedHeight: height, ObservedBlockHash: block, ObservedTimeMs: timeMs,
	}
	finish.ProposerSig = testutil.SignProposerTx(t, executor, finish)
	apply(&types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}})
	apply(&types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
		InferenceId: id, Reason: reason,
	}}})
	return diffs, id
}
