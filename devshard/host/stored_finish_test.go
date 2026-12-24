package host

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

const (
	storedFinishInference   = uint64(1)
	storedFinishExecutor    = 1
	storedFinishVoter       = 2
	storedFinishConfirmedAt = int64(1000)
	storedFinishWait        = 5 * time.Second
)

type storingEngine struct {
	mu       sync.Mutex
	answer   devshard.ExecuteResult
	isStored bool
	runs     int
	reads    int
	failing  int
	reading  chan struct{}
	release  chan struct{}
}

func (e *storingEngine) Execute(ctx context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	if req.Recovery == devshard.RecoveryStoredOnly {
		return e.read(ctx)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.isStored {
		e.runs++
		e.isStored = true
	}
	answer := e.answer
	return &answer, nil
}

func (e *storingEngine) read(ctx context.Context) (*devshard.ExecuteResult, error) {
	e.mu.Lock()
	e.reads++
	e.mu.Unlock()
	if e.reading != nil {
		e.reading <- struct{}{}
		select {
		case <-e.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failing > 0 {
		e.failing--
		return nil, errors.New("storage is not ready")
	}
	if !e.isStored {
		return nil, devshard.ErrNoStoredResponse
	}
	answer := e.answer
	return &answer, nil
}

func (e *storingEngine) counts() (runs, reads int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runs, e.reads
}

func (e *storingEngine) store() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.isStored = true
}

func (e *storingEngine) holdReads() (release func()) {
	e.reading = make(chan struct{}, 1)
	e.release = make(chan struct{})
	return sync.OnceFunc(func() { close(e.release) })
}

type storedFinishEscrow struct {
	hosts   []*signing.Secp256k1Signer
	user    *signing.Secp256k1Signer
	start   types.Diff
	confirm types.Diff
	engine  *storingEngine
}

func newStoredFinishEscrow(t *testing.T) *storedFinishEscrow {
	t.Helper()
	escrow := &storedFinishEscrow{
		hosts: []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)},
		user:  testutil.MustGenerateKey(t),
		engine: &storingEngine{answer: devshard.ExecuteResult{
			ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash, InputTokens: 7, OutputTokens: 3,
		}},
	}
	receipt := testutil.SignExecutorReceipt(t, escrow.hosts[storedFinishExecutor], "escrow-1", storedFinishInference,
		testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens, 1000, storedFinishConfirmedAt)
	escrow.start = testutil.SignDiff(t, escrow.user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(storedFinishInference)})
	escrow.confirm = testutil.SignDiff(t, escrow.user, "escrow-1", 2, []*types.DevshardTx{
		{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: storedFinishInference, ExecutorSig: receipt, ConfirmedAt: storedFinishConfirmedAt,
		}}},
	})
	return escrow
}

func (e *storedFinishEscrow) openHost(t *testing.T, slot int, diffs ...types.Diff) *Host {
	t.Helper()
	h := newTestHost(t, slot, e.hosts, e.user, 100000, 100)
	h.engine = e.engine
	h.storedResponse = func(context.Context, string, uint64, uint64) ([]byte, error) { return nil, nil }
	_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: diffs})
	require.NoError(t, err)
	return h
}

type answeringExecutor struct{ host *Host }

func (e answeringExecutor) GetMempool(context.Context) ([]*types.DevshardTx, error) {
	return e.host.MempoolTxs(), nil
}

func (e answeringExecutor) ChallengeCatchUp(context.Context, uint64, []types.DiffWire, string) error {
	return nil
}

func (e answeringExecutor) ChallengeReceipt(ctx context.Context, inferenceID uint64, payload *InferencePayload, diffs []types.Diff) ([]byte, []*types.DevshardTx, []byte, error) {
	receipt, _, err := e.host.ChallengeReceipt(ctx, inferenceID, payload, diffs)
	if err != nil {
		return nil, nil, nil, err
	}
	video := e.host.VideoRequest(inferenceID)
	return receipt, RecoveryTxsFor(e.host.MempoolTxs(), inferenceID), video, nil
}

func executionVote(ctx context.Context, voter, executor *Host) (bool, error) {
	st, rec, _ := voter.SnapshotForTimeout(storedFinishInference)
	deadline := rec.ConfirmedAt + st.Config.ExecutionTimeout
	return VerifyExecutionTimeout(ctx, st, storedFinishInference, rec, voter.MempoolTxs(), answeringExecutor{executor}, voter, voter, st.Config, deadline)
}

