package registry

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/quorum"
	"devshard/cmd/gateway/timeouts"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
	"devshard/user"
)

const (
	votingModel      = "llama"
	votingChainLimit = 1_700
	oneResult        = 1
	oneEscrow        = 1
	oneNonce         = 1
	pairedVotes      = 2
	silentSlot       = 0
	receiptAge       = 2 * time.Hour
)

type voteGate struct {
	released <-chan struct{}
	open     func()
	active   atomic.Int64
	accept   bool
}

type controlledVerifier struct {
	diffOnlyVoter
	gateFor func(uint32, uint64, types.TimeoutReason) *voteGate
	closed  atomic.Bool
}

func newVoteGate() *voteGate {
	released := make(chan struct{})
	return &voteGate{released: released, open: sync.OnceFunc(func() { close(released) })}
}

func (v *controlledVerifier) Close() {
	v.closed.Store(true)
}

func (v *controlledVerifier) VerifyTimeout(ctx context.Context, nonce uint64, kind types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	if gate := v.gateFor(v.slot, nonce, kind); gate != nil {
		gate.active.Add(1)
		defer gate.active.Add(-1)
		select {
		case <-ctx.Done():
			return false, nil, v.slot, nil, ctx.Err().Error(), ctx.Err()
		case <-gate.released:
		}
		if gate.accept {
			return v.acceptingVoter.VerifyTimeout(ctx, nonce, kind, payload, diffs, artifacts)
		}
	}
	reject := rejectingVoter{HostClient: v.HostClient, slot: v.slot}
	return reject.VerifyTimeout(ctx, nonce, kind, payload, diffs, artifacts)
}

func controlledEscrow(t *testing.T, gateFor func(uint32, uint64, types.TimeoutReason) *voteGate) longResponseEscrow {
	t.Helper()
	var stripPayloads atomic.Bool
	escrow := newVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return &controlledVerifier{
			diffOnlyVoter: diffOnlyVoter{acceptingVoter: voter, strippingPayloads: &stripPayloads},
			gateFor:       gateFor,
		}
	})
	stripPayloads.Store(true)
	return escrow
}

func newVoteRegistry(t *testing.T, factory SessionFactory, rehydrated escrowObserver) *Registry {
	t.Helper()
	limit := int(config.Defaults().Engine.MaxConcurrentTimeoutVotes)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return limit }})
	t.Cleanup(func() { schedule.Stop(context.WithoutCancel(t.Context())) })
	registry := New(Deps{ServingSessions: factory, Timeouts: schedule, Rehydrated: rehydrated})
	registry.ShareChainMaxNonce(votingChainLimit)
	return registry
}

func registerRefusal(t *testing.T, registry *Registry, escrowID string, nonce uint64) {
	t.Helper()
	require.True(t, registry.Schedule().Register(timeouts.Action{
		EscrowID: escrowID,
		Nonce:    nonce,
		Kind:     types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		Run:      registry.RefusalRun(escrowID, nonce, testutil.TestPrompt, false),
	}))
}

func startFinalize(ctx context.Context, registry *Registry) <-chan error {
	result := make(chan error, oneResult)
	go func() { result <- registry.Finalize(ctx, longResponseEscrowID) }()
	synctest.Wait()
	return result
}

func deliverLateReceipt(t *testing.T, escrow longResponseEscrow, nonce uint64) {
	t.Helper()
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	stamp := testutil.ReceiptStamp{
		Height: record.StartedAtHeight, Hash: []byte{floorBlockHashMarker},
		TimeMs:    int64(record.StartedAtHeight) * testutil.HeightClockBlockMs,
		StartedAt: record.StartedAt, ConfirmedAt: time.Now().Add(-receiptAge).Unix(),
	}
	signature := testutil.SignExecutorReceipt(t, escrow.signers[record.ExecutorSlot], longResponseEscrowID, nonce, record.PromptHash, record.Model, record.InputLength, record.MaxTokens, stamp)
	require.NoError(t, escrow.session.ProcessResponse(int(record.ExecutorSlot), &host.HostResponse{
		Nonce: nonce, Receipt: signature, ConfirmedAt: stamp.ConfirmedAt,
		ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
	}, nonce))
	require.NoError(t, escrow.session.SendPendingDiff(t.Context()))
	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))
}

