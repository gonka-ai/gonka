package state

import (
	"context"
	"testing"
	"time"

	"common/chainoracle/blocks"
	"devshard/bridge"
	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
	"github.com/stretchr/testify/require"
)

func admissionDiff(t *testing.T, sm *StateMachine, owner signing.Signer, extra ...*types.DevshardTx) types.Diff {
	t.Helper()
	height, err := sm.BuildMainnetHeightTx(t.Context())
	require.NoError(t, err)
	txs := append([]*types.DevshardTx{height}, extra...)
	n := sm.LatestNonce() + 1
	root, err := sm.ApplyLocal(n, txs)
	require.NoError(t, err)
	return testutil.SignDiffWithRoot(t, owner, "height-test", n, txs, root)
}

func grantOK(string, string, uint64, int64, time.Time) (bool, error) { return true, nil }

func TestWarmAdmissionRechecksEarlierDiffOnGrantCorrection(t *testing.T) {
	builder, owner, source, fresh := heightFixture(t)
	builder.SetWarmKeyHeightChecker(grantOK)
	diffs := []types.Diff{
		admissionDiff(t, builder, owner),
		admissionDiff(t, builder, owner, testutil.WarmKeyBindTx(0, testutil.MustGenerateKey(t).Address(), 1)),
		admissionDiff(t, builder, owner, testutil.WarmKeyBindTx(0, testutil.MustGenerateKey(t).Address(), 2)),
	}
	tip, err := source.AdvanceOne()
	require.NoError(t, err)
	sm := fresh()
	var revision uint64
	var live []uint64
	sm.SetWarmKeyHeightSource(func(_, _ string, id uint64, height int64, _ time.Time) (bool, error) {
		if height < tip.Height {
			return true, nil
		}
		live = append(live, id)
		if id == 2 {
			// A second point lookup repairs a missed rotation in the feed.
			// Grant 1 was revoked, even though its cached point still looked live.
			revision = 1
			return true, nil
		}
		return revision == 0, nil
	}, func(string) uint64 { return revision })
	prefix, err := sm.ValidateDiffsForAdmission(t.Context(), diffs)
	require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
	require.Equal(t, []uint64{1, 2, 1}, live)
	require.Len(t, prefix, 1, "only the cold prefix is safe to persist")
	require.Zero(t, sm.LatestNonce())
	require.True(t, sm.CommitValidated(prefix[0]))
	require.Empty(t, sm.WarmKeyHistory())
}

func TestWarmAdmissionRepeatedCorrectionsReturnPending(t *testing.T) {
	builder, owner, source, fresh := heightFixture(t)
	builder.SetWarmKeyHeightChecker(grantOK)
	diff := admissionDiff(t, builder, owner, testutil.WarmKeyBindTx(0, testutil.MustGenerateKey(t).Address(), 1))
	tip, err := source.AdvanceOne()
	require.NoError(t, err)
	sm := fresh()
	var revision uint64
	sm.SetWarmKeyHeightSource(func(_, _ string, _ uint64, h int64, _ time.Time) (bool, error) {
		if h == tip.Height {
			revision++
		}
		return true, nil
	}, func(string) uint64 { return revision })
	prefix, err := sm.ValidateDiffsForAdmission(t.Context(), []types.Diff{diff})
	require.ErrorIs(t, err, types.ErrHeaderPending)
	require.Equal(t, uint64(2), revision)
	require.Empty(t, prefix)
	require.Zero(t, sm.LatestNonce())
}

type admissionChainGrants struct {
	bridge.WarmKeyLogFetcher
	height int64
	grants map[uint64]bridge.WarmKeyEntry
}

func (f *admissionChainGrants) FetchWarmKeyEntryWithHeight(_ context.Context, _ string, id uint64) (bridge.WarmKeyEntry, bool, int64, error) {
	entry, ok := f.grants[id]
	return entry, ok, f.height, nil
}

