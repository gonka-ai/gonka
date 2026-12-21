package poc

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"decentralized-api/poc/artifacts"
	"decentralized-api/poc/earlyshare"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

type depthBoundFetcher struct{}

func (depthBoundFetcher) FetchAndVerifyProofs(context.Context, string, ProofRequest) ([]VerifiedArtifact, error) {
	return nil, fmt.Errorf("depth-bound stub")
}
func (depthBoundFetcher) FetchAndVerifyProofsByNonce(context.Context, string, ProofByNonceRequest) ([]VerifiedArtifact, error) {
	return nil, fmt.Errorf("depth-bound stub")
}

func depthBoundLabel(depth *uint32) string {
	if depth == nil {
		return "nil"
	}
	return fmt.Sprint(*depth)
}

func depthBoundCases() []*uint32 {
	return []*uint32{nil, testEarlyDepth(0), testEarlyDepth(1), testEarlyDepth(32), testEarlyDepth(33)}
}

func depthInBound(depth *uint32) bool {
	return depth != nil && *depth >= 1 && *depth <= 32
}

// TestEarlyDepthBoundTable pins the DAPI depth bound across Evaluate,
// checkInclusion, both prepareDepthsLocked checks, and GetFlushedSnapshot.
func TestEarlyDepthBoundTable(t *testing.T) {
	ctx := context.Background()
	const stage = int64(100)

	for _, depth := range depthBoundCases() {
		t.Run("Evaluate/"+depthBoundLabel(depth), func(t *testing.T) {
			s := newFakeStore()
			s.captured[stage] = true
			s.checkpoints[stage] = []earlyshare.Checkpoint{{
				StageHeight: stage, ParticipantAddress: "p", ModelID: "m",
				EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: depth,
			}}
			prev := earlyshare.GuardState{ParticipantAddress: "p", ModelID: "m", ConsecutiveMisses: 2, UpdatedStageHeight: 90}
			s.state["p|m"] = prev
			g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: true}, s)
			ds := g.Evaluate(ctx, stage, true, []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 3}}, map[string]map[string]int64{"m": {"p": 100}}, map[string]bool{"p|m": true})
			dec := ds["p|m"]
			if depth == nil {
				require.Equal(t, "early checkpoint depth unknown", dec.metadataError)
				require.Equal(t, prev, s.state["p|m"])
				return
			}
			if !depthInBound(depth) {
				require.Equal(t, "early checkpoint depth invalid", dec.metadataError)
				require.Equal(t, prev, s.state["p|m"])
				return
			}
			require.Empty(t, dec.metadataError)
			require.Equal(t, *depth, dec.earlyDepth)
		})
	}

	for _, depth := range []uint32{0, 1, 32, 33} {
		t.Run(fmt.Sprintf("checkInclusion/%d", depth), func(t *testing.T) {
			g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: true, InclusionSampleSize: 5}, newFakeStore())
			outcome, reason := g.checkInclusion(ctx, depthBoundFetcher{}, stage, participantWork{address: "p", modelId: "m"}, earlyDecision{
				earlyCount: 2, earlyRoot: []byte{1}, earlyDepth: depth, requireInclusion: true,
			}, "validator", "hash")
			if depth < 1 || depth > 32 {
				require.Equal(t, earlyGuardAbstainRetry, outcome)
				require.Equal(t, "early checkpoint depth missing or invalid", reason)
				return
			}
			require.NotEqual(t, "early checkpoint depth missing or invalid", reason)
		})
	}

	for _, chainDepth := range []uint32{0, 1, 32, 33} {
		t.Run(fmt.Sprintf("prepareDepthsLocked/chain/%d", chainDepth), func(t *testing.T) {
			s := newFakeStore()
			s.captured[stage] = true
			s.checkpoints[stage] = []earlyshare.Checkpoint{{
				StageHeight: stage, ParticipantAddress: "p", ModelID: "m",
				EarlyCount: 2, EarlyRootHash: []byte{1}, CheckpointBlockHeight: 110,
			}}
			g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
			q := &fakeESQueryClient{resp: &types.QueryAllPoCV2StoreCommitsForStageResponse{
				Commits: []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 2, RootHash: []byte{1}, TreeDepth: chainDepth}},
			}}
			err := g.PrepareDepths(ctx, q, stage)
			if chainDepth < 1 || chainDepth > 32 {
				require.Error(t, err)
				require.Nil(t, s.checkpoints[stage][0].EarlyTreeDepth)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, s.checkpoints[stage][0].EarlyTreeDepth)
			require.Equal(t, chainDepth, *s.checkpoints[stage][0].EarlyTreeDepth)
		})
	}

	for _, depth := range depthBoundCases() {
		t.Run("prepareDepthsLocked/reread/"+depthBoundLabel(depth), func(t *testing.T) {
			s := newFakeStore()
			s.captured[stage] = true
			s.checkpoints[stage] = []earlyshare.Checkpoint{{
				StageHeight: stage, ParticipantAddress: "p", ModelID: "m",
				EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: depth, CheckpointBlockHeight: 110,
			}}
			g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
			err := g.PrepareDepths(ctx, nil, stage)
			if depth == nil {
				require.Error(t, err)
				require.Nil(t, s.checkpoints[stage][0].EarlyTreeDepth)
				return
			}
			// L14: a persisted invalid depth is classified by Evaluate and
			// never backfilled; preparation treats it as ready.
			require.NoError(t, err)
			require.Equal(t, *depth, *s.checkpoints[stage][0].EarlyTreeDepth)
		})
	}

	t.Run("GetFlushedSnapshot", func(t *testing.T) {
		store, err := artifacts.OpenSMST(t.TempDir())
		require.NoError(t, err)
		defer store.Close()
		require.NoError(t, store.AddWithNode(1, make([]byte, DefaultKDim*2), ""))
		require.NoError(t, store.Flush())
		_, _, depth, err := store.GetFlushedSnapshot()
		require.NoError(t, err)
		require.GreaterOrEqual(t, depth, uint32(1))
		require.LessOrEqual(t, depth, uint32(32))
	})
}

