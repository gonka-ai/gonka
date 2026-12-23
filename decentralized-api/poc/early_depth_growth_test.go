package poc

import (
	"context"
	"encoding/base64"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decentralized-api/poc/artifacts"
	"decentralized-api/poc/earlyshare"
	grpctypes "github.com/cosmos/cosmos-sdk/types/grpc"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type storedProofFetcher struct {
	early, final           artifacts.ArtifactStore
	earlyDepth, finalDepth uint32
}

func verifyStoredEntries(entries []artifacts.ProofEntry, root []byte, count, depth uint32) ([]VerifiedArtifact, error) {
	out := make([]VerifiedArtifact, 0, len(entries))
	for _, e := range entries {
		p := ProofItem{LeafIndex: e.DenseIndex, NonceValue: e.Nonce, VectorBytes: base64.StdEncoding.EncodeToString(e.Vector)}
		for _, b := range e.Proof {
			p.Proof = append(p.Proof, base64.StdEncoding.EncodeToString(b))
		}
		a, err := verifyProofItem(root, count, depth, "p", p, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}
func (f *storedProofFetcher) FetchAndVerifyProofs(_ context.Context, _ string, r ProofRequest) ([]VerifiedArtifact, error) {
	f.earlyDepth = r.TreeDepth
	entries, err := f.early.GetArtifactsAndProofs(r.LeafIndices, r.Count)
	if err != nil {
		return nil, err
	}
	return verifyStoredEntries(entries, r.RootHash, r.Count, r.TreeDepth)
}
func (f *storedProofFetcher) FetchAndVerifyProofsByNonce(_ context.Context, _ string, r ProofByNonceRequest) ([]VerifiedArtifact, error) {
	f.finalDepth = r.TreeDepth
	entries, err := f.final.GetArtifactsAndProofsByNonce(r.Nonces, r.Count)
	if err != nil {
		return nil, err
	}
	if len(entries) != len(r.Nonces) {
		return nil, ErrNonceAbsent
	}
	return verifyStoredEntries(entries, r.RootHash, r.Count, r.TreeDepth)
}

func TestEarlyDepthGrowthInclusion(t *testing.T) {
	for _, mode := range []string{"unchanged", "changed", "removed", "wrong early depth", "wrong final depth"} {
		t.Run(mode, func(t *testing.T) {
			early, err := artifacts.OpenSMST(t.TempDir())
			require.NoError(t, err)
			defer early.Close()
			final, err := artifacts.OpenSMST(t.TempDir())
			require.NoError(t, err)
			defer final.Close()
			vec := make([]byte, DefaultKDim*2)
			require.NoError(t, early.AddWithNode(1, vec, ""))
			require.NoError(t, early.Flush())
			ec, er, ed, err := early.GetFlushedSnapshot()
			require.NoError(t, err)
			if mode != "removed" {
				v := make([]byte, DefaultKDim*2)
				if mode == "changed" {
					v[0] = 1
				}
				require.NoError(t, final.AddWithNode(1, v, ""))
			}
			require.NoError(t, final.AddWithNode(1<<24, vec, ""))
			require.NoError(t, final.Flush())
			fc, fr, fd, err := final.GetFlushedSnapshot()
			require.NoError(t, err)
			require.Equal(t, uint32(24), ed)
			require.Equal(t, uint32(25), fd)
			dec := earlyDecision{earlyCount: ec, earlyRoot: er, earlyDepth: ed, finalCount: fc, requireInclusion: true}
			work := participantWork{address: "p", modelId: "m", rootHash: fr, count: fc, treeDepth: fd}
			if mode == "wrong early depth" {
				dec.earlyDepth = 25
			}
			if mode == "wrong final depth" {
				work.treeDepth = 24
			}
			f := &storedProofFetcher{early: early, final: final}
			g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: true}, newFakeStore())
			outcome, reason := g.decide(context.Background(), f, 100, work, dec, "validator", "hash")
			if mode == "unchanged" {
				require.Equal(t, earlyGuardPass, outcome, reason)
				require.Equal(t, uint32(24), f.earlyDepth)
				require.Equal(t, uint32(25), f.finalDepth)
			} else {
				require.Equal(t, earlyGuardVoteNo, outcome, reason)
			}
		})
	}
}

func TestEarlyDepthBackfillCompletedCapture(t *testing.T) {
	ctx := context.Background()
	s := newFakeStore()
	s.captured[100] = true
	cp := earlyshare.Checkpoint{StageHeight: 100, ParticipantAddress: "p", ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, CheckpointBlockHeight: 110}
	s.checkpoints[100] = []earlyshare.Checkpoint{cp}
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
	q := &fakeESQueryClient{resp: &types.QueryAllPoCV2StoreCommitsForStageResponse{Commits: []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 2, RootHash: []byte{1}, TreeDepth: 24}}}}
	g.MaybeCapture(ctx, q, 100, 999, 1000)
	require.Equal(t, 1, q.calls)
	md, _ := metadata.FromOutgoingContext(q.lastCtx)
	require.Equal(t, []string{"110"}, md.Get(grpctypes.GRPCBlockHeightHeader))
	require.Equal(t, uint32(24), *s.checkpoints[100][0].EarlyTreeDepth)
	require.NoError(t, g.PrepareDepths(ctx, q, 100))
	require.Equal(t, 1, q.calls)
	old := checkpointsDigest([]earlyshare.Checkpoint{cp})
	cp.EarlyTreeDepth = testEarlyDepth(24)
	require.NotEqual(t, old, checkpointsDigest([]earlyshare.Checkpoint{cp}))
}

