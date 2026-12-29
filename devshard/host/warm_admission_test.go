package host

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"common/chainoracle/blocks"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
	"github.com/stretchr/testify/require"
)

func advanceAdmissionChain(t *testing.T, f *warmRecoveryFixture, blocksAhead int) {
	t.Helper()
	chain := f.oracle.(interface {
		AdvanceOne() (*blocks.Header, error)
	})
	for range blocksAhead {
		_, err := chain.AdvanceOne()
		require.NoError(t, err)
	}
}

func TestWarmAdmissionRejectsRetiredBindWithoutHostSignatures(t *testing.T) {
	f := newWarmRecoveryFixture(t)
	f.sm.SetWarmKeyHeightChecker(func(c, w string, id uint64, h int64, _ time.Time) (bool, error) {
		return c == f.cold[1].Address() && w == f.warm[0].Address() && id == 1 && h == f.anchor.Height, nil
	})
	old, err := f.sm.BuildMainnetHeightTx(t.Context())
	require.NoError(t, err)
	next := f.sm.LatestNonce() + 1
	txs := []*types.DevshardTx{old, testutil.WarmKeyBindTx(1, f.warm[0].Address(), 1)}
	vd, err := f.sm.PreviewLocalBestEffort(next, txs)
	require.NoError(t, err)
	require.Len(t, vd.Applied, 2)
	diff := testutil.SignDiffWithRoot(t, f.user, "warm-recovery", next, txs, vd.Root)

	// Historical replay accepts the grant at the carried checkpoint. Only
	// first-seen work must pass admission at the host's current tip.
	advanceAdmissionChain(t, f, 1)
	_, err = f.sm.ValidateDiff(diff)
	require.NoError(t, err)
	h := f.host(f.cold[0], stub.NewInferenceEngine(), WithGrace(100))
	reply, err := h.HandleRequest(t.Context(), HostRequest{Diffs: []types.Diff{diff}, Nonce: next})
	require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
	require.Nil(t, reply)
	require.Equal(t, next-1, h.LatestNonce())
	require.Empty(t, f.sm.WarmKeyHistory())
	meta, err := f.store.GetSessionMeta("warm-recovery")
	require.NoError(t, err)
	require.Equal(t, next-1, meta.HostAdmissionNonce)
	require.Equal(t, next-1, meta.LatestNonce)
	records, err := f.store.GetDiffs("warm-recovery", next, next)
	require.NoError(t, err)
	require.Empty(t, records)
}

// The sender can select a genuine old checkpoint, but creates the work only
// after revocation. Historical deterministic validation intentionally accepts
// it; the host must reject it at the network admission boundary, before write.
func retiredWork(t *testing.T, lag int, expiry bool) (*warmRecoveryFixture, types.Diff, types.Diff) {
	t.Helper()
	f := newWarmRecoveryFixture(t)
	expiryTime := f.anchor.Time.Add(time.Second)
	check := func(c, w string, id uint64, h int64, at time.Time) (bool, error) {
		live := h == f.anchor.Height
		if expiry {
			live = !at.After(expiryTime)
		}
		return c == f.cold[1].Address() && w == f.warm[0].Address() && id == 1 && live, nil
	}
	f.sm.SetWarmKeyHeightChecker(check)
	id := f.sm.LatestNonce() + 1
	f.apply(testutil.WarmKeyBindTx(1, f.warm[0].Address(), 1), statetest.StartAtNonce(f.anchor, id))
	old, err := f.sm.BuildMainnetHeightTx(t.Context())
	require.NoError(t, err)
	advanceAdmissionChain(t, f, lag)
	rec, ok := f.sm.GetInference(id)
	require.True(t, ok)
	height, hash := state.StartStamp(&rec)
	stamp := testutil.ReceiptStamp{Height: height, Hash: hash, TimeMs: rec.StartedAtTimeMs}
	confirm := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: id, ObservedHeight: height, ObservedBlockHash: hash, ObservedTimeMs: stamp.TimeMs,
		ExecutorSig: testutil.SignExecutorReceipt(t, f.warm[0], "warm-recovery", id, rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens, stamp),
	}}}
	msg := &types.MsgFinishInference{
		InferenceId: id, ExecutorSlot: 1, EscrowId: "warm-recovery",
		ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40,
		ObservedHeight: height, ObservedBlockHash: hash, ObservedTimeMs: stamp.TimeMs,
	}
	msg.ProposerSig = testutil.SignProposerTx(t, f.warm[0], msg)
	finish := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}
	vd, err := f.sm.PreviewLocalBestEffort(id+1, []*types.DevshardTx{old, confirm, finish})
	require.NoError(t, err)
	require.Len(t, vd.Applied, 3, "the regression must actually contain the work")
	diff := testutil.SignDiffWithRoot(t, f.user, "warm-recovery", id+1, vd.Applied, vd.Root)
	require.True(t, f.sm.CommitValidated(vd))
	fresh, err := f.sm.BuildMainnetHeightTx(t.Context())
	require.NoError(t, err)
	next, err := f.sm.PreviewLocalBestEffort(id+2, []*types.DevshardTx{fresh})
	require.NoError(t, err)
	tail := testutil.SignDiffWithRoot(t, f.user, "warm-recovery", id+2, next.Applied, next.Root)
	restoreAdmissionPrefix(t, f, f.oracle.(state.MainnetHeightSource), check)
	return f, diff, tail
}

