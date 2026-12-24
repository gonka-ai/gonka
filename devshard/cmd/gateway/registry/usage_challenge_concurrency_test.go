package registry

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"common/chainoracle/blocks"
	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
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

const (
	usageConcurrencyHostCount   = 3
	usageConcurrencyBalance     = 1_000_000
	usageConcurrencyDisputes    = 10
	usageConcurrencyVoteDelay   = 5 * time.Second
	usageConcurrencyCheckTime   = state.UsageChallengeWindow - 10*time.Second
	usageConcurrencySweepBudget = 8
)

type usageConcurrencyVerifier struct {
	acceptingVoter
	machine  *state.StateMachine
	polls    *sync.Map
	votes    *sync.Map
	voteGate *voteGate
}

func (v *usageConcurrencyVerifier) VerifyUsageChallenge(ctx context.Context, nonce uint64, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	value, found := v.polls.Load(nonce)
	if !found {
		return nil, context.Canceled
	}
	gate := value.(*voteGate)
	gate.active.Add(1)
	defer gate.active.Add(-1)
	select {
	case <-gate.released:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	record, found := v.machine.Inference(nonce)
	if !found {
		return nil, types.ErrInferenceNotFound
	}
	vote := &types.UsageChallengeVote{
		VoterSlot: v.slot,
		Method:    types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU,
		Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID,
	}
	preimage, err := types.UsageChallengeVotePreimage(longResponseEscrowID, nonce, record.ResponseHash, vote)
	if err != nil {
		return nil, err
	}
	vote.Signature, err = v.signer.Sign(preimage)
	return vote, err
}

func (v *usageConcurrencyVerifier) VerifyTimeout(ctx context.Context, nonce uint64, reason types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	v.votes.LoadOrStore(nonce, time.Now())
	v.voteGate.active.Add(1)
	defer v.voteGate.active.Add(-1)
	select {
	case <-v.voteGate.released:
	case <-ctx.Done():
		return false, nil, v.slot, nil, ctx.Err().Error(), ctx.Err()
	}
	return v.acceptingVoter.VerifyTimeout(ctx, nonce, reason, payload, diffs, artifacts)
}

func usageConcurrencyEscrow(t *testing.T, limit int, polls, votes *sync.Map, execution *voteGate) longResponseEscrow {
	t.Helper()
	signers := make([]*signing.Secp256k1Signer, usageConcurrencyHostCount)
	for index := range signers {
		signers[index] = testutil.MustGenerateKey(t)
	}
	group := testutil.MakeGroup(signers)
	configuration := testutil.DefaultConfig(len(group))
	configuration.InferenceSealGraceNonces = votingChainLimit
	creator := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()
	header := blocks.HashOnlyHeader(floorStartHeight, time.UnixMilli(floorStartHeight*testutil.HeightClockBlockMs), floorChainID, []byte{floorBlockHashMarker})
	headers := headertime.New()
	headers.Observe(header, headertime.OriginChain, true)
	options := []state.SMOption{state.WithVersion("v7"), state.WithHeaderTimes(headers)}
	machine := statetest.MustStateMachine(t, longResponseEscrowID, configuration, group, usageConcurrencyBalance, creator.Address(), verifier, options...)
	clients := make([]user.HostClient, len(group))
	for index, signer := range signers {
		hostMachine := statetest.MustStateMachine(t, longResponseEscrowID, configuration, group, usageConcurrencyBalance, creator.Address(), verifier, options...)
		node, err := host.NewHost(hostMachine, signer, stub.NewInferenceEngine(), longResponseEscrowID, group, nil, host.WithGrace(100), host.WithChainOracle(&presentOracle{header: header}))
		require.NoError(t, err)
		t.Cleanup(node.Close)
		clients[index] = &usageConcurrencyVerifier{
			acceptingVoter: acceptingVoter{HostClient: &user.InProcessClient{Host: node}, signer: signer, slot: group[index].SlotID},
			machine:        machine,
			polls:          polls,
			votes:          votes,
			voteGate:       execution,
		}
	}
	session, err := user.NewSession(machine, creator, longResponseEscrowID, group, clients, verifier,
		user.WithDisableHeightSyncHeartbeat(true), user.WithQuietSettleDelay(time.Hour),
		user.WithObservedHeight(func() (uint64, []byte, bool) { return floorStartHeight, []byte{floorBlockHashMarker}, true }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	handle := NewSessionHandle(session, machine).(sessionHandle)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return limit }, DriveEvery: time.Second})
	registry := New(Deps{ServingSessions: serving(handle), Timeouts: schedule, DriveEvery: time.Second})
	t.Cleanup(func() {
		schedule.Stop(context.WithoutCancel(t.Context()))
		require.NoError(t, registry.Close())
	})
	registry.ShareChainMaxNonce(votingChainLimit)
	require.NoError(t, registry.Add(t.Context(), longResponseEscrowID, votingModel))
	require.NoError(t, session.DriveTimeoutFloor(t.Context()))
	floor, err := machine.TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, header.Time.UnixMilli(), floor)
	return longResponseEscrow{registry: registry, handle: handle, session: session, machine: machine, signers: signers}
}

