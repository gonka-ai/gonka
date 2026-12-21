package user

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/timeouts"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

type usagePollClient struct {
	ErrorClient
	verify  func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error)
	timeout func(context.Context)
}

func (c *usagePollClient) VerifyUsageChallenge(ctx context.Context, _ uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	if c.verify == nil {
		return nil, context.DeadlineExceeded
	}
	return c.verify(ctx, diffs, failures)
}

func (c *usagePollClient) VerifyTimeout(ctx context.Context, _ uint64, _ types.TimeoutReason, _ *host.InferencePayload, _ []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	c.timeout(ctx)
	return false, nil, 0, nil, "", nil
}

func (c *usagePollClient) VerifyErrorMiss(context.Context, uint64, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, nil, "", errors.New("unexpected error-miss RPC")
}

func openUsagePollTest(t *testing.T, s *Session, hosts []*signing.Secp256k1Signer) (uint64, *types.InferenceRecord) {
	t.Helper()
	id := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, hosts, id, 1)
	composeUsageChallengeTestDiff(t, s)
	s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)
	diff := composeUsageChallengeTestDiff(t, s)
	require.Len(t, diff.Txs, 1)
	require.NotNil(t, diff.Txs[0].GetUsageChallenge())
	rec, ok := s.sm.Inference(id)
	require.True(t, ok)
	return id, rec
}

func usagePollTestSession(t *testing.T, slots int) (*Session, []*signing.Secp256k1Signer) {
	t.Helper()
	return usagePollTestSessionWithVerifier(t, slots, signing.NewSecp256k1Verifier())
}

func usagePollTestSessionWithVerifier(t *testing.T, slots int, verifier signing.Verifier) (*Session, []*signing.Secp256k1Signer) {
	t.Helper()
	s, hosts, sink := newUsageChallengeSessionWithVerifier(t, "v7", slots, verifier)
	s.SetChainMaxNonce(10_000)
	sink.accept = true
	s.verifierQueue = newVerifierHostQueue()
	for i := range s.clients {
		s.clients[i] = &usagePollClient{ErrorClient: ErrorClient{Err: errors.New("broadcast unavailable")}}
	}
	return s, hosts
}

func usagePollTestSlot(t *testing.T, s *Session, address string) uint32 {
	t.Helper()
	for i, slot := range s.group {
		if slot.ValidatorAddress == address {
			return uint32(i)
		}
	}
	t.Fatalf("no slot for verifier %s", address)
	return 0
}

func usagePollTestVote(t *testing.T, s *Session, keys []*signing.Secp256k1Signer, id uint64, slot uint32, outcome types.UsageChallengeOutcome) *types.UsageChallengeVote {
	t.Helper()
	rec, ok := s.sm.Inference(id)
	require.True(t, ok)
	vote := &types.UsageChallengeVote{VoterSlot: slot, Method: types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, Outcome: outcome}
	switch outcome {
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION:
		vote.Fault = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER:
		vote.Reason = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD:
		vote.Reason = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED
	}
	b, err := types.CanonicalSignedBytes(&types.UsageChallengeVoteContent{
		EscrowId: s.escrowID, InferenceId: id, ResponseHash: rec.ResponseHash, VoterSlot: slot,
		Method: vote.Method, Outcome: vote.Outcome, Fault: vote.Fault, Reason: vote.Reason,
	})
	require.NoError(t, err)
	vote.Signature, err = keys[slot].Sign(b)
	require.NoError(t, err)
	return vote
}

func raiseUsagePollTestFloor(t *testing.T, s *Session, keys []*signing.Secp256k1Signer, stamp int64) {
	t.Helper()
	latest, ok := s.sm.HeightSyncFloorPointAsOf(s.Nonce() + 1)
	require.True(t, ok)
	height := latest.Height + 1
	hash := []byte{byte(height)}
	require.NoError(t, s.sm.HeaderTimes().(*headertime.Source).Seed(height, hash, stamp))
	s.mu.Lock()
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(len(keys)), Reason: string(heightsync.ReasonQuietSession),
	}}})
	s.mu.Unlock()
	heartbeat := composeUsageChallengeTestDiff(t, s)
	slot := uint32(heartbeat.Nonce % uint64(len(keys)))
	ack := &types.MsgHeightAck{
		RefNonce: heartbeat.Nonce, SlotId: slot, ObservedHeight: height, ObservedBlockHash: hash,
		ObservedTimeMs: stamp, SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(keys[slot], ack))
	s.mu.Lock()
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}})
	s.mu.Unlock()
	composeUsageChallengeTestDiff(t, s)
	floor, err := s.sm.TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, stamp, floor)
}

// Test flow:
//  1. Advance the floor or return an early admission code.
//  2. Check when polling moves to the next verifier.
func TestUsageChallengeAssignedPollChangesStepAtFloorOrEarlyCode(t *testing.T) {
	for _, sample := range []struct {
		name        string
		code        connect.Code
		invalidVote bool
	}{
		{name: "silence"},
		{name: "unverified vote", invalidVote: true},
		{name: "unimplemented", code: connect.CodeUnimplemented},
		{name: "invalid argument", code: connect.CodeInvalidArgument},
	} {
		t.Run(sample.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, keys := usagePollTestSession(t, 3)
				id, rec := openUsagePollTest(t, s, keys)
				first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
				second := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
				var caughtUp bool
				s.clients[first].(*usagePollClient).verify = func(_ context.Context, diffs []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					for _, diff := range diffs {
						for _, tx := range diff.Txs {
							caughtUp = caughtUp || tx.GetUsageChallenge().GetInferenceId() == id
						}
					}
					if sample.invalidVote {
						vote := usagePollTestVote(t, s, keys, id, first, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
						vote.Signature[0] ^= 1
						return vote, nil
					}
					if sample.code == 0 {
						return nil, context.DeadlineExceeded
					}
					return nil, connect.NewError(sample.code, errors.New("verifier unavailable"))
				}
				result := s.PollUsageChallengeAssigned(context.Background(), id)
				require.True(t, caughtUp)
				require.False(t, result.Applied)
				if sample.code == 0 {
					require.Equal(t, UsageChallengePollRepeat, result.Outcome)
					require.Equal(t, rec.UsageChallengeOpenedAtMs+state.UsageChallengeWindow.Milliseconds(), result.NextMarkMs)
					raiseUsagePollTestFloor(t, s, keys, result.NextMarkMs)
				} else {
					require.Equal(t, UsageChallengePollNext, result.Outcome)
					require.Equal(t, rec.UsageChallengeOpenedAtMs, result.NextMarkMs)
				}
				step, status := s.UsageChallengePollStep(id)
				require.Equal(t, UsageChallengePollReady, status.Outcome)
				require.Equal(t, rec.UsageChallengeQueue[1], step.Address)
				vote := usagePollTestVote(t, s, keys, id, second, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
				var reports []*types.UsageChallengeRPCFailure
				s.clients[second].(*usagePollClient).verify = func(_ context.Context, _ []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					reports = failures
					return vote, nil
				}
				result = s.PollUsageChallengeAssigned(context.Background(), id)
				require.True(t, result.Applied, "a failed broadcast does not undo a committed vote")
				require.Equal(t, UsageChallengePollDone, result.Outcome)
				got, _ := s.sm.Inference(id)
				require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, got.UsageChallengeClosure)
				if sample.code != 0 {
					require.Len(t, reports, 1)
					require.Equal(t, rec.UsageChallengeOpenedAtMs, reports[0].FloorTimeMs)
					require.Equal(t, reports[0].Code, got.UsageChallengeYields[0].RPCCode)
				}
			})
		})
	}
}

// Test flow:
//  1. Fail catch-up on an assigned turn.
//  2. Verify the session retries the turn.
func TestUsageChallengeAssignedCatchUpFailureRepeats(t *testing.T) {
	for _, sample := range []struct {
		name string
		err  error
	}{
		{"catch-up refused", errors.New("catch-up refused")},
		{"unresolved host", ErrHostUnresolved},
	} {
		t.Run(sample.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, keys := usagePollTestSession(t, 3)
				composeEmptyDiffs(t, s, catchUpChunkSize+20)
				id, rec := openUsagePollTest(t, s, keys)
				first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
				s.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					t.Error("verifier RPC reached despite catch-up failure")
					return nil, nil
				}
				s.hostCatchUpRefusal(int(first)).record(t.Context(), sample.err, s.clock())
				result := s.PollUsageChallengeAssigned(t.Context(), id)
				require.Equal(t, UsageChallengePollRepeat, result.Outcome)
				require.False(t, result.Applied)
				require.Equal(t, rec.UsageChallengeOpenedAtMs+state.UsageChallengeWindow.Milliseconds(), result.NextMarkMs)
			})
		})
	}
}