// Only the floor, binding and start are durable before the host receives the result.
func restoreAdmissionPrefix(t *testing.T, f *warmRecoveryFixture, source state.MainnetHeightSource, check state.WarmKeyHeightChecker) {
	t.Helper()
	meta, err := f.store.GetSessionMeta("warm-recovery")
	require.NoError(t, err)
	sm, err := state.NewStateMachine("warm-recovery", meta.Config, f.group, 1_000_000, f.user.Address(), signing.NewSecp256k1Verifier(), f.store,
		state.WithVersion("v7"), state.WithMainnetHeights(source), state.WithWarmKeyHeightChecker(check))
	require.NoError(t, err)
	records, err := f.store.GetDiffs("warm-recovery", 1, meta.HostAdmissionNonce)
	require.NoError(t, err)
	require.Len(t, records, int(meta.HostAdmissionNonce))
	for _, rec := range records {
		_, err := sm.ApplyLocalPersistedRecord(rec)
		require.NoError(t, err)
	}
	f.sm = sm
}

func TestBackdatedRetiredWarmWorkRejectedBeforePersistence(t *testing.T) {
	for _, lag := range []int{1, 5} {
		for _, path := range []string{"request", "gossip", "catch-up", "memory"} {
			t.Run(fmt.Sprintf("lag-%d/%s", lag, path), func(t *testing.T) {
				f, diff, tail := retiredWork(t, lag, false)
				before, err := f.sm.ComputeStateRoot()
				require.NoError(t, err)
				var h *Host
				if path == "memory" {
					h, err = NewHost(f.sm, f.cold[0], stub.NewInferenceEngine(), "warm-recovery", f.group, nil, WithChainOracle(f.oracle), WithGrace(100))
					require.NoError(t, err)
					t.Cleanup(h.Close)
				} else {
					h = f.host(f.cold[0], stub.NewInferenceEngine(), WithGrace(100))
				}
				switch path {
				case "gossip":
					sigs, err := h.ApplyRecoveredDiffs(context.Background(), []types.Diff{diff, tail})
					require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
					require.Empty(t, sigs)
				case "catch-up":
					h.ApplyCatchUpDiffs([]types.Diff{diff, tail})
				default:
					response, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff, tail}, Nonce: tail.Nonce})
					require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
					require.Nil(t, response)
				}
				require.Equal(t, diff.Nonce-1, h.LatestNonce())
				after, err := f.sm.ComputeStateRoot()
				require.NoError(t, err)
				require.Equal(t, before, after)
				require.Zero(t, f.sm.SnapshotState().HostStats[1].Cost)
				records, err := f.store.GetDiffs("warm-recovery", diff.Nonce, tail.Nonce)
				require.NoError(t, err)
				require.Empty(t, records)
			})
		}
	}
}