func TestUnknownEarlyDepthAbstainsAndPreservesStreak(t *testing.T) {
	for _, depth := range []*uint32{nil, testEarlyDepth(0), testEarlyDepth(33)} {
		s := newFakeStore()
		s.captured[100] = true
		s.checkpoints[100] = []earlyshare.Checkpoint{{StageHeight: 100, ParticipantAddress: "p", ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: depth}}
		prev := earlyshare.GuardState{ParticipantAddress: "p", ModelID: "m", ConsecutiveMisses: 2, UpdatedStageHeight: 90}
		s.state["p|m"] = prev
		g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: true}, s)
		ds := g.Evaluate(context.Background(), 100, true, []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 3}}, map[string]map[string]int64{"m": {"p": 100}}, map[string]bool{"p|m": true})
		require.Equal(t, prev, s.state["p|m"])
		outcome, _ := g.decide(context.Background(), nil, 100, participantWork{}, ds["p|m"], "", "")
		require.Equal(t, earlyGuardAbstainRetry, outcome)
	}
}

type depthBackfillQuery struct{ calls int }

func (q *depthBackfillQuery) AllPoCV2StoreCommitsForStage(context.Context, *types.QueryAllPoCV2StoreCommitsForStageRequest, ...grpc.CallOption) (*types.QueryAllPoCV2StoreCommitsForStageResponse, error) {
	q.calls++
	return nil, context.DeadlineExceeded
}
func TestEarlyDepthBackfillBoundedAndProvenance(t *testing.T) {
	s := newFakeStore()
	s.captured[100] = true
	for i := int64(0); i < 9; i++ {
		s.checkpoints[100] = append(s.checkpoints[100], earlyshare.Checkpoint{StageHeight: 100, ParticipantAddress: string(rune('a' + i)), ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, CheckpointBlockHeight: 110 + i})
	}
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
	q := &depthBackfillQuery{}
	for i := 0; i < 12; i++ {
		before := q.calls
		require.Error(t, g.PrepareDepths(context.Background(), q, 100))
		require.LessOrEqual(t, q.calls-before, 4)
	}
	require.Equal(t, 27, q.calls)

	s = newFakeStore()
	s.captured[100] = true
	s.checkpoints[100] = []earlyshare.Checkpoint{{StageHeight: 100, ParticipantAddress: "p", ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, CheckpointBlockHeight: 110}}
	g = NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
	bad := &fakeESQueryClient{resp: &types.QueryAllPoCV2StoreCommitsForStageResponse{Commits: []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 3, RootHash: []byte{1}, TreeDepth: 25}}}}
	require.Error(t, g.PrepareDepths(context.Background(), bad, 100))
	require.Nil(t, s.checkpoints[100][0].EarlyTreeDepth)
}