// Test flow:
//  1. Return HTTP 404 before the floor point is available.
//  2. Check the failure evidence uses the later point.
func TestUsageChallengeAssignedHTTP404UsesTheLateFilledFloorPoint(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `version "v7" not found`, http.StatusNotFound)
	})
	client := &http.Client{Transport: testutil.HandlerRoundTripper{Handler: handler}}
	wire := rpcpbconnect.NewSessionServiceClient(client, "http://peer.example/devshard/v7/sessions/escrow-1/rpc")
	s, keys := usagePollTestSession(t, 3)
	id, rec := openUsagePollTest(t, s, keys)
	first, second := rec.UsageChallengeQueue[0], rec.UsageChallengeQueue[1]
	firstSlot, secondSlot := usagePollTestSlot(t, s, first), usagePollTestSlot(t, s, second)
	var asOf uint64
	var point heightsync.FloorPoint
	lateAt := rec.UsageChallengeOpenedAtMs + 1
	s.clients[firstSlot].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
		_, rpcErr := wire.VerifyUsageChallenge(ctx, connect.NewRequest(&rpcpb.SignedEnvelope{}))
		require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(rpcErr))
		raiseUsagePollTestFloor(t, s, keys, lateAt)
		asOf = s.Nonce() + 1
		var ok bool
		point, ok = s.sm.HeightSyncFloorPointAsOf(asOf)
		require.True(t, ok)
		require.Equal(t, lateAt, point.TimeMs)
		carry := s.sm.ExportHeightSyncFloor()
		carry.Entries[len(carry.Entries)-1].TimeMs = 0
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, carry)
		require.NoError(t, err)
		require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), floor))
		_, err = s.sm.NextUsageChallengeStep(id, nil)
		require.ErrorIs(t, err, types.ErrFloorTimeMissing)
		floor.Observe(asOf, []heightsync.FloorClaim{{
			Signer: point.Author, Height: point.Height, Hash: point.Hash, TimeMs: point.TimeMs,
		}})
		require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), floor))
		root, err := s.sm.ComputeStateRoot()
		require.NoError(t, err)
		require.Equal(t, s.diffs[len(s.diffs)-1].PostStateRoot, root)
		return nil, rpcErr
	}
	result := s.PollUsageChallengeAssigned(t.Context(), id)
	require.False(t, result.Applied)
	require.Equal(t, UsageChallengePollNext, result.Outcome)
	require.Equal(t, point.TimeMs, result.NextMarkMs)

	vote := usagePollTestVote(t, s, keys, id, secondSlot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
	replica := statetest.MustStateMachine(t, s.escrowID, s.sm.Config(), s.group, 1_000_000, s.signer.Address(), s.verifier,
		state.WithStateRootAndProtocolVersion("v7"), state.WithHeaderTimes(s.sm.HeaderTimes()))
	apply := func(diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) {
		t.Helper()
		for _, diff := range diffs {
			_, err := replica.ApplyDiff(diff)
			require.NoError(t, err)
		}
		require.ErrorIs(t, replica.CanVerifyUsageChallenge(id, second, nil), types.ErrInvalidTransition)
		require.NoError(t, replica.CanVerifyUsageChallenge(id, second, failures))
	}
	s.clients[secondSlot].(*usagePollClient).verify = func(_ context.Context, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
		require.Len(t, failures, 1)
		require.Equal(t, first, failures[0].Address)
		require.Equal(t, asOf, failures[0].FloorAsOfNonce)
		require.Equal(t, point.TimeMs, failures[0].FloorTimeMs)
		apply(diffs, failures)
		return vote, nil
	}
	require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
	applied := s.diffs[len(s.diffs)-1]
	require.Len(t, applied.Txs, 1)
	push := applied.Txs[0].GetUsageChallengeVote()
	require.Len(t, push.GetRpcFailures(), 1)
	require.Equal(t, types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED, push.RpcFailures[0].Code)
	_, err := replica.ApplyDiff(applied)
	require.NoError(t, err)
	record, ok := replica.Inference(id)
	require.True(t, ok)
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, record.UsageChallengeClosure)
}

// Test flow:
//  1. Queue an assigned poll with ordinary timeouts.
//  2. Check the session schedules both through the same queue.
func TestUsageChallengeAssignedPollSharesTimeoutQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		address := rec.UsageChallengeQueue[0]
		index := int(usagePollTestSlot(t, s, address))
		client := s.clients[index].(*usagePollClient)
		s.verifierQueue.slots[address] = &verifierSlotState{sem: make(chan struct{}, 1)}
		timeoutStarted, timeoutRelease, timeoutDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
		client.timeout = func(context.Context) {
			close(timeoutStarted)
			<-timeoutRelease
		}
		var usageCalls int
		client.verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			usageCalls++
			return nil, nil
		}
		go func() {
			defer close(timeoutDone)
			_, _, _, _ = s.CollectTimeoutVotes(context.Background(), id, types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
				nil, map[int]TimeoutVerifier{index: client}, nil)
		}()
		<-timeoutStarted
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		result := s.PollUsageChallengeAssigned(ctx, id)
		close(timeoutRelease)
		<-timeoutDone
		require.Zero(t, usageCalls)
		require.Empty(t, s.verifierQueue.state(address).sem)
		require.Equal(t, UsageChallengePollWait, result.Outcome)
		require.Equal(t, UsageChallengePollRepeat, s.PollUsageChallengeAssigned(context.Background(), id).Outcome)
		require.Equal(t, 1, usageCalls)
	})
}

// Test flow:
//  1. Introduce an obstacle during an assigned call.
//  2. Verify the attempt is spent only after the verifier is actually called.
func TestUsageChallengeAssignedObstacleDuringTheCallKeepsTheAttempt(t *testing.T) {
	s, keys := usagePollTestSession(t, 3)
	id, rec := openUsagePollTest(t, s, keys)
	address := rec.UsageChallengeQueue[0]
	index := int(usagePollTestSlot(t, s, address))
	calls := 0
	s.clients[index].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
		calls++
		return nil, errors.New("verifier is down")
	}
	runCtx, poll, step, stop := s.beginUsageChallengePoll(t.Context(), id, false)
	require.Equal(t, UsageChallengePollReady, stop.Outcome)
	defer func() { s.endUsageChallengePoll(id, poll, stop) }()

	known := s.chainMaxNonce.Load()
	s.chainMaxNonce.Store(unknownChainMaxNonce)
	reply := s.queryUsageChallenge(runCtx, id, poll, index, address, nil)
	s.chainMaxNonce.Store(known)
	require.Zero(t, calls)
	_, _, stop = s.submitAssignedUsageChallenge(runCtx, id, poll, step, reply)
	require.Equal(t, UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: "session_busy"}, stop)

	reply = s.queryUsageChallenge(runCtx, id, poll, index, address, nil)
	require.Equal(t, 1, calls)
	_, _, stop = s.submitAssignedUsageChallenge(runCtx, id, poll, step, reply)
	require.Equal(t, UsageChallengePollRepeat, stop.Outcome, "a verifier that was asked and failed spends the attempt")
}

// Test flow:
//  1. Advance the applied floor while a verifier replies.
//  2. Check the late answer against the new turn.
func TestUsageChallengeAssignedLateReplyFollowsAppliedFloor(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(map[bool]string{false: "inside individual phase", true: "after group admission"}[group], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, keys := usagePollTestSession(t, 3)
				id, rec := openUsagePollTest(t, s, keys)
				slot := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
				vote := usagePollTestVote(t, s, keys, id, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
				started, release := make(chan struct{}), make(chan struct{})
				s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					close(started)
					<-release
					return vote, nil
				}
				exit := make(chan UsageChallengePollResult, 1)
				go func() { exit <- s.PollUsageChallengeAssigned(context.Background(), id) }()
				<-started
				steps := 1
				if group {
					steps = len(rec.UsageChallengeQueue)
				}
				raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(steps)*state.UsageChallengeWindow.Milliseconds())
				close(release)
				result := <-exit
				got, _ := s.sm.Inference(id)
				if group {
					require.Equal(t, UsageChallengePollNext, result.Outcome)
					require.False(t, result.Applied)
					require.Zero(t, got.UsageChallengeClosure)
					require.True(t, s.PollUsageChallengeGroup(context.Background(), id, true).Applied)
					batch := s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVotes()
					require.Len(t, batch.GetVotes(), 1)
				} else {
					require.Equal(t, UsageChallengePollDone, result.Outcome)
					require.True(t, result.Applied)
					require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, got.UsageChallengeClosure)
				}
			})
		})
	}
}