func TestBackdatedExpiredWarmWorkRejectedWithinHeightLag(t *testing.T) {
	f, diff, _ := retiredWork(t, 2, true)
	h := f.host(f.cold[0], stub.NewInferenceEngine(), WithGrace(100))
	_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}, Nonce: diff.Nonce})
	require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
	require.Equal(t, diff.Nonce-1, h.LatestNonce())
}

func TestWarmAdmissionUnavailableViewDoesNotMutateAndRetries(t *testing.T) {
	f, diff, _ := retiredWork(t, 1, false)
	var unavailable atomic.Bool
	unavailable.Store(true)
	anchor := f.sm.SnapshotState().Config.MainnetAnchorHeight
	f.sm.SetWarmKeyHeightChecker(func(c, w string, id uint64, h int64, at time.Time) (bool, error) {
		if unavailable.Load() && h > anchor {
			return false, fmt.Errorf("grant source behind admission height")
		}
		return true, nil
	})
	h := f.host(f.cold[0], stub.NewInferenceEngine(), WithGrace(100))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := h.HandleRequest(ctx, HostRequest{Diffs: []types.Diff{diff}, Nonce: diff.Nonce})
	require.ErrorIs(t, err, types.ErrHeaderPending)
	require.Equal(t, diff.Nonce-1, h.LatestNonce())
	records, err := f.store.GetDiffs("warm-recovery", diff.Nonce, diff.Nonce)
	require.NoError(t, err)
	require.Empty(t, records)
	unavailable.Store(false)
	response, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}, Nonce: diff.Nonce})
	require.NoError(t, err)
	require.NotEmpty(t, response.StateSig)
	require.Equal(t, diff.Nonce, h.LatestNonce())
}

func TestHostAdmissionReplayPreservesAcceptedHistoryButRechecksLegacyRows(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("admitted-%t", accepted), func(t *testing.T) {
			f, diff, _ := retiredWork(t, 1, false)
			// A true row models prior admission while the grant was live. The false
			// case models the old implementation's unchecked on-disk work.
			require.NoError(t, f.store.AppendDiff("warm-recovery", types.DiffRecord{Diff: diff, StateHash: diff.PostStateRoot, HostAdmitted: accepted}))
			records, err := f.store.GetDiffs("warm-recovery", diff.Nonce, diff.Nonce)
			require.NoError(t, err)
			root, err := ReplayStoredDiff(context.Background(), f.sm, f.store, "warm-recovery", records[0])
			if accepted {
				require.NoError(t, err)
				require.Equal(t, diff.PostStateRoot, root)
				require.Equal(t, uint64(120), f.sm.SnapshotState().HostStats[1].Cost)
			} else {
				require.ErrorIs(t, err, types.ErrInvalidWarmKeyEntry)
				require.Equal(t, diff.Nonce-1, f.sm.LatestNonce())
				meta, err := f.store.GetSessionMeta("warm-recovery")
				require.NoError(t, err)
				require.Equal(t, diff.Nonce-1, meta.HostAdmissionNonce)
			}
		})
	}
}

func TestFreshTailCannotSignAnUncheckedStoredPrefix(t *testing.T) {
	f, diff, tail := retiredWork(t, 1, false)
	require.NoError(t, f.store.AppendDiff("warm-recovery", types.DiffRecord{Diff: diff, StateHash: diff.PostStateRoot}))
	_, err := f.sm.ApplyDiff(diff)
	require.NoError(t, err) // legacy in-memory recovery
	h := f.host(f.cold[0], stub.NewInferenceEngine(), WithGrace(100))
	response, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{tail}, Nonce: tail.Nonce})
	require.ErrorIs(t, err, storage.ErrHostAdmissionGap)
	require.Nil(t, response)
	records, err := f.store.GetDiffs("warm-recovery", tail.Nonce, tail.Nonce)
	require.NoError(t, err)
	require.Empty(t, records)
	_, _, err = h.signState(t.Context(), diff.Nonce, diff.PostStateRoot)
	require.ErrorIs(t, err, types.ErrHeaderPending)
}

