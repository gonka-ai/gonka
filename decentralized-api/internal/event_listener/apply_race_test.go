package event_listener

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"decentralized-api/apiconfig"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/stretchr/testify/require"
)

// applyWindowRPC models CometBFT's commit window: Status.LatestBlockHeight
// moves when the block is saved, and BlockResults succeeds only after apply.
type applyWindowRPC struct {
	mu      sync.Mutex
	latest  int64
	applied int64
	brCalls map[int64]int
}

func newApplyWindowRPC(applied int64) *applyWindowRPC {
	return &applyWindowRPC{
		latest:  applied,
		applied: applied,
		brCalls: map[int64]int{},
	}
}

func (c *applyWindowRPC) saveBlock(height int64) {
	c.mu.Lock()
	c.latest = height
	c.mu.Unlock()
}

func (c *applyWindowRPC) applyBlock(height int64) {
	c.mu.Lock()
	if height > c.applied {
		c.applied = height
	}
	if height > c.latest {
		c.latest = height
	}
	c.mu.Unlock()
}

func (c *applyWindowRPC) blockResultCalls(height int64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.brCalls[height]
}

func (c *applyWindowRPC) BlockResults(ctx context.Context, height *int64) (*coretypes.ResultBlockResults, error) {
	h := int64(0)
	if height != nil {
		h = *height
	}
	c.mu.Lock()
	c.brCalls[h]++
	applied := c.applied
	c.mu.Unlock()
	if h <= 0 || h > applied {
		return nil, errors.New("block results not ready")
	}
	return &coretypes.ResultBlockResults{}, nil
}

func (c *applyWindowRPC) Header(ctx context.Context, height *int64) (*coretypes.ResultHeader, error) {
	h := int64(0)
	if height != nil {
		h = *height
	}
	return &coretypes.ResultHeader{Header: testHeader(h)}, nil
}

func (c *applyWindowRPC) BlockchainInfo(ctx context.Context, minHeight, maxHeight int64) (*coretypes.ResultBlockchainInfo, error) {
	metas := make([]*cmttypes.BlockMeta, 0, maxHeight-minHeight+1)
	for h := minHeight; h <= maxHeight; h++ {
		hdr := testHeader(h)
		metas = append(metas, &cmttypes.BlockMeta{
			BlockID: cmttypes.BlockID{Hash: hdr.Hash()},
			Header:  *hdr,
		})
	}
	return &coretypes.ResultBlockchainInfo{LastHeight: maxHeight, BlockMetas: metas}, nil
}

func (c *applyWindowRPC) Status(ctx context.Context) (*coretypes.ResultStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &coretypes.ResultStatus{
		SyncInfo: coretypes.SyncInfo{
			LatestBlockHeight:   c.latest,
			EarliestBlockHeight: 1,
		},
	}, nil
}

func TestRecordSyncHeights_RaisesTipOnlyToLastAppliedHeight(t *testing.T) {
	bo := NewBlockObserverWithClient(&apiconfig.ConfigManager{}, newMockTmHTTPClient(0))
	bo.currentBlockHeight.Store(10)
	el := &EventListener{blockObserver: bo}

	el.recordSyncHeights(1, 12)
	require.Equal(t, int64(11), bo.currentBlockHeight.Load())
	require.Equal(t, int64(1), bo.earliestBlock.Load())

	el.recordSyncHeights(1, 11)
	require.Equal(t, int64(11), bo.currentBlockHeight.Load())
}

func TestHandlerWalk_StatusPollDuringApplyDoesNotFetchUnappliedHeight(t *testing.T) {
	const applied int64 = 20
	const next = applied + 1

	rpc := newApplyWindowRPC(applied)
	bo := NewBlockObserverWithClient(&apiconfig.ConfigManager{}, rpc)
	bo.currentBlockHeight.Store(applied)
	bo.lastQueriedBlockHeight.Store(applied)
	bo.lastProcessedBlockHeight.Store(applied)
	bo.caughtUp.Store(true)
	el := &EventListener{blockObserver: bo}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go bo.Process(ctx)

	rpc.saveBlock(next)
	el.recordSyncHeights(1, next)

	require.Equal(t, applied, bo.currentBlockHeight.Load())
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, applied, bo.lastQueriedBlockHeight.Load())
	require.Zero(t, rpc.blockResultCalls(next))

	rpc.applyBlock(next)
	bo.updateStatus(next, true)

	require.Eventually(t, func() bool {
		return bo.lastQueriedBlockHeight.Load() == next
	}, 2*time.Second, 10*time.Millisecond)
	require.Greater(t, rpc.blockResultCalls(next), 0)
}