// Test flow:
//  1. Mix valid and invalid signatures in group replies.
//  2. Check only verified answers contribute weight.
func TestUsageChallengeGroupChecksSignaturesBeforeCountingWeight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 8)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(len(rec.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds())
		require.Equal(t, uint32(4), s.sm.VoteThreshold())
		var counts []*int
		for i := range keys {
			if uint32(i) == rec.ExecutorSlot {
				continue
			}
			client := s.clients[i].(*usagePollClient)
			count := new(int)
			vote := usagePollTestVote(t, s, keys, id, uint32(i), types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
			invalid := &types.UsageChallengeVote{VoterSlot: uint32(i), Method: vote.Method, Outcome: vote.Outcome, Fault: vote.Fault, Signature: []byte{0}}
			position := len(counts)
			client.verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				(*count)++
				switch {
				case position < 4, position == 4 && *count == 2:
					return vote, nil
				case position == 4:
					return invalid, nil
				default:
					return nil, context.DeadlineExceeded
				}
			}
			counts = append(counts, count)
		}
		first := s.PollUsageChallengeGroup(context.Background(), id, false)
		require.Equal(t, UsageChallengePollRepeat, first.Outcome)
		require.False(t, first.Applied)
		second := s.PollUsageChallengeGroup(context.Background(), id, false)
		require.True(t, second.Applied)
		rec, _ = s.sm.Inference(id)
		require.Equal(t, types.StatusInvalidated, rec.Status)
		for _, count := range counts[:4] {
			require.Equal(t, 1, *count)
		}
		require.Equal(t, 2, *counts[4])
		batch := s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVotes()
		require.Len(t, batch.GetVotes(), 5)
	})
}

func queueUsagePollTestML(t *testing.T, s *Session, keys []*signing.Secp256k1Signer, id uint64) {
	t.Helper()
	rec, ok := s.sm.Inference(id)
	require.True(t, ok)
	slot := (rec.ExecutorSlot + 1) % uint32(len(keys))
	validation := &types.MsgValidation{InferenceId: id, ValidatorSlot: slot, EscrowId: s.escrowID, Valid: true}
	validation.ProposerSig = testutil.SignProposerTx(t, keys[slot], validation)
	s.mu.Lock()
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: validation}})
	s.mu.Unlock()
}

// Test flow:
//  1. Commit an ML decision while group checks are running.
//  2. Verify recorded votes freeze and pending calls are canceled.
func TestUsageChallengeMLCommitFreezesRecordedVotesAndCancelsGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		assigned := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		other := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		bad := usagePollTestVote(t, s, keys, id, assigned, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		late := usagePollTestVote(t, s, keys, id, other, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
		s.clients[assigned].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return bad, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(context.Background(), id).Applied)
		s.clients[other].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			<-ctx.Done()
			return late, nil
		}
		done := make(chan UsageChallengePollResult, 1)
		go func() { done <- s.PollUsageChallengeGroup(context.Background(), id, false) }()
		synctest.Wait()
		queueUsagePollTestML(t, s, keys, id)
		ml := composeUsageChallengeTestDiff(t, s)
		require.Len(t, ml.Txs, 1)
		require.NotNil(t, ml.Txs[0].GetValidation())
		require.False(t, (<-done).Applied)
		history := composeUsageChallengeTestDiff(t, s)
		require.Len(t, history.Txs, 1)
		pack := history.Txs[0].GetUsageChallengeVotes()
		require.True(t, pack.GetClosedByMl())
		require.Len(t, pack.GetVotes(), 1)
		require.Equal(t, assigned, pack.GetVotes()[0].VoterSlot)
	})
}

// Test flow:
//  1. Return an answer without recording it before ML commits.
//  2. Verify the history excludes that answer.
func TestUsageChallengeMLCommitExcludesReturnedButUnrecordedAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		assigned := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		otherAddress := rec.UsageChallengeQueue[1]
		other := usagePollTestSlot(t, s, otherAddress)
		yield := usagePollTestVote(t, s, keys, id, assigned, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER)
		late := usagePollTestVote(t, s, keys, id, other, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
		s.clients[assigned].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return yield, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
		s.clients[other].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return late, nil
		}
		runCtx, poll, step, stop := s.beginUsageChallengePoll(t.Context(), id, false)
		require.NotNil(t, poll, "%+v", stop)
		var result UsageChallengePollResult
		defer func() { s.endUsageChallengePoll(id, poll, result) }()
		require.Equal(t, otherAddress, step.Address)
		reply := s.queryUsageChallenge(runCtx, id, poll, int(other), otherAddress, nil)
		require.Same(t, late, reply.vote)

		queueUsagePollTestML(t, s, keys, id)
		ml := composeUsageChallengeTestDiff(t, s)
		require.Len(t, ml.Txs, 1)
		require.NotNil(t, ml.Txs[0].GetValidation())
		_, _, result = s.submitAssignedUsageChallenge(runCtx, id, poll, step, reply)
		require.False(t, result.Applied)
		history := composeUsageChallengeTestDiff(t, s)
		require.Len(t, history.Txs, 1)
		batch := history.Txs[0].GetUsageChallengeVotes()
		require.True(t, batch.GetClosedByMl())
		require.Len(t, batch.GetVotes(), 1)
		require.True(t, proto.Equal(yield, batch.Votes[0]))
		require.NotContains(t, poll.votes, otherAddress)
	})
}

// Test flow:
//  1. Hold a verifier during a flush.
//  2. Check a heartbeat can still commit ML.
func TestUsageChallengeFlushLetsHeartbeatCommitMLWhileVerifierWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		verifier := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, verifier, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		s.clients[verifier].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			close(entered)
			select {
			case <-ctx.Done():
			case <-release:
			}
			return vote, nil
		}

		schedule := timeouts.New(timeouts.Config{})
		schedule.Open(s.escrowID, timeouts.Lane{})
		schedule.FloorMoved(s.escrowID, rec.UsageChallengeOpenedAtMs)
		unclaim := schedule.Claim(s.escrowID, id)
		defer unclaim()
		require.True(t, schedule.RegisterIfAbsent(timeouts.Action{
			EscrowID: s.escrowID, Nonce: id, Kind: timeouts.UsageChallenge, MarkMs: rec.UsageChallengeOpenedAtMs,
			Run: func(ctx context.Context) timeouts.Result {
				applied := s.PollUsageChallengeAssigned(ctx, id).Applied
				return timeouts.Result{Applied: applied}
			},
		}))
		done := make(chan [3]int, 1)
		go func() {
			due, applied, failed := schedule.Flush(t.Context(), s.escrowID, 1)
			done <- [3]int{due, applied, failed}
		}()
		<-entered
		acquired := s.mu.TryLock()
		if acquired {
			s.mu.Unlock()
		}
		require.True(t, acquired, "the running verifier holds no session lock")

		queueUsagePollTestML(t, s, keys, id)
		span, err := s.composeSpan(true)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(span), 2)
		require.NotNil(t, span[0].diff.Txs[0].GetValidation())
		require.NotNil(t, span[len(span)-1].diff.Txs[0].GetHeartbeat())
		require.Equal(t, [3]int{1, 0, 0}, <-done)
		closed, ok := s.sm.Inference(id)
		require.True(t, ok)
		require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML, closed.UsageChallengeClosure)
	})
}

// Test flow:
//  1. Return different signed assigned answers.
//  2. Check which answers yield the turn or close the dispute.
func TestUsageChallengeAssignedSignedYieldsOrCloses(t *testing.T) {
	for _, outcome := range []types.UsageChallengeOutcome{
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
	} {
		t.Run(outcome.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, keys := usagePollTestSession(t, 3)
				id, rec := openUsagePollTest(t, s, keys)
				first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
				vote := usagePollTestVote(t, s, keys, id, first, outcome)
				s.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					return vote, nil
				}
				result := s.PollUsageChallengeAssigned(context.Background(), id)
				require.True(t, result.Applied)
				got, _ := s.sm.Inference(id)
				if outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER {
					require.Equal(t, UsageChallengePollNext, result.Outcome)
					require.Equal(t, rec.UsageChallengeOpenedAtMs, result.NextMarkMs)
					require.Zero(t, got.UsageChallengeClosure)
					require.Equal(t, vote.Reason, got.UsageChallengeYields[0].Reason)
				} else {
					require.Equal(t, UsageChallengePollDone, result.Outcome)
					require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, got.UsageChallengeClosure)
				}
				require.Equal(t, types.StatusFinished, got.Status)
				require.Equal(t, rec.ActualCost, got.ActualCost)
			})
		})
	}
}