func requireStoredFinish(t *testing.T, h *Host, want devshard.ExecuteResult) {
	t.Helper()
	txs := RecoveryTxsFor(h.MempoolTxs(), storedFinishInference)
	require.Len(t, txs, 1)
	finish := txs[0].GetFinishInference()
	require.NotNil(t, finish)
	require.Equal(t, want.ResponseHash, finish.ResponseHash)
	require.Equal(t, want.ServedHash, finish.ServedHash)
	require.Equal(t, want.InputTokens, finish.InputTokens)
	require.Equal(t, want.OutputTokens, finish.OutputTokens)
}

func countFinishes(h *Host) int {
	finishes := 0
	for _, tx := range h.MempoolTxs() {
		if tx.GetFinishInference() != nil {
			finishes++
		}
	}
	return finishes
}

func awaitSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(storedFinishWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Test flow:
//  1. Run an inference on the executor, then open a new executor process that has only the diffs and the payload storage.
//  2. Vote on the execution timeout from another host, through a real challenge that carries no prompt.
//  3. Assert the timeout is rejected, the voter holds the same finish the first process signed, and the model ran once.
func TestARestartedHostShowsItsFinishToAVoter(t *testing.T) {
	for name, knowsConfirm := range map[string]bool{
		"started":                     true,
		"confirm sequenced elsewhere": false,
	} {
		t.Run(name, func(t *testing.T) {
			escrow := newStoredFinishEscrow(t)
			known := []types.Diff{escrow.start}
			if knowsConfirm {
				known = append(known, escrow.confirm)
			}
			first := escrow.openHost(t, storedFinishExecutor)
			_, err := handleAndExecute(t, first, context.Background(), HostRequest{Diffs: []types.Diff{escrow.start}, Nonce: 1, Payload: defaultPayload()})
			require.NoError(t, err)

			restarted := escrow.openHost(t, storedFinishExecutor, known...)
			voter := escrow.openHost(t, storedFinishVoter, escrow.start, escrow.confirm)
			isAccepted, err := executionVote(context.Background(), voter, restarted)

			require.NoError(t, err)
			require.False(t, isAccepted, "a stored finish must reject the timeout")
			requireStoredFinish(t, voter, escrow.engine.answer)
			runs, reads := escrow.engine.counts()
			require.Equal(t, 1, runs)
			require.Equal(t, 1, reads)
		})
	}
}

// Test flow:
//  1. Vote twice on an inference whose response is not stored, and assert both votes accept the timeout after one storage read.
//  2. Store the response and let the wait after the failed read pass.
//  3. Assert the next vote reads again and rejects the timeout.
func TestAStorageMissIsNotReadAgainAtOnce(t *testing.T) {
	escrow := newStoredFinishEscrow(t)
	executor := escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm)
	voter := escrow.openHost(t, storedFinishVoter, escrow.start, escrow.confirm)

	for range 2 {
		isAccepted, err := executionVote(context.Background(), voter, executor)
		require.NoError(t, err)
		require.True(t, isAccepted, "nothing stored leaves the timeout standing")
	}
	runs, reads := escrow.engine.counts()
	require.Zero(t, runs)
	require.Equal(t, 1, reads)

	escrow.engine.store()
	executor.mu.Lock()
	executor.rebuilds.notBefore[storedFinishInference] = time.Now()
	executor.mu.Unlock()
	isAccepted, err := executionVote(context.Background(), voter, executor)
	require.NoError(t, err)
	require.False(t, isAccepted)
	_, reads = escrow.engine.counts()
	require.Equal(t, 2, reads)
}

// Test flow:
//  1. Restart an executor whose response is stored, with storage that fails one read or every read.
//  2. Let two voters ask one after the other about the execution timeout.
//  3. Assert one failed read is followed by a good one, both votes reject the timeout and the executor queued one finish.
//  4. Assert storage that stays down is read three times in all, and both votes accept the timeout.
func TestAFailedStorageReadIsTriedAgain(t *testing.T) {
	for name, testCase := range map[string]struct {
		failingReads   int
		wantReads      int
		wantFinishes   int
		wantIsAccepted bool
	}{
		"one failed read":    {failingReads: 1, wantReads: 2, wantFinishes: 1},
		"storage stays down": {failingReads: math.MaxInt, wantReads: 3, wantIsAccepted: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				escrow := newStoredFinishEscrow(t)
				escrow.engine.store()
				escrow.engine.failing = testCase.failingReads
				executor := escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm)

				for range 2 {
					voter := escrow.openHost(t, storedFinishVoter, escrow.start, escrow.confirm)
					isAccepted, err := executionVote(context.Background(), voter, executor)
					require.NoError(t, err)
					require.Equal(t, testCase.wantIsAccepted, isAccepted)
				}

				_, reads := escrow.engine.counts()
				require.Equal(t, testCase.wantReads, reads)
				require.Equal(t, testCase.wantFinishes, countFinishes(executor))
			})
		})
	}
}