func recordedTimeout(t *testing.T, escrow longResponseEscrow, nonce uint64, reports []VoteProgress) accounting.PersistedNonce {
	t.Helper()
	book := accounting.NewBook(time.Now)
	require.NoError(t, book.OpenEscrow(accounting.EscrowMetadata{EscrowID: longResponseEscrowID, Slots: escrow.machine.SnapshotStateNoInferences().Group}))
	for _, report := range reports {
		require.Equal(t, nonce, report.Nonce)
		kind := engine.TimeoutKindExecution
		if report.Kind == types.TimeoutReason_TIMEOUT_REASON_REFUSED {
			kind = engine.TimeoutKindRefused
		}
		action, reason := engine.TimeoutActionStarted, engine.TimeoutReasonNone
		if report.Stage == VoteGaveUp {
			require.Equal(t, user.TimeoutOutcomeInsufficientVotes, report.Outcome)
			action, reason = engine.TimeoutActionFailed, engine.TimeoutReasonNotApplied
		} else {
			require.Equal(t, VoteStarted, report.Stage)
		}
		require.NoError(t, book.RecordTimeout(report.EscrowID, nonce, kind, action, reason))
	}
	snapshot := book.Snapshot()
	require.Len(t, snapshot.Escrows, oneEscrow)
	require.Len(t, snapshot.Escrows[0].Nonces, oneNonce)
	return snapshot.Escrows[0].Nonces[0]
}

// Test flow:
//  1. Hold a pending nonce's scheduled refusal at the verifiers.
//  2. Deliver a signed late receipt and observe whether execution verification starts before refusal returns.
//  3. Reject the refusal and replay the ordered reports into the accounting book.
//  4. Assert that the votes never overlap and a stale refusal cannot overwrite the execution start.
func TestExecutionWaitsForRefusalAfterHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refusal, execution := newVoteGate(), newVoteGate()
		defer refusal.open()
		defer execution.open()
		escrow := controlledEscrow(t, func(_ uint32, _ uint64, kind types.TimeoutReason) *voteGate {
			if kind == types.TimeoutReason_TIMEOUT_REASON_REFUSED {
				return refusal
			}
			return execution
		})
		registry := newVoteRegistry(t, serving(escrow.handle), nil)
		reports := &progressLog{}
		registry.SetVoteReport(reports.record)
		require.NoError(t, registry.Add(t.Context(), longResponseEscrowID, votingModel))
		nonce := pendingNonce(t, escrow)
		require.NoError(t, escrow.session.CatchUpAllHosts(t.Context()))
		raisePastExecutionMark(t, escrow)
		registerRefusal(t, registry, longResponseEscrowID, nonce)
		synctest.Wait()
		require.Positive(t, refusal.active.Load())

		deliverLateReceipt(t, escrow, nonce)
		synctest.Wait()
		overlap := refusal.active.Load() > 0 && execution.active.Load() > 0
		refusal.open()
		synctest.Wait()
		require.Zero(t, refusal.active.Load())
		require.Positive(t, execution.active.Load())
		require.Equal(t, pairedVotes, countStage(reports.stages(), VoteStarted))
		record := recordedTimeout(t, escrow, nonce, reports.steps)
		require.True(t, !overlap && record.TimeoutKind == engine.TimeoutKindExecution && record.TimeoutAction == engine.TimeoutActionStarted,
			"nonce %d: overlap = %t, reports = %+v, recorded timeout = %+v, want serialized votes and execution started", nonce, overlap, reports.steps, record)
		require.Equal(t, []VoteStage{VoteStarted, VoteGaveUp, VoteStarted}, reports.stages())
	})
}