// Test flow:
//  1. Panic in a group worker with other calls pending.
//  2. Verify the other calls are canceled.
func TestUsageChallengeGroupWorkerPanicCancelsOtherCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+2*state.UsageChallengeWindow.Milliseconds())
		first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		second := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		started, canceled := make(chan struct{}), make(chan struct{})
		s.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			<-started
			panic("verifier panic")
		}
		s.clients[second].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		}
		require.PanicsWithValue(t, "verifier panic", func() {
			s.PollUsageChallengeGroup(context.Background(), id, false)
		})
		<-canceled
		require.Empty(t, s.verifierQueue.state(rec.UsageChallengeQueue[0]).sem)
		require.Empty(t, s.verifierQueue.state(rec.UsageChallengeQueue[1]).sem)
	})
}

// Test flow:
//  1. Queue histories out of order and fill a diff.
//  2. Check nonce ordering and deferral of excess history.
func TestUsageChallengeHistoriesUseNonceOrderAndDeferWhenFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		var ids []uint64
		for range 2 {
			id, rec := openUsagePollTest(t, s, keys)
			ids = append(ids, id)
			slot := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
			vote := usagePollTestVote(t, s, keys, id, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
			s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				return vote, nil
			}
			require.True(t, s.PollUsageChallengeAssigned(context.Background(), id).Applied)
		}
		queueUsagePollTestML(t, s, keys, ids[1])
		queueUsagePollTestML(t, s, keys, ids[0])
		composeUsageChallengeTestDiff(t, s)

		pending := s.PendingTxs()
		require.Len(t, pending, 2)
		require.Equal(t, ids[1], pending[0].GetUsageChallengeVotes().GetInferenceId(), "ML applied in reverse nonce order")
		historyBudget := max(proto.Size(pending[0]), proto.Size(pending[1]))
		startBudget := 0
		for _, diff := range s.diffs {
			for _, tx := range diff.Txs {
				if tx.GetStartInference() != nil {
					startBudget = max(startBudget, proto.Size(tx))
				}
			}
		}
		require.NotZero(t, startBudget)
		s.diffTxByteLimit = max(startBudget, historyBudget)
		next := prepareNonce(t, s)
		require.Equal(t, next, s.diffs[len(s.diffs)-1].Nonce)
		require.NotNil(t, s.diffs[len(s.diffs)-1].Txs[0].GetStartInference())
		require.Len(t, s.PendingTxs(), 2)
		s.diffTxByteLimit = historyBudget
		for _, id := range ids {
			diff := composeUsageChallengeTestDiff(t, s)
			require.Len(t, diff.Txs, 1)
			history := diff.Txs[0].GetUsageChallengeVotes()
			require.True(t, history.GetClosedByMl())
			require.Equal(t, id, history.GetInferenceId())
		}
		require.Empty(t, s.PendingTxs())
	})
}

// Test flow:
//  1. Compete for a pending history with Start and heartbeat.
//  2. Verify ML history has priority.
func TestUsageChallengeMLHistoryHasPriorityWhenStartAndHeartbeatCompete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		other, _ := openUsagePollTest(t, s, keys)
		assigned := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, assigned, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		s.clients[assigned].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return vote, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
		queueUsagePollTestML(t, s, keys, id)
		composeUsageChallengeTestDiff(t, s)
		queueUsagePollTestML(t, s, keys, other)

		choosing, heartbeatReady := make(chan struct{}), make(chan struct{})
		heartbeatDone := make(chan struct{})
		var span []composedDiff
		var heartbeatErr error
		go func() {
			<-choosing
			close(heartbeatReady)
			span, heartbeatErr = s.composeSpan(true)
			close(heartbeatDone)
		}()
		prepared, err := s.PrepareInferenceFn(func(HostBinding) (InferenceParams, bool, context.Context, error) {
			close(choosing)
			<-heartbeatReady
			return InferenceParams{
				Prompt: testutil.TestPrompt, Model: "llama", InputLength: 100,
				MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix(),
			}, false, t.Context(), nil
		})
		<-heartbeatDone
		require.NoError(t, heartbeatErr)
		require.NotEmpty(t, span)
		require.NotNil(t, span[len(span)-1].diff.Txs[0].GetHeartbeat())
		require.NoError(t, err)
		require.Len(t, prepared.diff.Txs, 3)
		history := prepared.diff.Txs[0].GetUsageChallengeVotes()
		require.True(t, history.GetClosedByMl())
		require.Equal(t, id, history.GetInferenceId())
		require.Equal(t, other, prepared.diff.Txs[1].GetValidation().GetInferenceId())
		require.Equal(t, prepared.Nonce(), prepared.diff.Txs[2].GetStartInference().GetInferenceId())
	})
}

// Test flow:
//  1. Apply an assigned violation before group polling.
//  2. Check the group restores that signed answer.
func TestUsageChallengeGroupRestoresAppliedAssignedViolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		second := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		firstVote := usagePollTestVote(t, s, keys, id, first, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		secondVote := usagePollTestVote(t, s, keys, id, second, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		firstCalls := 0
		s.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			firstCalls++
			return firstVote, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(context.Background(), id).Applied)
		s.ForgetUsageChallengePoll(id, "session_closed")
		rec, _ = s.sm.Inference(id)
		s.mu.Lock()
		registered := s.registerUsagePollLocked(id, rec, nil)
		s.mu.Unlock()
		require.True(t, registered)
		s.clients[second].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return secondVote, nil
		}
		result := s.PollUsageChallengeGroup(context.Background(), id, false)
		require.True(t, result.Applied)
		rec, _ = s.sm.Inference(id)
		require.Equal(t, types.StatusInvalidated, rec.Status)
		require.Equal(t, 1, firstCalls, "the submitted signature comes from the applied prefix")
		batch := s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVotes()
		require.Len(t, batch.GetVotes(), 2)
	})
}

// Test flow:
//  1. Reach threshold while another verifier is pending.
//  2. Verify cancellation excludes the later return.
func TestUsageChallengeGroupThresholdCancelsAndExcludesLaterReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 5)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(len(rec.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds())
		lateStarted := make(chan struct{})
		lateAddress := rec.UsageChallengeQueue[len(rec.UsageChallengeQueue)-1]
		late := usagePollTestSlot(t, s, lateAddress)
		for i := range keys {
			if uint32(i) == rec.ExecutorSlot {
				continue
			}
			vote := usagePollTestVote(t, s, keys, id, uint32(i), types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
			s.clients[i].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				if uint32(i) == late {
					close(lateStarted)
					<-ctx.Done()
				} else {
					<-lateStarted
				}
				return vote, nil
			}
		}
		result := s.PollUsageChallengeGroup(context.Background(), id, false)
		require.True(t, result.Applied)
		batch := s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVotes()
		require.Len(t, batch.GetVotes(), 3)
		for _, vote := range batch.GetVotes() {
			require.NotEqual(t, late, vote.VoterSlot)
		}
	})
}

// Test flow:
//  1. Return an answer before threshold cancellation.
//  2. Verify the group retains it.
func TestUsageChallengeGroupKeepsAnswerReturnedBeforeThresholdCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		verifier := &usagePollGatedVerifier{Verifier: signing.NewSecp256k1Verifier()}
		s, keys := usagePollTestSessionWithVerifier(t, 5, verifier)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(len(rec.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds())
		validSlot := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		valid := usagePollTestVote(t, s, keys, id, validSlot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
		returned := make(chan struct{})
		var validCtx context.Context
		verifier.signature = valid.Signature
		verifier.before = func() {
			close(returned)
			<-validCtx.Done()
		}
		s.clients[validSlot].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			validCtx = ctx
			return valid, nil
		}
		for i := range keys {
			slot := uint32(i)
			if slot == rec.ExecutorSlot || slot == validSlot {
				continue
			}
			vote := usagePollTestVote(t, s, keys, id, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
			s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				<-returned
				return vote, nil
			}
		}
		require.True(t, s.PollUsageChallengeGroup(t.Context(), id, false).Applied)
		require.ErrorIs(t, validCtx.Err(), context.Canceled)
		last := s.diffs[len(s.diffs)-1]
		require.Len(t, last.Txs, 1)
		batch := last.Txs[0].GetUsageChallengeVotes()
		require.Len(t, batch.GetVotes(), 4)
		require.Contains(t, batch.Votes, valid)
	})
}