func TestMissedEarlyCapturePreservesValidationBehavior(t *testing.T) {
	for _, mode := range []earlyshare.Mode{earlyshare.ModeObserve, earlyshare.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			s := newFakeStore()
			g := NewEarlyShareGuard(earlyshare.Config{Mode: mode}, s)
			assigned := map[string]bool{"p|m": true}
			decisions := g.Evaluate(context.Background(), 100, true, []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 4}}, map[string]map[string]int64{"m": {"p": 100}}, assigned)
			require.Empty(t, decisions)
			require.Empty(t, s.state)
		})
	}
}

func TestEarlyDepthPreparationDoesNotWaitForCapture(t *testing.T) {
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, &syncFakeStore{fakeStore: newFakeStore()})
	started := make(chan struct{})
	release := make(chan struct{})
	captureDone := make(chan struct{})
	go func() {
		defer close(captureDone)
		g.MaybeCapture(context.Background(), &blockingCaptureQuery{started: started, release: release}, 100, 110, 110)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("MaybeCapture did not start")
	}
	done := make(chan error, 1)
	go func() { done <- g.PrepareDepths(context.Background(), nil, 100) }()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("depth preparation blocked on an in-progress capture of the same stage")
	}
	close(release)
	select {
	case <-captureDone:
	case <-time.After(2 * time.Second):
		t.Fatal("MaybeCapture did not finish after release")
	}
}

type blockingCaptureQuery struct {
	started chan struct{}
	release chan struct{}
}

func (q *blockingCaptureQuery) AllPoCV2StoreCommitsForStage(context.Context, *types.QueryAllPoCV2StoreCommitsForStageRequest, ...grpc.CallOption) (*types.QueryAllPoCV2StoreCommitsForStageResponse, error) {
	select {
	case <-q.started:
	default:
		close(q.started)
	}
	<-q.release
	return &types.QueryAllPoCV2StoreCommitsForStageResponse{}, nil
}

type syncFakeStore struct {
	mu sync.Mutex
	*fakeStore
}

func (s *syncFakeStore) HasCompletedCapture(ctx context.Context, stage int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.HasCompletedCapture(ctx, stage)
}
func (s *syncFakeStore) UpsertCheckpoints(ctx context.Context, cps []earlyshare.Checkpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.UpsertCheckpoints(ctx, cps)
}
func (s *syncFakeStore) MarkStageCaptured(ctx context.Context, stage int64, target, capturedAt int64, perModelCounts map[string]int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.MarkStageCaptured(ctx, stage, target, capturedAt, perModelCounts)
}
func (s *syncFakeStore) MarkCaptureRun(ctx context.Context, stage int64, modelID string, target, capturedAt int64, count int, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.MarkCaptureRun(ctx, stage, modelID, target, capturedAt, count, status)
}
func (s *syncFakeStore) GetCheckpoints(ctx context.Context, stage int64) ([]earlyshare.Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.GetCheckpoints(ctx, stage)
}
func (s *syncFakeStore) GetGuardState(ctx context.Context, participant, modelID string) (earlyshare.GuardState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.GetGuardState(ctx, participant, modelID)
}
func (s *syncFakeStore) UpsertGuardState(ctx context.Context, st earlyshare.GuardState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.UpsertGuardState(ctx, st)
}
func (s *syncFakeStore) DeleteStage(ctx context.Context, stage int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.DeleteStage(ctx, stage)
}