func openUsageConcurrencyDispute(t *testing.T, escrow longResponseEscrow, polls *sync.Map, gate *voteGate, claimed bool) (uint64, func()) {
	t.Helper()
	nonce := escrow.session.Nonce() + 1
	polls.Store(nonce, gate)
	unclaim := escrow.registry.Schedule().Claim(longResponseEscrowID, nonce)
	t.Cleanup(unclaim)
	_, err := escrow.session.SendInference(t.Context(), user.InferenceParams{
		Model: votingModel, Prompt: testutil.TestPrompt, InputLength: floorBootstrapInput,
		MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix(),
	})
	require.NoError(t, err)
	require.NoError(t, escrow.session.DrainUnpinnedPending(t.Context()))
	escrow.session.BindServedStream(nonce, user.ServedStreamFacts{Hashes: [][32]byte{{0xff}}}, user.UsageChallengeEligible)
	require.NoError(t, escrow.session.DrainUnpinnedPending(t.Context()))
	record, live := escrow.machine.Inference(nonce)
	require.True(t, live)
	require.True(t, state.UsageChallengeInProgress(record), "the fixture must open a real usage challenge")
	step, ready := escrow.session.UsageChallengePollStep(nonce)
	require.Equal(t, user.UsageChallengePollReady, ready.Outcome)
	require.True(t, step.Due())
	require.False(t, step.Group)
	require.Equal(t, state.UsageChallengeWindow, state.UsageChallengeWindowRemaining(step.EndMs, step.FloorMs))
	if !claimed {
		unclaim()
	}
	return nonce, unclaim
}

// Test flow:
//  1. Hold ten assigned CPU verifiers until their RPC deadlines and arm an execution vote five seconds later.
//  2. Verify that every poll reaches its verifier and that the execution RPC starts at its deadline, while a stale vote on a disputed nonce waits.
//  3. Add another dispute and check that it waits at the combined per-escrow cap until the running polls reach their RPC deadlines.
func TestUsageChallengesShareTheScheduleWithExecutionVotes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2 * (usageConcurrencyDisputes + 1)
		var polls, votes sync.Map
		execution := newVoteGate()
		defer execution.open()
		escrow := usageConcurrencyEscrow(t, limit, &polls, &votes, execution)
		confirmedAt := time.Now().Add(usageConcurrencyVoteDelay - time.Duration(escrow.machine.Config().ExecutionTimeout)*time.Second - user.TimeoutBuffer)
		unclaimExecution := escrow.registry.Schedule().Claim(longResponseEscrowID, escrow.session.Nonce()+1)
		defer unclaimExecution()
		executionNonce := confirmOnTheCurrentFloor(t, escrow, confirmedAt.Unix(), false)
		require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, executionNonce))
		unclaimExecution()
		synctest.Wait()
		_, deadline := escrow.session.TimeoutDeadline(executionNonce, time.Time{})
		require.Equal(t, usageConcurrencyVoteDelay, time.Until(deadline))
		start := time.Now()
		gates := make([]*voteGate, usageConcurrencyDisputes)
		var firstNonce uint64
		for index := range gates {
			gates[index] = newVoteGate()
			defer gates[index].open()
			nonce, _ := openUsageConcurrencyDispute(t, escrow, &polls, gates[index], false)
			if index == 0 {
				firstNonce = nonce
				synctest.Wait()
				require.EqualValues(t, 1, gates[index].active.Load(), "the first dispute must be polling before the others become due")
			}
		}
		synctest.Wait()
		require.True(t, start.Equal(time.Now()), "opening disputes must not advance the fake clock")
		var sameNonceRan atomic.Bool
		staleVote := escrow.registry.ExecutionRun(longResponseEscrowID, firstNonce, nil)
		require.True(t, escrow.registry.Schedule().Register(timeouts.Action{
			EscrowID: longResponseEscrowID, Nonce: firstNonce, Kind: timeouts.Execution,
			Run: func(ctx context.Context) timeouts.Result {
				sameNonceRan.Store(true)
				return staleVote(ctx)
			},
		}))
		synctest.Wait()
		time.Sleep(time.Until(deadline))
		synctest.Wait()
		asked, found := votes.Load(executionNonce)
		require.True(t, found, "the execution vote must reach its verifier at the deadline while CPU polls run")
		require.True(t, deadline.Equal(asked.(time.Time)), "the first execution RPC must start at its deadline")
		require.False(t, sameNonceRan.Load(), "a vote cannot run beside its own nonce's poll")
		require.Positive(t, execution.active.Load())
		for _, gate := range gates {
			require.EqualValues(t, 1, gate.active.Load(), "each assigned CPU poll must reach its verifier concurrently")
		}

		extra := newVoteGate()
		defer extra.open()
		openUsageConcurrencyDispute(t, escrow, &polls, extra, false)
		synctest.Wait()
		require.Zero(t, extra.active.Load(), "ten polls and one vote fill this escrow's eleven slots")
		time.Sleep(time.Until(start.Add(usageConcurrencyCheckTime)))
		synctest.Wait()
		for _, gate := range gates {
			require.EqualValues(t, 1, gate.active.Load(), "each assigned verifier is still waiting at the check cutoff")
		}
		require.Zero(t, extra.active.Load())
		require.False(t, sameNonceRan.Load())
		time.Sleep(time.Until(start.Add(state.UsageChallengeWindow)))
		synctest.Wait()
		for _, gate := range gates {
			require.Zero(t, gate.active.Load(), "the full RPC deadline releases the poll's slot")
		}
		require.EqualValues(t, 1, extra.active.Load(), "a released slot admits the next dispute")
		require.True(t, sameNonceRan.Load(), "the stale vote runs after the CPU poll releases the nonce")
	})
}