type usagePollGatedVerifier struct {
	signing.Verifier
	signature []byte
	once      sync.Once
	before    func()
}

func (v *usagePollGatedVerifier) RecoverAddress(message, signature []byte) (string, error) {
	if v.before != nil && bytes.Equal(signature, v.signature) {
		v.once.Do(v.before)
	}
	return v.Verifier.RecoverAddress(message, signature)
}

// Test flow:
//  1. Lose the current floor after a poll starts.
//  2. Check the poll keeps its existing step.
func TestUsageChallengeStartedPollKeepsItsStepWhileTheFloorIsUnknown(t *testing.T) {
	s, keys := usagePollTestSession(t, 3)
	id, rec := openUsagePollTest(t, s, keys)
	first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
	vote := usagePollTestVote(t, s, keys, id, first, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
	calls := 0
	s.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
		calls++
		return vote, nil
	}
	want, status := s.UsageChallengePollStep(id)
	require.Equal(t, UsageChallengePollReady, status.Outcome)
	nonce, carry := s.Nonce(), s.sm.ExportHeightSyncFloor()

	require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), heightsync.NewFloorIndex()))
	_, stop := s.UsageChallengePollStep(id)
	require.Equal(t, UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: "floor_unknown"}, stop)
	require.Equal(t, stop, s.PollUsageChallengeAssigned(t.Context(), id))
	require.Zero(t, calls, "admission cannot be proved without the floor")
	require.Equal(t, nonce, s.Nonce())

	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, carry)
	require.NoError(t, err)
	require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), floor))
	got, status := s.UsageChallengePollStep(id)
	require.Equal(t, UsageChallengePollReady, status.Outcome)
	require.Equal(t, want, got)
	require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
	require.Equal(t, 1, calls)
}

// Test flow:
//  1. Vary temporary and terminal obstacles.
//  2. Check only temporary obstacles keep the poll waiting.
func TestUsageChallengePollWaitsOnlyForATemporaryObstacle(t *testing.T) {
	s, keys := usagePollTestSession(t, 3)
	id, _ := openUsagePollTest(t, s, keys)
	check := func(id uint64, want UsageChallengePollResult) {
		t.Helper()
		_, result := s.UsageChallengePollStep(id)
		require.Equal(t, want, result)
	}
	closedID := prepareNonce(t, s)
	queueUsageChallengeFinish(t, s, keys, closedID, 1)
	composeUsageChallengeTestDiff(t, s)
	check(closedID, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: "challenge_closed"})
	check(id+100, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: "inference_sealed"})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: "rpc_canceled"},
		s.PollUsageChallengeAssigned(ctx, id))

	s.chainMaxNonce.Store(unknownChainMaxNonce)
	check(id, UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: "session_busy"})

	s.mu.Lock()
	poll := s.usageChallengePolls[id]
	poll.history = &types.DevshardTx{}
	s.mu.Unlock()
	check(id, UsageChallengePollResult{Outcome: UsageChallengePollWait, Detail: "ml_history_pending"})
	s.mu.Lock()
	poll.history = nil
	s.mu.Unlock()
}

// Test flow:
//  1. Collect only RPC failures in the group.
//  2. Verify no vote batch is composed.
func TestUsageChallengeGroupOnlyRPCFailuresNeverComposes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(len(rec.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds())
		for _, address := range rec.UsageChallengeQueue {
			slot := usagePollTestSlot(t, s, address)
			s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("verifier refused"))
			}
		}
		before := s.Nonce()
		result := s.PollUsageChallengeGroup(context.Background(), id, true)
		require.Equal(t, UsageChallengePollDone, result.Outcome)
		require.Equal(t, "no_signed_votes", string(result.Detail))
		require.False(t, result.Applied)
		require.Equal(t, before, s.Nonce())
		rec, _ = s.sm.Inference(id)
		require.Zero(t, rec.UsageChallengeClosure)
	})
}

// Test flow:
//  1. Leave one verifier unresolved.
//  2. Check the group consumes a round.
func TestUsageChallengeGroupSpendsARoundOnAnUnresolvedVerifier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(len(rec.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds())
		unresolved := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		verifier := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		vote := usagePollTestVote(t, s, keys, id, verifier, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
		var unresolvedCalls, answeredCalls int
		s.clients[unresolved].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			unresolvedCalls++
			return nil, ErrHostUnresolved
		}
		s.clients[verifier].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			answeredCalls++
			return vote, nil
		}
		require.Equal(t, UsageChallengePollRepeat, s.PollUsageChallengeGroup(t.Context(), id, false).Outcome)
		require.Equal(t, UsageChallengePollRepeat, s.PollUsageChallengeGroup(t.Context(), id, false).Outcome,
			"only the unresolved verifier is left to ask")
		last := s.PollUsageChallengeGroup(t.Context(), id, true)
		require.True(t, last.Applied)
		const totalRounds = 3
		require.Equal(t, totalRounds, unresolvedCalls)
		require.Equal(t, 1, answeredCalls)
		batch := s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVotes()
		require.Len(t, batch.GetVotes(), 1)
		require.True(t, proto.Equal(vote, batch.Votes[0]))
	})
}

// Test flow:
//  1. Collect an RPC failure alongside a below-threshold vote.
//  2. Verify the batch retains the failure.
func TestUsageChallengeGroupRecordsRPCFailureWithBelowThresholdAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(len(rec.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds())
		refused := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		verifier := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		vote := usagePollTestVote(t, s, keys, id, verifier, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		s.clients[refused].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("verifier refused"))
		}
		s.clients[verifier].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return vote, nil
		}
		before := s.sm.ExportState()
		require.Positive(t, before.HostStats[rec.ExecutorSlot].Cost)
		require.True(t, s.PollUsageChallengeGroup(t.Context(), id, true).Applied)
		batch := s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVotes()
		require.Len(t, batch.GetVotes(), 1)
		require.True(t, proto.Equal(vote, batch.Votes[0]))
		require.Len(t, batch.GetRpcFailures(), 1)
		require.Equal(t, rec.UsageChallengeQueue[0], batch.RpcFailures[0].Address)
		require.Equal(t, types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_INVALID_ARGUMENT, batch.RpcFailures[0].Code)
		after := s.sm.ExportState()
		require.Equal(t, types.StatusFinished, after.Inferences[id].Status)
		require.Equal(t, before.HostStats[rec.ExecutorSlot], after.HostStats[rec.ExecutorSlot])
		require.Equal(t, before.Balance, after.Balance)
		require.Contains(t, usagePollTestSink(s).challengeEvents, UsageChallengeEvent{
			EscrowID: s.escrowID, Nonce: id, Reason: rec.UsageChallengeReason, Stage: UsageChallengeBatch,
			DiffNonce: s.Nonce(), Detail: "below_threshold",
		})
	})
}

func usagePollTestSink(s *Session) *usageChallengeSink { return s.timeoutSink.(*usageChallengeSink) }

// Test flow:
//  1. Apply an opening at the last active nonce.
//  2. Check no verifier is polled.
func TestUsageChallengeOpenedAtTheLastActiveNonceIsNotPolled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id := prepareNonce(t, s)
		queueUsageChallengeFinish(t, s, keys, id, 1)
		composeUsageChallengeTestDiff(t, s)
		s.SetChainMaxNonce(uint32(s.Nonce() + 1 + types.FinalizeNonceReserve(len(keys))))
		s.BindServedStream(id, ServedStreamFacts{Empty: true}, UsageChallengeEligible)

		opening := composeUsageChallengeTestDiff(t, s)

		require.Len(t, opening.Txs, 1)
		require.NotNil(t, opening.Txs[0].GetUsageChallenge())
		sink := usagePollTestSink(s)
		require.Zero(t, sink.registrations)
		require.Equal(t, 1, sink.releases)
		last := sink.challengeEvents[len(sink.challengeEvents)-1]
		require.Equal(t, UsageChallengeRefused, last.Stage)
		require.Equal(t, "nonce_cap_reached", string(last.Detail))
		result := s.PollUsageChallengeAssigned(context.Background(), id)
		require.Equal(t, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: "nonce_cap_reached"}, result)
	})
}