func TestPrepareDepthsProceedsWhileOtherStageCaptures(t *testing.T) {
	store := &syncFakeStore{fakeStore: newFakeStore()}
	store.captured[200] = true
	store.checkpoints[200] = []earlyshare.Checkpoint{{
		StageHeight: 200, ParticipantAddress: "p", ModelID: "m",
		EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: testEarlyDepth(24),
		CheckpointBlockHeight: 210,
	}}
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, store)

	started := make(chan struct{})
	release := make(chan struct{})
	captureDone := make(chan struct{})
	go func() {
		defer close(captureDone)
		g.MaybeCapture(context.Background(), &blockingCaptureQuery{started: started, release: release}, 100, 110, 110)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("MaybeCapture(A) did not start")
	}

	done := make(chan error, 1)
	go func() { done <- g.PrepareDepths(context.Background(), nil, 200) }()
	select {
	case err := <-done:
		require.NoError(t, err, "PrepareDepths(B) must proceed while MaybeCapture(A) holds stage A's lock")
	case <-time.After(2 * time.Second):
		t.Fatal("PrepareDepths(B) blocked while MaybeCapture(A) held the process-wide capture lock")
	}

	close(release)
	select {
	case <-captureDone:
	case <-time.After(2 * time.Second):
		t.Fatal("MaybeCapture(A) did not finish after release")
	}
}

func TestDeleteStageDoesNotWaitForCapture(t *testing.T) {
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, &syncFakeStore{fakeStore: newFakeStore()})
	started := make(chan struct{})
	release := make(chan struct{})
	captureDone := make(chan struct{})
	go func() {
		defer close(captureDone)
		g.MaybeCapture(context.Background(), &blockingCaptureQuery{started: started, release: release}, 100, 110, 110)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("MaybeCapture did not start")
	}

	done := make(chan struct{})
	go func() {
		g.DeleteStage(context.Background(), 100)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DeleteStage blocked on an in-progress capture")
	}

	close(release)
	select {
	case <-captureDone:
	case <-time.After(2 * time.Second):
		t.Fatal("MaybeCapture did not finish after release")
	}
}

func TestDeleteStageDropsUnusedStageLock(t *testing.T) {
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, newFakeStore())
	const stage int64 = 100
	mu, ok := g.tryLockStage(stage)
	require.True(t, ok)
	mu.Unlock()
	g.mu.Lock()
	_, present := g.stageLocks[stage]
	g.mu.Unlock()
	require.True(t, present, "tryLockStage should insert a mutex for the stage")

	g.DeleteStage(context.Background(), stage)

	g.mu.Lock()
	_, present = g.stageLocks[stage]
	g.mu.Unlock()
	require.False(t, present, "DeleteStage must drop an unused stage mutex")
}

func TestDeleteStageKeepsHeldStageLock(t *testing.T) {
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, newFakeStore())
	const stage int64 = 100
	mu, ok := g.tryLockStage(stage)
	require.True(t, ok)
	defer mu.Unlock()

	g.DeleteStage(context.Background(), stage)

	g.mu.Lock()
	got, present := g.stageLocks[stage]
	g.mu.Unlock()
	require.True(t, present, "DeleteStage must not drop a mutex an in-flight capture still holds")
	require.Same(t, mu, got)
}

// TestPruneBetweenLookupAndTryLockMustNotLetTwoCallersHoldAStageLock checks
// that prune of a held stage mutex must not let a second caller acquire a
// stage lock for the same stage until the first holder unlocks.
func TestPruneBetweenLookupAndTryLockMustNotLetTwoCallersHoldAStageLock(t *testing.T) {
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, newFakeStore())
	const stage int64 = 100

	mu, ok := g.tryLockStage(stage)
	require.True(t, ok, "tryLockStage must succeed for a free stage")

	g.DeleteStage(context.Background(), stage)

	g.mu.Lock()
	got, present := g.stageLocks[stage]
	g.mu.Unlock()
	require.True(t, present, "DeleteStage must keep a held stage mutex")
	require.Same(t, mu, got)

	_, held := g.tryLockStage(stage)
	require.False(t, held, "a second tryLockStage of the same stage must fail while the first still holds it")

	mu.Unlock()

	mu2, ok2 := g.tryLockStage(stage)
	require.True(t, ok2, "tryLockStage must succeed after the first holder unlocks")
	mu2.Unlock()
}