type usageSweepResult struct {
	due, applied, failed int
	err                  error
}

// Test flow:
//  1. Hold two due assigned polls inside their RPCs and claim a third due dispute.
//  2. Queue finalize directly, verify it waits for the running polls, then cancel it.
//  3. Queue the pre-finalize sweep and then finalize; release the third claim and verify it cannot start beside the queued sweep.
//  4. Release the two running polls in turn, then verify the sweep runs the third under its exclusive lock before finalize.
//  5. Check every dispute has a CPU closure while the finalize journal is blocked, then let finalize reach settlement.
func TestFinalizeWaitsForRunningUsageChallengesAndTheSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2 * usageConcurrencyHostCount
		var polls, votes sync.Map
		execution := newVoteGate()
		defer execution.open()
		escrow := usageConcurrencyEscrow(t, limit, &polls, &votes, execution)
		first, second, third := newVoteGate(), newVoteGate(), newVoteGate()
		defer first.open()
		defer second.open()
		defer third.open()
		firstNonce, _ := openUsageConcurrencyDispute(t, escrow, &polls, first, false)
		synctest.Wait()
		require.EqualValues(t, 1, first.active.Load())
		secondNonce, _ := openUsageConcurrencyDispute(t, escrow, &polls, second, false)
		thirdNonce, unclaim := openUsageConcurrencyDispute(t, escrow, &polls, third, true)
		synctest.Wait()
		require.EqualValues(t, 1, first.active.Load())
		require.EqualValues(t, 1, second.active.Load(), "both disputes must be running before the sweep queues")

		hold := newVoteGate()
		defer hold.open()
		journal := &blockedCompletionJournal{released: hold.released}
		escrow.session.SetInferenceCompletionStore(journal)
		directContext, cancelDirect := context.WithCancel(t.Context())
		defer cancelDirect()
		directFinalize := startFinalize(directContext, escrow.registry)
		require.Empty(t, directFinalize)
		require.False(t, journal.entered.Load(), "finalize must wait for the running polls even without a sweep")
		cancelDirect()
		synctest.Wait()
		require.Len(t, directFinalize, oneResult)
		require.ErrorIs(t, <-directFinalize, context.Canceled)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		swept := make(chan usageSweepResult, oneResult)
		go func() {
			due, applied, failed, err := escrow.registry.SweepBeforeFinalize(ctx, longResponseEscrowID, usageConcurrencySweepBudget)
			swept <- usageSweepResult{due: due, applied: applied, failed: failed, err: err}
		}()
		synctest.Wait()
		finalized := startFinalize(ctx, escrow.registry)
		unclaim()
		synctest.Wait()
		require.Zero(t, third.active.Load(), "the queued exclusive sweep keeps new shares out")
		require.Empty(t, swept)
		require.Empty(t, finalized)
		require.False(t, journal.entered.Load())

		first.open()
		synctest.Wait()
		require.Zero(t, first.active.Load())
		require.EqualValues(t, 1, second.active.Load())
		require.Zero(t, third.active.Load())
		require.Empty(t, swept)
		require.False(t, journal.entered.Load())

		second.open()
		synctest.Wait()
		require.EqualValues(t, 1, third.active.Load(), "the exclusive sweep must flush the due dispute")
		require.False(t, journal.entered.Load(), "finalize cannot start while the sweep is polling")
		require.Equal(t, types.PhaseActive, escrow.handle.Phase())
		third.open()
		synctest.Wait()
		require.Len(t, swept, oneResult)
		require.Equal(t, usageSweepResult{due: oneResult, applied: oneResult}, <-swept)
		require.True(t, journal.entered.Load())
		admitted := escrow.handle.finalizing.TryShare()
		if admitted {
			escrow.handle.finalizing.Unshare()
		}
		require.False(t, admitted)
		for _, nonce := range []uint64{firstNonce, secondNonce, thirdNonce} {
			record, live := escrow.machine.Inference(nonce)
			require.True(t, live)
			require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, record.UsageChallengeClosure)
		}
		hold.open()
		requireSettlement(t, escrow, finalized)
	})
}