func TestWarmAdmissionMissedRotationInFeed(t *testing.T) {
	builder, owner, source, fresh := heightFixture(t)
	cold, warm := builder.slotToAddress[0], testutil.MustGenerateKey(t).Address()
	builder.SetWarmKeyHeightChecker(func(_, _ string, id uint64, h int64, _ time.Time) (bool, error) {
		return (id == 1 && h == 101) || (id == 2 && h == 102), nil
	})
	first := admissionDiff(t, builder, owner, testutil.WarmKeyBindTx(0, warm, 1))
	grant := bridge.WarmKeyEntry{Granter: cold, Grantee: warm, ID: 1, GrantedAtHeight: 101}
	chain := &admissionChainGrants{height: 101, grants: map[uint64]bridge.WarmKeyEntry{1: grant}}
	cache := bridge.NewWarmKeyLogCopy(chain, time.Minute)
	check := func(c, w string, id uint64, h int64, at time.Time) (bool, error) {
		return bridge.CheckWarmKeyAtHeight(cache, c, w, id, h, at)
	}
	ok, err := check(cold, warm, 1, 101, time.Now())
	require.NoError(t, err)
	require.True(t, ok)

	tip, err := source.AdvanceOne()
	require.NoError(t, err)
	chain.height = tip.Height
	grant.RevokedAtHeight, grant.End = tip.Height, "REPLACED"
	chain.grants[1] = grant
	chain.grants[2] = bridge.WarmKeyEntry{Granter: cold, Grantee: warm, ID: 2, GrantedAtHeight: tip.Height}
	second := admissionDiff(t, builder, owner, testutil.WarmKeyRevokeTx(0, warm, 1), testutil.WarmKeyBindTx(0, warm, 2))

	// dAPI delivered the block marker without either half of the replacement.
	cache.ApplyWarmKeyFeedPage(1, 101, []bridge.WarmKeyFeedEvent{{Height: tip.Height}})
	ok, err = check(cold, warm, 1, tip.Height, time.Now())
	require.NoError(t, err)
	require.True(t, ok, "the cached point still appears live until the second lookup")
	before := cache.WarmKeyRevision(cold)
	sm := fresh()
	sm.SetWarmKeyHeightSource(check, cache.WarmKeyRevision)
	prefix, err := sm.ValidateDiffsForAdmission(t.Context(), []types.Diff{first, second})
	require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
	require.Greater(t, cache.WarmKeyRevision(cold), before)
	require.Empty(t, prefix)
	require.Zero(t, sm.LatestNonce())
}

type admissionTipSource struct {
	MainnetHeightSource
	observed *blocks.Header
	recent   int64
	until    time.Time
}

func (s *admissionTipSource) LatestForProofObservation(context.Context) (*blocks.Header, time.Time, error) {
	return s.observed, s.until, nil
}
func (s *admissionTipSource) RecentProofTipHeight() int64 { return s.recent }

func TestWarmAdmissionUsesFreshProofObservation(t *testing.T) {
	builder, owner, source, fresh := heightFixture(t)
	builder.SetWarmKeyHeightChecker(grantOK)
	diff := admissionDiff(t, builder, owner, testutil.WarmKeyBindTx(0, testutil.MustGenerateKey(t).Address(), 1))
	old, err := source.Latest(t.Context())
	require.NoError(t, err)
	var tip *blocks.Header
	for range MainnetCheckpointMaxLag + 2 {
		tip, err = source.AdvanceOne()
		require.NoError(t, err)
	}
	sm := fresh()
	oracle := &admissionTipSource{MainnetHeightSource: source, observed: old, recent: tip.Height}
	sm.mainnetHeights = oracle
	sm.SetWarmKeyHeightChecker(func(_, _ string, _ uint64, height int64, _ time.Time) (bool, error) {
		return height < tip.Height-1, nil // revoked one block ago
	})
	check := func(want error) {
		t.Helper()
		vds, err := sm.ValidateDiffsForAdmission(t.Context(), []types.Diff{diff})
		require.ErrorIs(t, err, want)
		require.Empty(t, vds)
		require.Zero(t, sm.LatestNonce())
	}
	check(types.ErrHeaderPending) // recent by time, too far behind by height
	oracle.observed, oracle.until = tip, time.Now().Add(-time.Second)
	check(types.ErrHeaderPending)
	oracle.until = time.Now().Add(time.Minute)
	check(types.ErrInvalidWarmKeyEntry)
}

func TestMainnetCheckpointBelowFloorRejectsPreviewAndApply(t *testing.T) {
	sm, owner, _, _ := heightFixture(t)
	admissionDiff(t, sm, owner)
	sm.heightSyncFloor.Observe(1, []heightsync.FloorClaim{{Signer: 0, Height: 102, Hash: []byte{1}}})
	height, err := sm.BuildMainnetHeightTx(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(101), height.GetMainnetHeight().Height)
	txs := []*types.DevshardTx{height}
	_, err = sm.PreviewLocalBestEffort(2, txs)
	require.ErrorIs(t, err, heightsync.ErrHeightRegression)
	_, err = sm.ApplyLocal(2, txs)
	require.ErrorIs(t, err, heightsync.ErrHeightRegression)
	require.Equal(t, uint64(1), sm.LatestNonce())
}