// Test flow:
//  1. Commit one assigned violation and collect a second vote without reaching quorum.
//  2. Exhaust the fee balance before the group can submit that vote.
//  3. Check that only the unsubmitted vote is refused and polling ends.
func TestUsageChallengePollEndsWhenTheFeeCannotBePaid(t *testing.T) {
	const hostCount = 4
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, hostCount)
		id, rec := openUsagePollTest(t, s, keys)
		first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, first, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		s.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return vote, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(context.Background(), id).Applied)
		second := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		pending := usagePollTestVote(t, s, keys, id, second, vote.Outcome)
		s.clients[second].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return pending, nil
		}
		require.Equal(t, UsageChallengePollRepeat, s.PollUsageChallengeGroup(t.Context(), id, false).Outcome)
		before := len(usagePollTestSink(s).challengeEvents)
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, s.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		snapshot := s.sm.ExportState()
		snapshot.Config.FeePerNonce = snapshot.Balance + 1
		require.NoError(t, s.sm.RestoreStateWithFloor(snapshot, floor))

		s.PruneUsageChallengePolls()

		sink := usagePollTestSink(s)
		require.Len(t, sink.challengeEvents[before:], 1)
		last := sink.challengeEvents[len(sink.challengeEvents)-1]
		require.Equal(t, UsageChallengeRefused, last.Stage)
		require.Equal(t, "insufficient_fee", string(last.Detail))
		require.Equal(t, vote.Outcome, last.Outcome, "the collected answer is reported with the reason it was not submitted")
		result := s.PollUsageChallengeGroup(context.Background(), id, true)
		require.Equal(t, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: "insufficient_fee"}, result)
	})
}

type laggingVerifier struct {
	*usagePollClient
	gate  chan struct{}
	first []uint64
}

func (c *laggingVerifier) Send(_ context.Context, req host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	<-c.gate
	c.first = append(c.first, req.Diffs[0].Nonce)
	return &host.HostResponse{Nonce: req.Diffs[len(req.Diffs)-1].Nonce}, nil
}

// Test flow:
//  1. Poll a verifier behind the current nonce.
//  2. Check it catches up before answering.
func TestUsageChallengePollCatchesUpALaggingVerifier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		composeEmptyDiffs(t, s, catchUpChunkSize+20)
		id, rec := openUsagePollTest(t, s, keys)
		slot := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
		verifier := &laggingVerifier{usagePollClient: s.clients[slot].(*usagePollClient), gate: make(chan struct{})}
		s.clients[slot] = verifier
		var calls int
		verifier.verify = func(_ context.Context, diffs []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			calls++
			require.LessOrEqual(t, len(diffs), catchUpChunkSize)
			return vote, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan UsageChallengePollResult, 1)
		go func() { done <- s.PollUsageChallengeAssigned(ctx, id) }()
		synctest.Wait()
		cancel()
		require.Equal(t, UsageChallengePollWait, (<-done).Outcome)
		require.Zero(t, calls, "a poll canceled during catch-up asks nobody")

		close(verifier.gate)
		require.True(t, s.PollUsageChallengeAssigned(context.Background(), id).Applied)
		require.Equal(t, 1, calls)
		require.IsIncreasing(t, verifier.first, "the next poll resumes after the acknowledged chunk")
	})
}

// Test flow:
//  1. Contact a group verifier missing the escrow.
//  2. Verify the session supplies the missing state.
func TestUsageChallengeGroupTeachesAVerifierThatLostTheEscrow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+int64(len(rec.UsageChallengeQueue))*state.UsageChallengeWindow.Milliseconds())
		slot := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		s.mu.Lock()
		s.hostSyncNonce[int(slot)] = s.nonce
		s.mu.Unlock()
		s.clients[slot].(*usagePollClient).verify = func(_ context.Context, diffs []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			if len(diffs) == 0 || diffs[0].Nonce != 1 {
				return nil, sessionNotFound()
			}
			return vote, nil
		}
		first := s.PollUsageChallengeGroup(context.Background(), id, false)
		require.Equal(t, UsageChallengePollRepeat, first.Outcome)
		require.False(t, first.Applied)

		second := s.PollUsageChallengeGroup(context.Background(), id, true)
		require.True(t, second.Applied, "the next round must reach the verifier with the whole chain")
	})
}

// Test flow:
//  1. Queue ML history in a temporary session.
//  2. Verify the history is flushed before close.
func TestUsageChallengeHistoryFlushBeforeATemporarySessionCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, first, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		s.clients[first].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return vote, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(context.Background(), id).Applied)
		queueUsagePollTestML(t, s, keys, id)
		composeUsageChallengeTestDiff(t, s)
		require.True(t, s.usageChallengeHistoryPending())

		carry := s.sm.ExportHeightSyncFloor()
		require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), heightsync.NewFloorIndex()))
		before := s.Nonce()
		s.FlushUsageChallengeHistory(context.Background())
		require.Equal(t, before, s.Nonce(), "a history that cannot be sent yet does not hold the caller")
		require.True(t, s.usageChallengeHistoryPending())

		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, carry)
		require.NoError(t, err)
		require.NoError(t, s.sm.RestoreStateWithFloor(s.sm.ExportState(), floor))
		s.FlushUsageChallengeHistory(context.Background())
		require.False(t, s.usageChallengeHistoryPending())
		history := s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVotes()
		require.True(t, history.GetClosedByMl())
		require.Equal(t, id, history.GetInferenceId())
		rec, _ = s.sm.Inference(id)
		require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED, rec.UsageChallengeClosure)
	})
}

// Test flow:
//  1. Lose uncommitted history between temporary sessions.
//  2. Check the payment remains intact at settlement.
func TestUsageChallengeLostHistoryAcrossTemporarySessionsKeepsSettlementPayment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		require.Positive(t, rec.ActualCost)
		store := storage.NewMemory()
		require.NoError(t, store.CreateSession(storage.CreateSessionParams{
			EscrowID: s.escrowID, Version: "v7", Config: s.sm.Config(), Group: s.group,
			CreatorAddr: s.signer.Address(), InitialBalance: 1_000_000,
		}))
		for _, diff := range s.diffs {
			require.NoError(t, store.AppendDiff(s.escrowID, types.DiffRecord{Diff: diff, StateHash: diff.PostStateRoot}))
		}
		restore := func() (*Session, *state.StateMachine) {
			t.Helper()
			session, sm, err := RecoverSession(store, s.signer, s.verifier, s.escrowID, "v7", s.group, s.clients,
				state.WithHeaderTimes(s.sm.HeaderTimes()))
			require.NoError(t, err)
			session.SetChainMaxNonce(10_000)
			return session, sm
		}

		first, firstSM := restore()
		first.AttachTimeoutSink(&usageChallengeSink{accept: true})
		verifier := usagePollTestSlot(t, first, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, first, keys, id, verifier, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		first.clients[verifier].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return vote, nil
		}
		require.True(t, first.PollUsageChallengeAssigned(t.Context(), id).Applied)
		appliedVoteNonce := first.Nonce()
		wantBalance := firstSM.Balance()
		queueUsagePollTestML(t, first, keys, id)
		ml := composeUsageChallengeTestDiff(t, first)
		require.True(t, first.usageChallengeHistoryPending())
		require.NoError(t, first.Close())

		second, secondSM := restore()
		defer func() { require.NoError(t, second.Close()) }()
		second.AttachTimeoutSink(&usageChallengeSink{accept: true})
		require.Equal(t, ml.Nonce, second.Nonce())
		require.False(t, second.usageChallengeHistoryPending())
		second.FlushUsageChallengeHistory(t.Context())
		require.Equal(t, ml.Nonce, second.Nonce())
		recovered, ok := secondSM.Inference(id)
		require.True(t, ok)
		require.Equal(t, types.StatusFinished, recovered.Status)
		require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML, recovered.UsageChallengeClosure)
		stored, err := store.GetDiffs(s.escrowID, appliedVoteNonce, appliedVoteNonce)
		require.NoError(t, err)
		require.Len(t, stored, 1)
		require.True(t, proto.Equal(vote, stored[0].Txs[0].GetUsageChallengeVote().GetVote()))

		finalize := &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}
		require.NoError(t, second.finalizeDiffRound(t.Context(), []*types.DevshardTx{finalize}))
		for range keys {
			require.NoError(t, second.SendFinalizeRound(t.Context()))
		}
		final := secondSM.ExportState()
		require.Equal(t, types.PhaseSettlement, final.Phase)
		require.Equal(t, wantBalance, final.Balance)
		root, err := secondSM.ComputeStateRoot()
		require.NoError(t, err)
		preimage, err := proto.Marshal(&types.StateSignatureContent{EscrowId: s.escrowID, Nonce: second.Nonce(), StateRoot: root})
		require.NoError(t, err)
		sigs := make(map[uint32][]byte)
		for slot, key := range keys {
			sigs[uint32(slot)], err = key.Sign(preimage)
			require.NoError(t, err)
		}
		settlement, err := state.BuildSettlement(s.escrowID, *final, sigs, second.Nonce())
		require.NoError(t, err)
		verified, err := state.VerifySettlement(*settlement, s.group, s.verifier, final.WarmKeys)
		require.NoError(t, err)
		require.Equal(t, root, verified)
		require.Equal(t, rec.ActualCost, settlement.HostStats[rec.ExecutorSlot].Cost)
	})
}