type inBodyCaptureStore struct {
	*syncFakeStore
	inBody    atomic.Int32
	maxInBody atomic.Int32
}

func (s *inBodyCaptureStore) HasCompletedCapture(ctx context.Context, stage int64) (bool, error) {
	n := s.inBody.Add(1)
	for {
		max := s.maxInBody.Load()
		if n <= max || s.maxInBody.CompareAndSwap(max, n) {
			break
		}
	}
	time.Sleep(time.Millisecond)
	defer s.inBody.Add(-1)
	return s.syncFakeStore.HasCompletedCapture(ctx, stage)
}

type concurrentCaptureQuery struct{}

func (q *concurrentCaptureQuery) AllPoCV2StoreCommitsForStage(context.Context, *types.QueryAllPoCV2StoreCommitsForStageRequest, ...grpc.CallOption) (*types.QueryAllPoCV2StoreCommitsForStageResponse, error) {
	return &types.QueryAllPoCV2StoreCommitsForStageResponse{
		Commits: []*types.PoCV2StoreCommitWithAddress{{
			ParticipantAddress: "p", ModelId: "m", Count: 2, RootHash: []byte{1}, TreeDepth: 24,
		}},
	}, nil
}

// TestMaybeCaptureAndPrepareDepthsSerializeOneStageUnderPrune runs many
// MaybeCapture and PrepareDepths calls on one stage while DeleteStage loops
// on that stage, and checks that at most one capture body is inside at once.
func TestMaybeCaptureAndPrepareDepthsSerializeOneStageUnderPrune(t *testing.T) {
	store := &inBodyCaptureStore{syncFakeStore: &syncFakeStore{fakeStore: newFakeStore()}}
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, store)
	q := &concurrentCaptureQuery{}
	const stage int64 = 100
	const workers = 8
	const rounds = 40

	stop := make(chan struct{})
	var prune sync.WaitGroup
	prune.Add(1)
	go func() {
		defer prune.Done()
		for {
			select {
			case <-stop:
				return
			default:
				g.DeleteStage(context.Background(), stage)
			}
		}
	}()

	var workersWG sync.WaitGroup
	for i := 0; i < workers; i++ {
		workersWG.Add(2)
		go func() {
			defer workersWG.Done()
			for j := 0; j < rounds; j++ {
				g.MaybeCapture(context.Background(), q, stage, 110, 110)
			}
		}()
		go func() {
			defer workersWG.Done()
			for j := 0; j < rounds; j++ {
				_ = g.PrepareDepths(context.Background(), q, stage)
			}
		}()
	}
	workersWG.Wait()
	close(stop)
	prune.Wait()

	require.LessOrEqual(t, store.maxInBody.Load(), int32(1), "at most one capture or depth-preparation body of a stage may be inside at once")
}

type checkpointReadCounter struct {
	*fakeStore
	reads int
}

func (s *checkpointReadCounter) GetCheckpoints(ctx context.Context, stage int64) ([]earlyshare.Checkpoint, error) {
	s.reads++
	return s.fakeStore.GetCheckpoints(ctx, stage)
}
func TestEarlyDepthPreparationCachesReadyStages(t *testing.T) {
	s := &checkpointReadCounter{fakeStore: newFakeStore()}
	s.captured[100] = true
	s.checkpoints[100] = []earlyshare.Checkpoint{{StageHeight: 100, ParticipantAddress: "p", ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: testEarlyDepth(24), CheckpointBlockHeight: 110}}
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
	for i := 0; i < 3; i++ {
		require.NoError(t, g.PrepareDepths(context.Background(), nil, 100))
	}
	require.Equal(t, 1, s.reads)
	g.DeleteStage(context.Background(), 100)
	require.Error(t, g.PrepareDepths(context.Background(), nil, 100))
}