type unavailableAdmissionTip struct{ state.MainnetHeightSource }

func (s unavailableAdmissionTip) Latest(context.Context) (*blocks.Header, error) {
	return nil, fmt.Errorf("mainnet tip unavailable")
}

func TestWarmAdmissionMissingTipLeavesWorkUnwritten(t *testing.T) {
	f, diff, _ := retiredWork(t, 1, false)
	restoreAdmissionPrefix(t, f, unavailableAdmissionTip{f.oracle.(state.MainnetHeightSource)},
		func(string, string, uint64, int64, time.Time) (bool, error) { return true, nil })
	h := f.host(f.cold[0], stub.NewInferenceEngine(), WithGrace(100))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := h.HandleRequest(ctx, HostRequest{Diffs: []types.Diff{diff}, Nonce: diff.Nonce})
	require.ErrorIs(t, err, types.ErrHeaderPending)
	require.Equal(t, diff.Nonce-1, h.LatestNonce())
	records, err := f.store.GetDiffs("warm-recovery", diff.Nonce, diff.Nonce)
	require.NoError(t, err)
	require.Empty(t, records)
}

func TestHostAdmissionSharedPrefixReplaysAfterRetirement(t *testing.T) {
	f, diff, tail := retiredWork(t, 1, false)
	// A sibling admitted the result before revocation. This replica receives
	// the stored result and a fresh tail after revocation.
	require.NoError(t, f.store.AppendDiff("warm-recovery", types.DiffRecord{Diff: diff, StateHash: diff.PostStateRoot, HostAdmitted: true}))
	h := f.host(f.cold[0], stub.NewInferenceEngine(), WithGrace(100))
	response, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff, tail}, Nonce: tail.Nonce})
	require.NoError(t, err)
	require.NotEmpty(t, response.StateSig)
	root, err := f.sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, tail.PostStateRoot, root)
	require.Equal(t, tail.Nonce, h.LatestNonce())
	meta, err := f.store.GetSessionMeta("warm-recovery")
	require.NoError(t, err)
	require.Equal(t, tail.Nonce, meta.HostAdmissionNonce)
}

type waitingAdmissionProof struct {
	state.MainnetHeightSource
	entered chan struct{}
	release chan struct{}
}

func (s waitingAdmissionProof) LightBlockAt(ctx context.Context, height int64) ([]byte, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return s.MainnetHeightSource.LightBlockAt(ctx, height)
	}
}

func TestWarmAdmissionSlowProofAllowsSharedStoreCatchUp(t *testing.T) {
	f, diff, _ := retiredWork(t, 1, false)
	source := waitingAdmissionProof{f.oracle.(state.MainnetHeightSource), make(chan struct{}, 1), make(chan struct{})}
	restoreAdmissionPrefix(t, f, source, func(_, _ string, _ uint64, h int64, _ time.Time) (bool, error) {
		return h == f.anchor.Height, nil
	})
	h := f.host(f.cold[0], stub.NewInferenceEngine())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, err := h.applyDiffsLocked(ctx, []types.Diff{diff})
		done <- err
	}()
	select {
	case <-source.entered:
	case <-ctx.Done():
		t.Fatal("live proof was never requested")
	}

	// A sibling's accepted prefix must remain readable while proof I/O waits.
	require.NoError(t, f.store.AppendDiff("warm-recovery", types.DiffRecord{Diff: diff, StateHash: diff.PostStateRoot, HostAdmitted: true}))
	caughtUp := make(chan error, 1)
	go func() { caughtUp <- h.CatchUpFromStore(ctx) }()
	select {
	case err := <-caughtUp:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("store replay blocked on the live proof")
	}
	close(source.release)
	require.NoError(t, <-done)
	require.Equal(t, diff.Nonce, h.LatestNonce())
	require.Equal(t, uint64(120), f.sm.SnapshotState().HostStats[1].Cost)
}