// Test flow:
//  1. Present the same ML history twice.
//  2. Verify the duplicate consumes no nonce.
func TestUsageChallengeRepeatedMLHistoryDoesNotChargeAnotherNonce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, s.sm.ExportHeightSyncFloor())
		require.NoError(t, err)
		paid := s.sm.ExportState()
		paid.Config.FeePerNonce = 10
		require.NoError(t, s.sm.RestoreStateWithFloor(paid, floor))

		id, rec := openUsagePollTest(t, s, keys)
		verifier := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, verifier, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		s.clients[verifier].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return vote, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
		queueUsagePollTestML(t, s, keys, id)
		composeUsageChallengeTestDiff(t, s)
		before := s.sm.ExportState()
		history := composeUsageChallengeTestDiff(t, s)
		require.Len(t, history.Txs, 1)
		require.True(t, history.Txs[0].GetUsageChallengeVotes().GetClosedByMl())
		accounted := s.sm.ExportState()
		require.Equal(t, before.Fees+paid.Config.FeePerNonce, accounted.Fees)
		require.Equal(t, before.Balance-paid.Config.FeePerNonce, accounted.Balance)
		require.Equal(t, before.HostStats[rec.ExecutorSlot], accounted.HostStats[rec.ExecutorSlot])

		duplicate := proto.CloneOf(history.Txs[0])
		result, err := s.sendPendingDiff(t.Context(), []*types.DevshardTx{duplicate}, nil)
		require.NoError(t, err)
		require.Zero(t, result.Nonce)
		require.Equal(t, history.Nonce, s.Nonce())
		require.Equal(t, accounted, s.sm.ExportState())
	})
}

// Test flow:
//  1. Collect a single reply from a multi-slot verifier.
//  2. Check the group counts its entire weight.
func TestUsageChallengeGroupCountsAllSlotsOfOneAnswer(t *testing.T) {
	for _, tt := range []struct {
		name        string
		threshold   uint32
		invalidates bool
	}{
		{name: "three slots exceed two", threshold: 2, invalidates: true},
		{name: "three slots tie three", threshold: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, keys := multiSlotUsagePollSession(t, tt.threshold)
				id, rec := openUsagePollTest(t, s, keys)
				require.Equal(t, uint32(3), rec.ExecutorSlot)
				require.Equal(t, tt.threshold, s.sm.VoteThreshold())
				raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+2*state.UsageChallengeWindow.Milliseconds())

				vote := usagePollTestVote(t, s, keys, id, 0, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
				reply := make(chan struct{})
				var calls [3]int
				for slot := range calls {
					s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
						calls[slot]++
						<-reply
						return vote, nil
					}
				}
				silent := make(chan error, 1)
				s.clients[4].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					<-ctx.Done()
					silent <- ctx.Err()
					return nil, ctx.Err()
				}

				before := s.Nonce()
				done := make(chan UsageChallengePollResult, 1)
				go func() { done <- s.PollUsageChallengeGroup(t.Context(), id, false) }()
				synctest.Wait()
				close(reply)
				result := <-done
				require.Equal(t, 1, calls[0]+calls[1]+calls[2], "one RPC for the address with three slots")
				require.Len(t, silent, 1)
				got, live := s.sm.Inference(id)
				require.True(t, live)
				if tt.invalidates {
					require.ErrorIs(t, <-silent, context.Canceled, "the weighted reply ends the outstanding call early")
					require.True(t, result.Applied)
					require.Equal(t, before+1, s.Nonce())
					require.Equal(t, types.StatusInvalidated, got.Status)
					diff := s.diffs[len(s.diffs)-1]
					require.Len(t, diff.Txs, 1)
					batch := diff.Txs[0].GetUsageChallengeVotes()
					require.Equal(t, id, batch.GetInferenceId())
					require.Len(t, batch.GetVotes(), 1)
					require.True(t, proto.Equal(vote, batch.GetVotes()[0]))
				} else {
					require.ErrorIs(t, <-silent, context.DeadlineExceeded)
					require.Equal(t, UsageChallengePollRepeat, result.Outcome)
					require.False(t, result.Applied)
					require.Equal(t, before, s.Nonce())
					require.Equal(t, types.StatusFinished, got.Status)
				}
			})
		})
	}
}

func multiSlotUsagePollSession(t *testing.T, threshold uint32) (*Session, []*signing.Secp256k1Signer) {
	t.Helper()
	const escrowID, height = "escrow-1", uint64(100)
	multiSlot := testutil.MustGenerateKey(t)
	keys := []*signing.Secp256k1Signer{multiSlot, multiSlot, multiSlot, testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(keys)
	config := testutil.DefaultConfig(len(group))
	config.VoteThreshold = threshold
	owner := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()
	headers := headertime.New()
	stamp, hash := time.Now().UnixMilli(), []byte{0xaa}
	require.NoError(t, headers.Seed(height, hash, stamp))
	sm := statetest.MustStateMachine(t, escrowID, config, group, 1_000_000, owner.Address(), verifier,
		state.WithStateRootAndProtocolVersion("v7"), state.WithHeaderTimes(headers))
	clients := make([]HostClient, len(group))
	for slot := range clients {
		clients[slot] = &usagePollClient{ErrorClient: ErrorClient{Err: errors.New("broadcast unavailable")}}
	}
	s, err := NewSession(sm, owner, escrowID, group, clients, verifier,
		WithTimeoutSink(&usageChallengeSink{accept: true}), WithQuietSettleDelay(time.Hour), WithVerifierQueue(newVerifierHostQueue()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.SetChainMaxNonce(10_000)
	s.verifierQueue.slots[multiSlot.Address()] = &verifierSlotState{sem: make(chan struct{}, 3)}

	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(len(group)), Reason: string(heightsync.ReasonQuietSession),
	}}})
	heartbeat := composeUsageChallengeTestDiff(t, s)
	slot := uint32(heartbeat.Nonce % uint64(len(group)))
	ack := &types.MsgHeightAck{
		RefNonce: heartbeat.Nonce, SlotId: slot, ObservedHeight: height, ObservedBlockHash: hash,
		ObservedTimeMs: stamp, SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(keys[slot], ack))
	s.addPendingTx(&types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}})
	composeUsageChallengeTestDiff(t, s)
	return s, keys
}

// Test flow:
//  1. Return an assigned answer already in the applied state.
//  2. Verify it consumes no additional nonce.
func TestUsageChallengeAlreadyAppliedAssignedAnswerDoesNotSpendAnotherNonce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		assigned := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		other := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		vote := usagePollTestVote(t, s, keys, id, assigned, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		assignedCalls, otherCalls := 0, 0
		s.clients[assigned].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			assignedCalls++
			return vote, nil
		}
		s.clients[other].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			otherCalls++
			return nil, context.DeadlineExceeded
		}
		first := s.PollUsageChallengeAssigned(t.Context(), id)
		require.True(t, first.Applied)
		before := s.Nonce()
		require.True(t, proto.Equal(vote, s.diffs[len(s.diffs)-1].Txs[0].GetUsageChallengeVote().GetVote()))

		repeated := s.PollUsageChallengeAssigned(t.Context(), id)
		require.False(t, repeated.Applied)
		require.Equal(t, before, s.Nonce())
		round := s.PollUsageChallengeGroup(t.Context(), id, false)
		require.Equal(t, UsageChallengePollRepeat, round.Outcome)
		require.False(t, round.Applied)
		require.Equal(t, before, s.Nonce(), "the only signed answer already appears in a committed diff")
		require.Equal(t, 1, assignedCalls)
		require.Equal(t, 1, otherCalls)
	})
}

type usagePollErrorMissClient struct {
	*usagePollClient
	started chan struct{}
	release chan struct{}
}

func (c *usagePollErrorMissClient) VerifyErrorMiss(ctx context.Context, _ uint64, _ []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	close(c.started)
	select {
	case <-c.release:
		return false, nil, 0, nil, "", nil
	case <-ctx.Done():
		return false, nil, 0, nil, "", ctx.Err()
	}
}