func TestHostEventFeed_StatusPollDuringApplyDoesNotStallOnUnappliedHeight(t *testing.T) {
	const applied int64 = 20
	const next = applied + 1

	rpc := newApplyWindowRPC(applied)
	ring := apiconfig.NewHostEventRing(4096, 7)
	bo := NewBlockObserverWithClient(&apiconfig.ConfigManager{}, rpc)
	cache := newBlockResultsCache(rpc, blockResultsCacheSize)
	bo.results = cache
	f := &HostEventFeed{
		bo:        bo,
		ring:      ring,
		results:   cache,
		epochs:    &epochBook{src: defaultEpochs()},
		localAddr: func() string { return "host-a" },
		notify:    make(chan struct{}, 1),
		sem:       make(chan struct{}, escrowLookupParallel),
	}
	bo.feedNotify = f.notify
	bo.currentBlockHeight.Store(applied)
	bo.caughtUp.Store(true)
	f.emitted.Store(applied)
	el := &EventListener{blockObserver: bo}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go f.Run(ctx)

	rpc.saveBlock(next)
	el.recordSyncHeights(1, next)

	require.Equal(t, applied, f.TipHeight())
	time.Sleep(800 * time.Millisecond)
	require.Equal(t, applied, f.EmittedHeight())
	require.False(t, f.Stalled())
	require.Zero(t, rpc.blockResultCalls(next))

	rpc.applyBlock(next)
	bo.updateStatus(next, true)

	require.Eventually(t, func() bool {
		return f.EmittedHeight() == next && !f.Stalled()
	}, 2*time.Second, 10*time.Millisecond)
}

func TestNewBlock_SameHeightWakesWalkAfterFailedResults(t *testing.T) {
	const height int64 = 21

	rpc := newApplyWindowRPC(height - 1)
	rpc.saveBlock(height)
	bo := NewBlockObserverWithClient(&apiconfig.ConfigManager{}, rpc)
	bo.currentBlockHeight.Store(height)
	bo.lastQueriedBlockHeight.Store(height - 1)
	bo.lastProcessedBlockHeight.Store(height - 1)
	bo.caughtUp.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go bo.Process(ctx)

	wake(bo.notify)
	require.Eventually(t, func() bool {
		return rpc.blockResultCalls(height) >= 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, height-1, bo.lastQueriedBlockHeight.Load())

	rpc.applyBlock(height)
	bo.updateStatus(height, true)

	require.Eventually(t, func() bool {
		return bo.lastQueriedBlockHeight.Load() == height
	}, 2*time.Second, 10*time.Millisecond)
}

func TestRecordSyncHeights_MissedNewBlockCatchesUpAfterNextSave(t *testing.T) {
	const applied int64 = 20
	const missed = applied + 1
	const saved = missed + 1

	rpc := newApplyWindowRPC(applied)
	bo := NewBlockObserverWithClient(&apiconfig.ConfigManager{}, rpc)
	bo.currentBlockHeight.Store(applied)
	bo.lastQueriedBlockHeight.Store(applied)
	bo.lastProcessedBlockHeight.Store(applied)
	bo.caughtUp.Store(true)
	el := &EventListener{blockObserver: bo}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go bo.Process(ctx)

	rpc.saveBlock(missed)
	rpc.applyBlock(missed)
	rpc.saveBlock(saved)
	el.recordSyncHeights(1, saved)

	require.Equal(t, missed, bo.currentBlockHeight.Load())
	require.Eventually(t, func() bool {
		return bo.lastQueriedBlockHeight.Load() == missed
	}, 2*time.Second, 10*time.Millisecond)
	require.Zero(t, rpc.blockResultCalls(saved))
}