// TestRestartPrepareDepthsTreatsPersistedInvalidDepthAsReady checks that after a
// restart, a captured stage that holds one persisted depth-0 row must mark
// preparation complete. The second MaybeCapture on the done-path must not
// re-read checkpoints. Evaluate still classifies that participant as invalid.
func TestRestartPrepareDepthsTreatsPersistedInvalidDepthAsReady(t *testing.T) {
	ctx := context.Background()
	const stage int64 = 100
	s := &checkpointReadCounter{fakeStore: newFakeStore()}
	s.captured[stage] = true
	s.checkpoints[stage] = []earlyshare.Checkpoint{{
		StageHeight: stage, ParticipantAddress: "p", ModelID: "m",
		EarlyCount: 2, EarlyRootHash: []byte{1},
		EarlyTreeDepth: testEarlyDepth(0), CheckpointBlockHeight: 110,
	}}
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)

	g.MaybeCapture(ctx, nil, stage, 999, 1000)
	g.MaybeCapture(ctx, nil, stage, 999, 1001)

	g.mu.Lock()
	prepared := g.depthPrepared[stage]
	g.mu.Unlock()
	require.True(t, prepared, "depthPrepared must be set after restart preparation of a persisted invalid depth")
	require.Equal(t, 1, s.reads, "second MaybeCapture must not re-read checkpoints")
	require.Equal(t, uint32(0), *s.checkpoints[stage][0].EarlyTreeDepth)
}

type canceledDepthQuery struct{ calls int }

func (q *canceledDepthQuery) AllPoCV2StoreCommitsForStage(ctx context.Context, _ *types.QueryAllPoCV2StoreCommitsForStageRequest, _ ...grpc.CallOption) (*types.QueryAllPoCV2StoreCommitsForStageResponse, error) {
	q.calls++
	<-ctx.Done()
	return nil, ctx.Err()
}
func TestEarlyDepthPreparationHonorsTotalDeadline(t *testing.T) {
	s := newFakeStore()
	s.captured[100] = true
	for i := int64(0); i < 4; i++ {
		s.checkpoints[100] = append(s.checkpoints[100], earlyshare.Checkpoint{StageHeight: 100, ParticipantAddress: string(rune('a' + i)), ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, CheckpointBlockHeight: 110 + i})
	}
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
	q := &canceledDepthQuery{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	require.Error(t, g.PrepareDepths(ctx, q, 100))
	require.Equal(t, 1, q.calls)
	require.False(t, g.depthPrepared[100])
}

type earlyCheckpointReadFailure struct {
	*fakeStore
	captureErr     error
	checkpointsErr error
}

func (s *earlyCheckpointReadFailure) HasCompletedCapture(ctx context.Context, stage int64) (bool, error) {
	if s.captureErr != nil {
		return false, s.captureErr
	}
	return s.fakeStore.HasCompletedCapture(ctx, stage)
}
func (s *earlyCheckpointReadFailure) GetCheckpoints(ctx context.Context, stage int64) ([]earlyshare.Checkpoint, error) {
	if s.checkpointsErr != nil {
		return nil, s.checkpointsErr
	}
	return s.fakeStore.GetCheckpoints(ctx, stage)
}
func TestEarlyGuardReadErrorsSkipStage(t *testing.T) {
	for _, mode := range []earlyshare.Mode{earlyshare.ModeObserve, earlyshare.ModeEnforce} {
		for _, operation := range []string{"capture", "checkpoints"} {
			t.Run(string(mode)+"/"+operation, func(t *testing.T) {
				s := &earlyCheckpointReadFailure{fakeStore: newFakeStore()}
				s.captured[100] = true
				s.state["p|m"] = earlyshare.GuardState{ParticipantAddress: "p", ModelID: "m", ConsecutiveMisses: 2, UpdatedStageHeight: 90}
				before := s.state["p|m"]
				if operation == "capture" {
					s.captureErr = fmt.Errorf("database is locked")
				} else {
					s.checkpointsErr = fmt.Errorf("database is locked")
				}
				g := NewEarlyShareGuard(earlyshare.Config{Mode: mode}, s)
				decisions := g.Evaluate(context.Background(), 100, true, []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 4}}, map[string]map[string]int64{"m": {"p": 100}}, map[string]bool{"p|m": true})
				require.Empty(t, decisions)
				require.Equal(t, before, s.state["p|m"])
			})
		}
	}
}