// TestEarlyNullableDepthPredicate pins non-NULL invalid depths through Evaluate
// and prepareDepthsLocked's re-read. First and last values are invalid.
// L14: the re-read treats a persisted invalid depth as prepared; Evaluate
// still returns metadataError for that participant.
func TestEarlyNullableDepthPredicate(t *testing.T) {
	ctx := context.Background()
	const stage = int64(100)
	for _, depth := range []uint32{0, 1, 32, 33} {
		d := depth
		t.Run(fmt.Sprintf("Evaluate/%d", d), func(t *testing.T) {
			s := newFakeStore()
			s.captured[stage] = true
			s.checkpoints[stage] = []earlyshare.Checkpoint{{
				StageHeight: stage, ParticipantAddress: "p", ModelID: "m",
				EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: &d,
			}}
			prev := earlyshare.GuardState{ParticipantAddress: "p", ModelID: "m", ConsecutiveMisses: 2, UpdatedStageHeight: 90}
			s.state["p|m"] = prev
			g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: true}, s)
			ds := g.Evaluate(ctx, stage, true, []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "p", ModelId: "m", Count: 3}}, map[string]map[string]int64{"m": {"p": 100}}, map[string]bool{"p|m": true})
			if d < 1 || d > 32 {
				require.Equal(t, "early checkpoint depth invalid", ds["p|m"].metadataError)
				require.Equal(t, prev, s.state["p|m"])
				return
			}
			require.Empty(t, ds["p|m"].metadataError)
		})
		t.Run(fmt.Sprintf("reread/%d", d), func(t *testing.T) {
			s := newFakeStore()
			s.captured[stage] = true
			stored := d
			s.checkpoints[stage] = []earlyshare.Checkpoint{{
				StageHeight: stage, ParticipantAddress: "p", ModelID: "m",
				EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: &stored, CheckpointBlockHeight: 110,
			}}
			g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce}, s)
			err := g.PrepareDepths(ctx, nil, stage)
			require.NoError(t, err)
			require.Equal(t, d, *s.checkpoints[stage][0].EarlyTreeDepth)
		})
	}
}

func TestEvaluateUnscannableCheckpointDepth(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "guard.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	store := earlyshare.NewStore(db)
	require.NoError(t, store.EnsureSchema(ctx))
	depth := uint32(24)
	require.NoError(t, store.UpsertCheckpoints(ctx, []earlyshare.Checkpoint{
		{StageHeight: 100, ParticipantAddress: "p", ModelID: "m", EarlyCount: 2, EarlyRootHash: []byte{1}, EarlyTreeDepth: &depth, CheckpointBlockHeight: 110},
		{StageHeight: 100, ParticipantAddress: "q", ModelID: "m", EarlyCount: 4, EarlyRootHash: []byte{2}, EarlyTreeDepth: &depth, CheckpointBlockHeight: 110},
	}))
	require.NoError(t, store.MarkStageCaptured(ctx, 100, 110, 111, map[string]int{"m": 2}))
	g := NewEarlyShareGuard(earlyshare.Config{Mode: earlyshare.ModeEnforce, RequireInclusionProof: true}, store)
	for _, value := range []string{"-1", "'abc'", "4294967296"} {
		t.Run(value, func(t *testing.T) {
			_, err := db.Exec(`UPDATE poc_early_checkpoints SET early_tree_depth = ` + value + ` WHERE participant_address = 'p'`)
			require.NoError(t, err)
			ds := g.Evaluate(ctx, 100, true, []*types.PoCV2StoreCommitWithAddress{
				{ParticipantAddress: "p", ModelId: "m", Count: 3},
				{ParticipantAddress: "q", ModelId: "m", Count: 5},
			}, map[string]map[string]int64{"m": {"p": 10, "q": 90}}, map[string]bool{"p|m": true, "q|m": true})
			require.NotNil(t, ds)
			require.Equal(t, "early checkpoint depth invalid", ds["p|m"].metadataError)
			require.Empty(t, ds["q|m"].metadataError)
		})
	}
}