// Test flow:
//  1. Let two hosts challenge a restarted executor while its storage read is held, with the first one hanging up during the read.
//  2. Assert the executor still answers other calls, and the voter that left has no finish.
//  3. Release the read and assert the waiting voter rejects the timeout after one storage read.
func TestVotersShareOneRebuild(t *testing.T) {
	escrow := newStoredFinishEscrow(t)
	escrow.engine.store()
	release := escrow.engine.holdReads()
	defer release()
	executor := escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm)

	type vote struct {
		isAccepted bool
		err        error
	}
	cast := func(ctx context.Context, slot int) <-chan vote {
		voter := escrow.openHost(t, slot, escrow.start, escrow.confirm)
		cast := make(chan vote, 1)
		go func() {
			isAccepted, err := executionVote(ctx, voter, executor)
			cast <- vote{isAccepted, err}
		}()
		return cast
	}
	awaitVote := func(votes <-chan vote, who string) vote {
		select {
		case got := <-votes:
			return got
		case <-time.After(storedFinishWait):
			t.Fatalf("timed out waiting for the vote of %s", who)
			return vote{}
		}
	}

	leaving, hangUp := context.WithCancel(context.Background())
	left := cast(leaving, 0)
	awaitSignal(t, escrow.engine.reading, "the storage read")
	stayed := cast(context.Background(), storedFinishVoter)
	hangUp()
	require.True(t, awaitVote(left, "the voter that hung up").isAccepted)
	require.Equal(t, uint64(2), executor.LatestNonce(), "a storage read must not hold the host lock")
	executor.mu.Lock()
	var running <-chan struct{} = executor.rebuilds.running[storedFinishInference]
	executor.mu.Unlock()
	require.True(t, running == executor.startStoredFinish(context.Background(), storedFinishInference), "a later challenge must join the running rebuild")

	release()
	got := awaitVote(stayed, "the voter that waited")
	require.NoError(t, got.err)
	require.False(t, got.isAccepted)
	_, reads := escrow.engine.counts()
	require.Equal(t, 1, reads)
}

// Test flow:
//  1. Challenge a host that owes no finish, or a way that is no execution vote, with a stored response present.
//  2. Assert storage is never read.
func TestOnlyAnOwedFinishIsReadFromStorage(t *testing.T) {
	for name, challenge := range map[string]func(t *testing.T, escrow *storedFinishEscrow) (*Host, []types.Diff){
		"another host's inference": func(t *testing.T, escrow *storedFinishEscrow) (*Host, []types.Diff) {
			return escrow.openHost(t, storedFinishVoter, escrow.start, escrow.confirm), nil
		},
		"unknown inference": func(t *testing.T, escrow *storedFinishEscrow) (*Host, []types.Diff) {
			return escrow.openHost(t, storedFinishExecutor), nil
		},
		"finished": func(t *testing.T, escrow *storedFinishEscrow) (*Host, []types.Diff) {
			finish := testutil.SignDiff(t, escrow.user, "escrow-1", 3, []*types.DevshardTx{
				signedFinish(t, escrow.hosts[storedFinishExecutor], "escrow-1", storedFinishInference, storedFinishExecutor),
			})
			return escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm, finish), nil
		},
		"still executing": func(t *testing.T, escrow *storedFinishEscrow) (*Host, []types.Diff) {
			h := escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm)
			h.executing[storedFinishInference] = nil
			return h, nil
		},
		"catch-up page": func(t *testing.T, escrow *storedFinishEscrow) (*Host, []types.Diff) {
			return escrow.openHost(t, storedFinishExecutor, escrow.start), []types.Diff{escrow.confirm}
		},
	} {
		t.Run(name, func(t *testing.T) {
			escrow := newStoredFinishEscrow(t)
			escrow.engine.store()
			h, diffs := challenge(t, escrow)

			_, _, err := h.ChallengeReceipt(context.Background(), storedFinishInference, nil, diffs)

			require.NoError(t, err)
			_, reads := escrow.engine.counts()
			require.Zero(t, reads)
		})
	}
}