func TestExhaustedBackfillDoesNotApproveLegacyCheckpoint(t *testing.T) {
	s := newFakeStore()
	s.captured[100] = true
	s.checkpoints[100] = []earlyshare.Checkpoint{{StageHeight: 100, ParticipantAddress: "p", ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, CheckpointBlockHeight: 110}}
	prev := earlyshare.GuardState{ParticipantAddress: "p", ModelID: "m", ConsecutiveMisses: 2, UpdatedStageHeight: 90}
	s.state["p|m"] = prev
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: true}, s)
	q := &depthBackfillQuery{}
	for i := 0; i < 4; i++ {
		require.Error(t, g.PrepareDepths(context.Background(), q, 100))
	}
	require.Equal(t, 3, q.calls)
	decisions := g.Evaluate(context.Background(), 100, true, []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 3}}, map[string]map[string]int64{"m": {"p": 100}}, map[string]bool{"p|m": true})
	outcome, _ := g.decide(context.Background(), nil, 100, participantWork{}, decisions["p|m"], "", "")
	require.Equal(t, earlyGuardAbstainRetry, outcome)
	require.Equal(t, prev, s.state["p|m"])
	require.Equal(t, 3, q.calls)
}

func TestEarlyDepthOnlyRequiredForInclusion(t *testing.T) {
	cases := []struct {
		name        string
		votingPower bool
		root        []byte
		count       uint32
		inclusion   bool
		decision    bool
		voteNo      bool
		misses      int
	}{
		{"no voting power", false, []byte{1}, 2, true, false, false, 1},
		{"empty early root", true, nil, 2, true, false, false, 1},
		{"early count exceeds final", true, []byte{1}, 5, true, true, true, 2},
		{"inclusion disabled", true, []byte{1}, 2, false, true, false, 0},
		{"empty early count", true, []byte{1}, 0, true, true, true, 2},
	}
	for _, tc := range cases {
		for _, depth := range []*uint32{nil, testEarlyDepth(0), testEarlyDepth(33), testEarlyDepth(24)} {
			label := "unknown"
			if depth != nil {
				label = fmt.Sprint(*depth)
			}
			t.Run(tc.name+"/"+label, func(t *testing.T) {
				s := newFakeStore()
				s.captured[100] = true
				s.checkpoints[100] = []earlyshare.Checkpoint{
					{StageHeight: 100, ParticipantAddress: "p", ModelID: "m", EarlyCount: tc.count, EarlyRootHash: tc.root, EarlyTreeDepth: depth},
					{StageHeight: 100, ParticipantAddress: "q", ModelID: "m", EarlyCount: 4, EarlyRootHash: []byte{2}, EarlyTreeDepth: testEarlyDepth(24)},
				}
				s.state["p|m"] = earlyshare.GuardState{ParticipantAddress: "p", ModelID: "m", ConsecutiveMisses: 1, UpdatedStageHeight: 90}
				g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: tc.inclusion}, s)
				powers := map[string]map[string]int64{}
				if tc.votingPower {
					powers["m"] = map[string]int64{"p": 10, "q": 90}
				}
				decisions := g.Evaluate(context.Background(), 100, true, []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 4}, {ParticipantAddress: "q", ModelId: "m", Count: 4}}, powers, map[string]bool{"p|m": true})
				dec, ok := decisions["p|m"]
				require.Equal(t, tc.decision, ok)
				require.Empty(t, dec.metadataError)
				require.False(t, dec.requireInclusion)
				require.Equal(t, tc.voteNo, dec.shareVoteNo)
				require.Equal(t, tc.misses, s.state["p|m"].ConsecutiveMisses)
				if ok {
					outcome, _ := g.decide(context.Background(), nil, 100, participantWork{}, dec, "", "")
					if tc.voteNo {
						require.Equal(t, earlyGuardVoteNo, outcome)
					} else {
						require.Equal(t, earlyGuardPass, outcome)
					}
				}
			})
		}
	}
}