// Test flow:
//  1. Recover two due executions and hold their schedule claims until settlement publishes the temporary session.
//  2. Admit both votes, let finalize queue behind them and cancel settlement.
//  3. Check for closed clients before either vote finishes and again after the first finishes.
//  4. Assert that cancellation closes the session only once its users have finished.
func TestSettlementKeepsTheRecoveredSessionOpenForRunningVotes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newVoteGate(), newVoteGate()
		defer first.open()
		defer second.open()
		gates := make(map[uint64]*voteGate)
		escrow := controlledEscrow(t, func(_ uint32, nonce uint64, _ types.TimeoutReason) *voteGate { return gates[nonce] })
		published := newVoteGate()
		defer published.open()
		registry := newVoteRegistry(t, serving(escrow.handle), func(string, EscrowSession) { <-published.released })
		releases := make([]func(), 0, pairedVotes)
		for _, gate := range []*voteGate{first, second} {
			nonce := startedConfirmedAt(t, escrow, time.Now().Add(-receiptAge).Unix(), true)
			gates[nonce] = gate
			releases = append(releases, registry.Schedule().Claim(longResponseEscrowID, nonce))
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := startFinalize(ctx, registry)
		for _, release := range releases {
			release()
		}
		synctest.Wait()
		require.Positive(t, first.active.Load())
		require.Positive(t, second.active.Load())
		published.open()
		synctest.Wait()
		require.Empty(t, result)
		cancel()
		synctest.Wait()
		closedDuringVotes := false
		for _, client := range escrow.session.Clients() {
			closedDuringVotes = closedDuringVotes || client.(*controlledVerifier).closed.Load()
		}
		require.Positive(t, first.active.Load())
		require.Positive(t, second.active.Load())
		first.open()
		synctest.Wait()
		require.Zero(t, first.active.Load())
		require.Positive(t, second.active.Load())
		for _, client := range escrow.session.Clients() {
			require.False(t, client.(*controlledVerifier).closed.Load(), "settlement closed verifier clients before the last vote finished")
		}
		second.open()
		synctest.Wait()
		require.Len(t, result, oneResult)
		require.ErrorIs(t, <-result, context.Canceled)
		for _, client := range escrow.session.Clients() {
			require.True(t, client.(*controlledVerifier).closed.Load())
		}
		require.False(t, closedDuringVotes, "settlement closed verifier clients while both recovered votes were still inside VerifyTimeout")
	})
}

func startedNonces(reports []VoteProgress, escrowID string) map[uint64]bool {
	nonces := make(map[uint64]bool)
	for _, report := range reports {
		if report.EscrowID == escrowID && report.Stage == VoteStarted {
			nonces[report.Nonce] = true
		}
	}
	return nonces
}

// Test flow:
//  1. Prepare a full schedule of distinct refusals that all need the same silent verifier.
//  2. Submit them from one escrow and count starts separately from calls admitted by that verifier.
//  3. Submit a due refusal from another escrow and check whether it starts before the verifier answers.
//  4. Release the verifier and check that the second vote was runnable.
func TestOneEscrowLeavesRoomForAnotherEscrowsVote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silent := newVoteGate()
		defer silent.open()
		escrow := controlledEscrow(t, func(slot uint32, _ uint64, _ types.TimeoutReason) *voteGate {
			if slot == silentSlot {
				return silent
			}
			return nil
		})
		other, journal := journaledStartedNonce(t)
		otherNonces := journal.nonces()
		require.Len(t, otherNonces, oneNonce)
		otherNonce := otherNonces[0]
		registry := newVoteRegistry(t, func(_ context.Context, escrowID string) (EscrowSession, error) {
			if escrowID == forcedFinalizeEscrow {
				return other, nil
			}
			return escrow.handle, nil
		}, nil)
		reports := &progressLog{}
		registry.SetVoteReport(reports.record)
		require.NoError(t, registry.Add(t.Context(), longResponseEscrowID, votingModel))
		require.NoError(t, registry.Add(t.Context(), forcedFinalizeEscrow, votingModel))

		limit := int(config.Defaults().Engine.MaxConcurrentTimeoutVotes)
		nonces := make([]uint64, 0, limit)
		for range limit * len(escrow.signers) {
			nonce := pendingNonce(t, escrow)
			if quorum.ExecutorSlot(nonce, len(escrow.signers)) != silentSlot {
				nonces = append(nonces, nonce)
			}
			if len(nonces) == limit {
				break
			}
		}
		require.Len(t, nonces, limit)
		raisePastRefusalMark(t, escrow)
		for _, nonce := range nonces {
			registerRefusal(t, registry, longResponseEscrowID, nonce)
		}
		synctest.Wait()
		started := len(startedNonces(reports.steps, longResponseEscrowID))
		require.Positive(t, started)
		require.Len(t, reports.steps, started)
		inFlight := silent.active.Load()
		require.Equal(t, int64(min(started, user.MaxConcurrentVerifierRPCs)), inFlight)

		registerRefusal(t, registry, forcedFinalizeEscrow, otherNonce)
		synctest.Wait()
		startedBeforeRelease := startedNonces(reports.steps, forcedFinalizeEscrow)[otherNonce]
		silent.open()
		synctest.Wait()
		require.True(t, startedNonces(reports.steps, forcedFinalizeEscrow)[otherNonce], "second refusal must be due and runnable")
		require.True(t, startedBeforeRelease, "second escrow waited for release with %d/%d first-escrow votes running and %d calls at the silent host", started, limit, inFlight)
	})
}