// Test flow:
//  1. Fill the error miss queue before an assigned poll.
//  2. Check the poll waits for a free slot.
func TestUsageChallengeAssignedPollWaitsForErrorMissQueueSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		address := rec.UsageChallengeQueue[0]
		index := int(usagePollTestSlot(t, s, address))
		otherID := prepareNonce(t, s)
		if int(otherID%uint64(len(keys))) == index {
			otherID = prepareNonce(t, s)
		}
		client := &usagePollErrorMissClient{
			usagePollClient: s.clients[index].(*usagePollClient),
			started:         make(chan struct{}),
			release:         make(chan struct{}),
		}
		s.clients[index] = client
		s.verifierQueue.slots[address] = &verifierSlotState{sem: make(chan struct{}, 1)}
		vote := usagePollTestVote(t, s, keys, id, uint32(index), types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID)
		var usageCalls int
		client.verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			usageCalls++
			return vote, nil
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errorMissDone := make(chan error, 1)
		go func() {
			_, _, _, err := s.CollectErrorMissVotes(ctx, otherID, map[int]TimeoutVerifier{index: client}, nil, host.TimeoutArtifacts{})
			errorMissDone <- err
		}()
		synctest.Wait()
		select {
		case <-client.started:
		default:
			t.Fatal("error-miss RPC did not occupy the verifier slot")
		}
		usageDone := make(chan UsageChallengePollResult, 1)
		go func() { usageDone <- s.PollUsageChallengeAssigned(ctx, id) }()
		synctest.Wait()
		require.Zero(t, usageCalls, "the error-miss RPC still holds the slot")
		require.Empty(t, usageDone, "the usage poll must stay queued")

		close(client.release)
		require.NoError(t, <-errorMissDone)
		require.True(t, (<-usageDone).Applied)
		require.Equal(t, 1, usageCalls)
		require.Empty(t, s.verifierQueue.state(address).sem)
	})
}

// Test flow:
//  1. Lower the active cap after collecting group replies.
//  2. Check the session discards the pending answers.
func TestUsageChallengeGroupDropsCollectedAnswersWhenActiveNonceCapFalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 4)
		id, rec := openUsagePollTest(t, s, keys)
		require.NotZero(t, rec.ActualCost)
		raiseUsagePollTestFloor(t, s, keys, rec.UsageChallengeOpenedAtMs+3*state.UsageChallengeWindow.Milliseconds())
		first := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		second := usagePollTestSlot(t, s, rec.UsageChallengeQueue[1])
		last := usagePollTestSlot(t, s, rec.UsageChallengeQueue[2])
		answers := []*types.UsageChallengeVote{
			usagePollTestVote(t, s, keys, id, first, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION),
			usagePollTestVote(t, s, keys, id, second, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER),
		}
		for _, answer := range answers {
			s.clients[answer.VoterSlot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				return answer, nil
			}
		}
		late := usagePollTestVote(t, s, keys, id, last, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		canceled := make(chan error, 1)
		s.clients[last].(*usagePollClient).verify = func(ctx context.Context, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			<-ctx.Done()
			canceled <- ctx.Err()
			return late, nil
		}

		nonce := s.Nonce()
		before := s.sm.ExportState()
		sink := usagePollTestSink(s)
		eventStart := len(sink.challengeEvents)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan UsageChallengePollResult, 1)
		go func() { done <- s.PollUsageChallengeGroup(ctx, id, false) }()
		synctest.Wait()
		s.mu.Lock()
		var collected []*types.UsageChallengeVote
		if poll := s.usageChallengePolls[id]; poll != nil {
			for _, answer := range answers {
				collected = append(collected, poll.votes[keys[answer.VoterSlot].Address()])
			}
		}
		s.mu.Unlock()
		require.Len(t, collected, len(answers))
		for i, answer := range answers {
			require.True(t, proto.Equal(answer, collected[i]), "the answer must be recorded before the cap changes")
		}
		require.Empty(t, done, "the last request is still in flight")

		s.SetChainMaxNonce(uint32(nonce + types.FinalizeNonceReserve(len(keys))))
		s.PruneUsageChallengePolls()
		synctest.Wait()
		require.Len(t, done, 1, "the new cap cancels the group without waiting for the RPC deadline")
		require.Equal(t, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: "nonce_cap_reached"}, <-done)
		require.Len(t, canceled, 1)
		require.ErrorIs(t, <-canceled, context.Canceled)
		var refused []UsageChallengeEvent
		for _, answer := range answers {
			refused = append(refused, UsageChallengeEvent{
				EscrowID: s.escrowID, Nonce: id, Reason: rec.UsageChallengeReason,
				Stage: UsageChallengeRefused, Detail: "nonce_cap_reached", Outcome: answer.Outcome, VoteReason: answer.Reason,
			})
		}
		require.ElementsMatch(t, refused, sink.challengeEvents[eventStart:])
		require.Equal(t, nonce, s.Nonce())
		after := s.sm.ExportState()
		require.Equal(t, before.Balance, after.Balance)
		require.Equal(t, before.HostStats[rec.ExecutorSlot].Cost, after.HostStats[rec.ExecutorSlot].Cost)
		got := after.Inferences[id]
		require.NotNil(t, got)
		require.Equal(t, rec.ActualCost, got.ActualCost)
		require.Equal(t, types.StatusFinished, got.Status)
		require.Zero(t, got.UsageChallengeClosure)
	})
}

type usagePollSendRecorder struct {
	requests []host.HostRequest
}

func (c *usagePollSendRecorder) Send(_ context.Context, req host.HostRequest, _ io.Writer, _ func(*host.HostResponse)) (*host.HostResponse, error) {
	c.requests = append(c.requests, req)
	return &host.HostResponse{Nonce: req.Nonce}, nil
}

// Test flow:
//  1. Prepare a Start before ML history arrives.
//  2. Verify the prepared diff remains unchanged.
func TestUsageChallengeMLHistoryDoesNotChangeAnAlreadyPreparedStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, keys := usagePollTestSession(t, 3)
		id, rec := openUsagePollTest(t, s, keys)
		assigned := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, s, keys, id, assigned, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		s.clients[assigned].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			return vote, nil
		}
		require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
		prepared, err := s.PrepareInference(t.Context(), InferenceParams{
			Prompt: testutil.TestPrompt, Model: "llama", InputLength: 100,
			MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix(),
		})
		require.NoError(t, err)
		require.Len(t, prepared.diff.Txs, 1)
		require.NotNil(t, prepared.diff.Txs[0].GetStartInference())
		wantStart := proto.Clone(prepared.diff.Txs[0])
		wantSig, wantRoot := bytes.Clone(prepared.diff.UserSig), bytes.Clone(prepared.diff.PostStateRoot)
		wantNonce := prepared.Nonce()
		wantPayload := prepared.Payload()
		wantPayload.Prompt = bytes.Clone(wantPayload.Prompt)
		recorder := &usagePollSendRecorder{}
		s.clients[prepared.HostIdx()] = recorder

		queueUsagePollTestML(t, s, keys, id)
		ml := composeUsageChallengeTestDiff(t, s)
		require.Equal(t, wantNonce+1, ml.Nonce)
		pending := s.PendingTxs()
		require.Len(t, pending, 1)
		require.Equal(t, id, pending[0].GetUsageChallengeVotes().GetInferenceId())
		require.True(t, pending[0].GetUsageChallengeVotes().GetClosedByMl())

		_, err = s.SendOnly(t.Context(), prepared, nil, nil)
		require.NoError(t, err)
		require.Len(t, recorder.requests, 1, "no separate history delivery before the client request")
		sent := recorder.requests[0]
		require.Equal(t, wantNonce, sent.Nonce)
		require.Equal(t, wantPayload, sent.Payload)
		require.NotEmpty(t, sent.Diffs)
		for _, diff := range sent.Diffs {
			for _, tx := range diff.Txs {
				require.False(t, tx.GetUsageChallengeVotes().GetClosedByMl())
			}
		}
		start := sent.Diffs[len(sent.Diffs)-1]
		require.Equal(t, wantNonce, start.Nonce)
		require.Len(t, start.Txs, 1)
		require.True(t, proto.Equal(wantStart, start.Txs[0]))
		require.Equal(t, wantSig, start.UserSig)
		require.Equal(t, wantRoot, start.PostStateRoot)
		require.Equal(t, ml.Nonce, s.Nonce(), "sending the prepared request must not compose another diff")
		require.True(t, s.usageChallengeHistoryPending())
	})
}