// Test flow:
//  1. Take every rebuild place and let the rebuild of an owed finish give up waiting.
//  2. Assert storage was not read.
//  3. Free the places and assert the next vote gets the finish at once.
func TestARebuildWithoutAPlaceCanBeAskedForAgain(t *testing.T) {
	escrow := newStoredFinishEscrow(t)
	escrow.engine.store()
	executor := escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm)
	for range maxStoredFinishRebuilds {
		executor.rebuilds.places <- struct{}{}
	}
	gaveUp, cancel := context.WithCancel(context.Background())
	cancel()

	executor.rebuildStoredFinish(gaveUp, &devshard.ExecuteRequest{InferenceID: storedFinishInference, Recovery: devshard.RecoveryStoredOnly})

	_, reads := escrow.engine.counts()
	require.Zero(t, reads)
	for range maxStoredFinishRebuilds {
		<-executor.rebuilds.places
	}
	voter := escrow.openHost(t, storedFinishVoter, escrow.start, escrow.confirm)
	isAccepted, err := executionVote(context.Background(), voter, executor)
	require.NoError(t, err)
	require.False(t, isAccepted)
}

// Test flow:
//  1. Send the prompt of an open inference while a challenge's storage read is held.
//  2. Assert the request still gets its job, and the rebuild leaves that job's claim alone.
//  3. Run the job so that its finish has other bytes, as another observed height gives it, and assert the overlapping rebuild and run leave one finish.
func TestAPromptDuringARebuildStillRuns(t *testing.T) {
	for name, testCase := range map[string]struct {
		knowsConfirm bool
		wantRecovery devshard.Recovery
	}{
		"pending": {wantRecovery: devshard.RecoveryStoredFirst},
		"started": {knowsConfirm: true, wantRecovery: devshard.RecoveryStoredOnly},
	} {
		t.Run(name, func(t *testing.T) {
			escrow := newStoredFinishEscrow(t)
			release := escrow.engine.holdReads()
			defer release()
			known := []types.Diff{escrow.start}
			if testCase.knowsConfirm {
				known = append(known, escrow.confirm)
			}
			h := escrow.openHost(t, storedFinishExecutor, known...)
			rebuilt := h.startStoredFinish(context.Background(), storedFinishInference)
			require.NotNil(t, rebuilt)
			awaitSignal(t, escrow.engine.reading, "the storage read")

			resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{escrow.start}, Nonce: 1, Payload: defaultPayload()})
			require.NoError(t, err)
			require.NotNil(t, resp.ExecutionJob, "a rebuild must not stand in for the job the prompt asks for")
			require.Equal(t, testCase.wantRecovery, resp.ExecutionJob.Recovery)
			escrow.engine.store()
			release()
			awaitSignal(t, rebuilt, "the rebuild")
			h.mu.Lock()
			_, isClaimed := h.executing[storedFinishInference]
			h.mu.Unlock()
			require.True(t, isClaimed, "a rebuild must not release the claim of a run")
			escrow.engine.answer.OutputTokens++
			_, err = h.RunExecution(context.Background(), resp.ExecutionJob)
			require.NoError(t, err)

			require.Equal(t, 1, countFinishes(h))
		})
	}
}

// Test flow:
//  1. Give an executor a job for a started inference and apply a diff with the inference's finish before the job ends.
//  2. Assert the finish of the job is not queued, because no diff would ever clear it.
func TestAFinishOfAClosedRecordIsNotQueued(t *testing.T) {
	escrow := newStoredFinishEscrow(t)
	escrow.engine.store()
	h := escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm)
	resp, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{escrow.start}, Nonce: 1, Payload: defaultPayload()})
	require.NoError(t, err)
	require.NotNil(t, resp.ExecutionJob)
	closing := testutil.SignDiff(t, escrow.user, "escrow-1", 3, []*types.DevshardTx{
		signedFinish(t, escrow.hosts[storedFinishExecutor], "escrow-1", storedFinishInference, storedFinishExecutor),
	})
	_, err = h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{closing}})
	require.NoError(t, err)

	_, err = h.RunExecution(context.Background(), resp.ExecutionJob)

	require.NoError(t, err)
	require.Nil(t, findMempoolFinish(h.MempoolTxs()))
}

// Test flow:
//  1. Put a finish from gossip, whose signature nobody checked, into a restarted executor's mempool.
//  2. Assert a vote still gets the executor's own stored finish.
func TestAGossipedFinishDoesNotHideTheStoredOne(t *testing.T) {
	escrow := newStoredFinishEscrow(t)
	escrow.engine.store()
	executor := escrow.openHost(t, storedFinishExecutor, escrow.start, escrow.confirm)
	executor.HostMempool().AddTx(signedFinish(t, testutil.MustGenerateKey(t), "escrow-1", storedFinishInference, storedFinishExecutor))
	voter := escrow.openHost(t, storedFinishVoter, escrow.start, escrow.confirm)

	isAccepted, err := executionVote(context.Background(), voter, executor)

	require.NoError(t, err)
	require.False(t, isAccepted)
	requireStoredFinish(t, voter, escrow.engine.answer)
}
