package event_listener

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"common/logging"
	"decentralized-api/apiconfig"

	abcitypes "github.com/cometbft/cometbft/abci/types"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	gogoproto "github.com/cosmos/gogoproto/proto"
	"github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	blockResultsCacheSize     = 8
	escrowLookupBudget        = 2 * time.Second
	escrowLookupParallel      = 8
	hostEventRetryMin         = 200 * time.Millisecond
	hostEventRetryMax         = 5 * time.Second
	hostEventChainFailRetries = 3
	hostEventEarliestRefresh  = 30 * time.Second
	hostEventHeaderBatch      = 20
	hostEventStoreDeadline    = 15 * time.Second
	hostEventBootDeadline     = 30 * time.Second
	blockModePre              = ""
	blockModeBegin            = "BeginBlock"
	blockModeEnd              = "EndBlock"
)

// hostEventRPCDeadline bounds one chain read. Tests shorten it.
var hostEventRPCDeadline = 10 * time.Second

// syncStatusPollInterval is how often the sync checker polls Status. Tests shorten it.
var syncStatusPollInterval = 5 * time.Second

func chainQueryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, hostEventRPCDeadline)
}

// blockResultsCache shares recent BlockResults between the handler walk and
// the host-event feed. A height in flight is fetched once.
type blockResultsCache struct {
	client   TmHTTPClient
	capacity int

	mu       sync.Mutex
	order    []int64
	items    map[int64]*coretypes.ResultBlockResults
	inflight map[int64]*blockResultsCall
}

type blockResultsCall struct {
	done chan struct{}
	res  *coretypes.ResultBlockResults
	err  error
}

func newBlockResultsCache(client TmHTTPClient, capacity int) *blockResultsCache {
	if capacity <= 0 {
		capacity = blockResultsCacheSize
	}
	return &blockResultsCache{
		client:   client,
		capacity: capacity,
		items:    make(map[int64]*coretypes.ResultBlockResults),
		inflight: make(map[int64]*blockResultsCall),
	}
}

func (c *blockResultsCache) Get(ctx context.Context, height int64) (*coretypes.ResultBlockResults, error) {
	if c == nil || c.client == nil {
		return nil, fmt.Errorf("block results: no client")
	}
	c.mu.Lock()
	if res, ok := c.items[height]; ok {
		c.mu.Unlock()
		return res, nil
	}
	if call, ok := c.inflight[height]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &blockResultsCall{done: make(chan struct{})}
	c.inflight[height] = call
	c.mu.Unlock()

	res, err := c.client.BlockResults(ctx, &height)
	if err == nil && res == nil {
		err = fmt.Errorf("block results: empty response")
	}

	c.mu.Lock()
	if err == nil {
		c.storeLocked(height, res)
	}
	call.res, call.err = res, err
	delete(c.inflight, height)
	close(call.done)
	c.mu.Unlock()
	return res, err
}

func (c *blockResultsCache) storeLocked(height int64, res *coretypes.ResultBlockResults) {
	if _, ok := c.items[height]; ok {
		return
	}
	c.items[height] = res
	c.order = append(c.order, height)
	for len(c.order) > c.capacity {
		drop := c.order[0]
		c.order = c.order[1:]
		delete(c.items, drop)
	}
}

// epochSource labels a block height with its epoch. LatestEpoch is the
// current epoch. EpochStart loads an older epoch's poc start height.
type epochSource interface {
	LatestEpoch() (index uint64, pocStart int64, ok bool)
	EpochStart(ctx context.Context, index uint64) (pocStart int64, err error)
}

func (el *EventListener) latestEpoch() (uint64, int64, bool) {
	if el == nil || el.phaseTracker == nil {
		return 0, 0, false
	}
	st := el.phaseTracker.GetCurrentEpochState()
	if st == nil {
		return 0, 0, false
	}
	return st.LatestEpoch.EpochIndex, st.LatestEpoch.PocStartBlockHeight, true
}

func (el *EventListener) epochStart(ctx context.Context, index uint64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, hostEventRPCDeadline)
	defer cancel()
	qc := el.transactionRecorder.NewInferenceQueryClient()
	if qc == nil {
		return 0, fmt.Errorf("epoch %d: no query client", index)
	}
	resp, err := qc.EpochGroupData(ctx, &types.QueryGetEpochGroupDataRequest{
		EpochIndex: index,
		ModelId:    "",
	})
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, fmt.Errorf("epoch %d: empty response", index)
	}
	return int64(resp.EpochGroupData.PocStartBlockHeight), nil
}

type epochBook struct {
	src      epochSource
	mu       sync.Mutex
	starts   map[uint64]int64
	negative map[uint64]int64
}

func (b *epochBook) start(ctx context.Context, index uint64) (int64, error) {
	if st, found := b.get(index); found {
		return st, nil
	}
	st, err := b.src.EpochStart(ctx, index)
	if err != nil {
		return 0, fmt.Errorf("epoch %d: %w", index, err)
	}
	b.put(index, st)
	return st, nil
}

// label reports the epoch of height. It starts from LatestEpoch, which the
// block dispatcher updates only after this feed has been woken, and walks
// back for an older height. A height at or after that epoch's start is
// checked against the next epoch on the chain: the tracker can still name
// epoch N when the chain has already started N+1. A missing next epoch means
// this one contains the height. Any other failure is returned so the height
// is retried instead of stored under N.
func (b *epochBook) label(ctx context.Context, height, tip int64) (uint64, error) {
	if b == nil || b.src == nil {
		return 0, fmt.Errorf("epoch label: no source")
	}
	idx, start, ok := b.src.LatestEpoch()
	if !ok {
		return 0, fmt.Errorf("epoch label: latest epoch unknown")
	}
	b.put(idx, start)
	for {
		st, err := b.ensureStart(ctx, idx, height, tip)
		if err != nil {
			return 0, err
		}
		if height < st {
			if idx == 0 {
				return 0, fmt.Errorf("epoch label: height %d is before epoch 0", height)
			}
			idx--
			continue
		}
		next, err := b.ensureStart(ctx, idx+1, height, tip)
		if err != nil {
			if epochMissing(err) {
				return idx, nil
			}
			return 0, err
		}
		if next <= st {
			return 0, fmt.Errorf("epoch %d starts at %d, not after epoch %d at %d", idx+1, next, idx, st)
		}
		if height < next {
			return idx, nil
		}
		idx++
	}
}

func (b *epochBook) ensureStart(ctx context.Context, index uint64, height, tip int64) (int64, error) {
	if st, found := b.get(index); found {
		return st, nil
	}
	if b.missingAt(index, height) {
		return 0, fmt.Errorf("epoch %d: %w", index, status.Errorf(codes.NotFound, "missing epoch %d", index))
	}
	st, err := b.src.EpochStart(ctx, index)
	if err != nil {
		if epochMissing(err) {
			b.putNegative(index, tip)
		}
		return 0, fmt.Errorf("epoch %d: %w", index, err)
	}
	b.put(index, st)
	return st, nil
}

func epochMissing(err error) bool {
	for err != nil {
		if status.Code(err) == codes.NotFound {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

func (b *epochBook) put(index uint64, start int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.starts == nil {
		b.starts = make(map[uint64]int64)
	}
	b.starts[index] = start
}

func (b *epochBook) get(index uint64) (int64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.starts[index]
	return st, ok
}

// missingAt reports a NotFound already observed at a tip that covers height.
// A miss at tip T is final for every height ≤ T.
func (b *epochBook) missingAt(index uint64, height int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	tip, ok := b.negative[index]
	return ok && height <= tip
}

func (b *epochBook) putNegative(index uint64, tip int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.negative == nil {
		b.negative = make(map[uint64]int64)
	}
	if prev, ok := b.negative[index]; !ok || tip > prev {
		b.negative[index] = tip
	}
}

// HostEventFeed is the only writer of the host-event ring. It walks heights
// in order on its own cursor, emittedHeight, and appends each height with
// BLOCK(H) last.
type HostEventFeed struct {
	bo             *BlockObserver
	ring           *apiconfig.HostEventRing
	results        *blockResultsCache
	epochs         *epochBook
	escrow         escrowQuerier
	escrowSlots    escrowSlotMemo
	localAddr      func() string
	notify         chan struct{}
	sem            chan struct{}
	emitted        atomic.Int64
	store          HostEventStore
	writer         string
	markerPath     string
	writeHead      func(headMarker) error
	markerHeight   int64
	stalled        atomic.Bool
	statusStalled  atomic.Bool
	statusFails    atomic.Int32
	statusFailTip  atomic.Int64
	bootPending    atomic.Bool
	failHeight     int64
	failCount      int
	pruned         bool
	prunedEpoch    uint64
	built          *builtHeight
	hdrs           map[int64]cachedHeader
	earliestMaxAge time.Duration
	retryMin       time.Duration
	retryMax       time.Duration
	rpcDeadline    time.Duration
}

func (f *HostEventFeed) rpcCallCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	d := hostEventRPCDeadline
	if f != nil && f.rpcDeadline > 0 {
		d = f.rpcDeadline
	}
	return context.WithTimeout(ctx, d)
}

func storeCallCtx(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		d = hostEventStoreDeadline
	}
	return context.WithTimeout(ctx, d)
}

// builtHeight is one height whose chain reads already succeeded. A failed
// commit retries these rows and does not fetch the height again.
type builtHeight struct {
	height int64
	epoch  uint64
	events []apiconfig.HostEvent
}

func newHostEventFeed(el *EventListener) *HostEventFeed {
	f := &HostEventFeed{
		bo:      el.blockObserver,
		ring:    el.hostEvents,
		results: el.blockObserver.results,
		epochs:  &epochBook{src: listenerEpochSource{el: el}},
		escrow:  el.escrowQuery,
		localAddr: func() string {
			if el == nil {
				return ""
			}
			return el.localParticipantAddress()
		},
		notify: make(chan struct{}, 1),
		sem:    make(chan struct{}, escrowLookupParallel),
	}
	f.store = el.hostStore
	f.markerPath = markerPath(el.hostDataDir)
	f.writeHead = func(m headMarker) error {
		return writeHeadMarkerFile(f.markerPath, m)
	}
	if f.store != nil {
		f.bootPending.Store(true)
		f.stalled.Store(true)
	}
	return f
}

// listenerEpochSource adapts EventListener to epochSource.
type listenerEpochSource struct {
	el *EventListener
}

func (s listenerEpochSource) LatestEpoch() (uint64, int64, bool) {
	return s.el.latestEpoch()
}

func (s listenerEpochSource) EpochStart(ctx context.Context, index uint64) (int64, error) {
	return s.el.epochStart(ctx, index)
}

// Run walks heights when the observer reports a new status. A failed height is
// retried with backoff so a stalled store recovers without waiting for a new block.
func (f *HostEventFeed) Run(ctx context.Context) {
	minWait := f.retryMin
	if minWait <= 0 {
		minWait = hostEventRetryMin
	}
	maxWait := f.retryMax
	if maxWait <= 0 {
		maxWait = hostEventRetryMax
	}
	wait := minWait
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	arm := func() {
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer.Reset(wait)
		}
		timerC = timer.C
		if wait < maxWait {
			wait *= 2
			if wait > maxWait {
				wait = maxWait
			}
		}
	}
	disarm := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerC = nil
		wait = minWait
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.notify:
			f.drainNotify()
			disarm()
			if f.walk(ctx) {
				arm()
			}
		case <-timerC:
			timerC = nil
			if f.walk(ctx) {
				arm()
			} else {
				wait = minWait
			}
		}
	}
}

// Stalled reports that the feed is waiting on the store, its writer lock,
// chain reads for the same height, or repeated Status failures while the tip
// has not moved.
func (f *HostEventFeed) Stalled() bool {
	if f == nil {
		return false
	}
	return f.stalled.Load() || f.statusStalled.Load()
}

// NoteStatusFailure records one failed sync-checker Status poll. After
// hostEventChainFailRetries failures with the tip unchanged, the feed is
// stalled and GetHostEvents waiters are woken. A tip that moved during the
// streak means NewBlock is still arriving, so the streak is dropped.
func (f *HostEventFeed) NoteStatusFailure() {
	if f == nil {
		return
	}
	tip := f.TipHeight()
	if f.statusFails.Load() == 0 {
		f.statusFailTip.Store(tip)
	} else if tip > f.statusFailTip.Load() {
		f.statusFails.Store(0)
		f.statusFailTip.Store(tip)
		return
	}
	n := f.statusFails.Add(1)
	if n < hostEventChainFailRetries {
		return
	}
	if n == hostEventChainFailRetries {
		logging.Warn("host_event_feed: status polls stalled", types.EventProcessing, "tip", tip, "failures", n)
	}
	if f.statusStalled.CompareAndSwap(false, true) {
		f.wakeReaders()
	}
}

// NoteStatusOK clears the idle Status-failure stall. A store or chain-read
// stall is left in place.
func (f *HostEventFeed) NoteStatusOK() {
	f.clearStatusStall()
}

func (f *HostEventFeed) clearStatusStall() {
	if f == nil {
		return
	}
	f.statusFails.Store(0)
	f.statusFailTip.Store(0)
	f.statusStalled.Store(false)
}

func (f *HostEventFeed) wakeReaders() {
	if f == nil || f.ring == nil {
		return
	}
	f.ring.WakeAll()
}

// EmittedHeight is the last height this feed committed, or 0 before the first one.
func (f *HostEventFeed) EmittedHeight() int64 {
	if f == nil {
		return 0
	}
	return f.emitted.Load()
}

// TipHeight is the observer's current chain height: NewBlock, or a higher
// applied height recovered from the sync checker.
func (f *HostEventFeed) TipHeight() int64 {
	if f == nil || f.bo == nil {
		return 0
	}
	return f.bo.currentBlockHeight.Load()
}

// RingRestored reports that boot has finished with this process's ring.
// False while boot is pending: the ring still holds the process boot nonce,
// and readers take head and generation from the store.
func (f *HostEventFeed) RingRestored() bool {
	if f == nil {
		return false
	}
	return !f.bootPending.Load()
}

// noteChainFail counts consecutive failures of one height. A few failures of
// Status, BlockResults, Header, or the epoch lookup mark the feed stalled.
// The next successful height clears it.
func (f *HostEventFeed) noteChainFail(height int64) {
	if f.failHeight != height {
		f.failHeight = height
		f.failCount = 0
	}
	f.failCount++
	if f.failCount == hostEventChainFailRetries {
		logging.Warn("host_event_feed: chain reads stalled", types.EventProcessing, "height", height, "failures", f.failCount)
	}
	if f.failCount >= hostEventChainFailRetries {
		f.stalled.Store(true)
	}
}

func (f *HostEventFeed) clearChainFail() {
	chainStalled := f.failCount >= hostEventChainFailRetries
	f.failHeight = 0
	f.failCount = 0
	if chainStalled {
		f.stalled.Store(false)
	}
}

func (f *HostEventFeed) drainNotify() {
	for {
		select {
		case <-f.notify:
		default:
			return
		}
	}
}

// walk emits every height after emittedHeight up to the observer tip.
// A fresh feed starts at the tip. A pruned next height, a next height older
// than the previous epoch, or a store that does not match the ring, starts a
// new generation at the tip. An unfinished boot runs again before the first
// append. The 500-block handler jump is not used.
func (f *HostEventFeed) walk(ctx context.Context) bool {
	if f == nil || f.bo == nil || f.ring == nil {
		return false
	}
	tip := f.bo.currentBlockHeight.Load()
	if tip <= 0 {
		return false
	}
	// Hold the writer lock before Status, EpochGroupData, or boot restore.
	if !f.holdWriter(ctx) {
		return true
	}
	if f.bootPending.Load() {
		bootCtx, cancel := storeCallCtx(ctx, hostEventBootDeadline)
		bootHostEventFeed(bootCtx, f)
		cancel()
		if f.bootPending.Load() {
			return true
		}
	}
	if !f.bo.caughtUp.Load() {
		return false
	}
	if f.emitted.Load() == 0 {
		f.emitted.Store(tip - 1)
	}
	earliest, err := f.earliest(ctx)
	if err != nil {
		logging.Warn("host_event_feed: chain status", types.EventProcessing, "error", err)
		f.noteChainFail(f.emitted.Load() + 1)
		return true
	}
	if earliest > f.emitted.Load()+1 {
		if !f.jumpToTip(ctx, tip) {
			return true
		}
		logging.Info("host_event_feed: pruned heights; new generation at tip", types.EventProcessing,
			"earliest", earliest, "tip", tip, "generation", f.ring.Generation())
	}
	next := f.emitted.Load() + 1
	if next > 0 && next <= tip {
		tooOld, err := f.catchUpTooOld(ctx, next)
		if err != nil {
			logging.Warn("host_event_feed: epoch", types.EventProcessing, "height", next, "error", err)
			f.noteChainFail(next)
			return true
		}
		if tooOld {
			if !f.jumpToTip(ctx, tip) {
				return true
			}
			logging.Info("host_event_feed: catch-up older than the previous epoch; new generation at tip", types.EventProcessing,
				"height", next, "tip", tip, "generation", f.ring.Generation())
		}
	}
	jumped := false
	for {
		if ctx.Err() != nil || !f.bo.caughtUp.Load() {
			return false
		}
		h := f.emitted.Load() + 1
		if h <= 0 || h > f.bo.currentBlockHeight.Load() {
			f.clearChainFail()
			return false
		}
		gen := f.ring.Generation()
		if !f.emitHeight(ctx, h) {
			// Divergence moves the cursor to the tip and bumps the generation.
			// Emit that tip once in this walk. Any other failure retries later.
			if !jumped && f.ring.Generation() != gen {
				jumped = true
				continue
			}
			return true
		}
		jumped = false
		f.emitted.Store(h)
	}
}

func (f *HostEventFeed) jumpToTip(ctx context.Context, tip int64) bool {
	if !f.startNewGeneration(ctx) {
		return false
	}
	f.built = nil
	f.hdrs = nil
	f.emitted.Store(tip - 1)
	return true
}

// catchUpTooOld reports whether height is older than the previous epoch.
// Catch-up walks only the current epoch and the one before it. A lookup
// error is returned so the walk retries that height instead of jumping.
func (f *HostEventFeed) catchUpTooOld(ctx context.Context, height int64) (bool, error) {
	if f.epochs == nil || f.epochs.src == nil {
		return false, fmt.Errorf("epoch label: no source")
	}
	current, currentStart, ok := f.epochs.src.LatestEpoch()
	if !ok {
		return false, fmt.Errorf("epoch label: latest epoch unknown")
	}
	f.epochs.put(current, currentStart)
	if current == 0 || height >= currentStart {
		return false, nil
	}
	oldest := oldestRetainedEpoch(current)
	if oldest >= current {
		return false, nil
	}
	prevStart, err := f.epochs.start(ctx, oldest)
	if err != nil {
		return false, err
	}
	return height < prevStart, nil
}

func (f *HostEventFeed) earliest(ctx context.Context) (int64, error) {
	maxAge := f.earliestMaxAge
	if maxAge <= 0 {
		maxAge = hostEventEarliestRefresh
	}
	if h, ok := f.bo.freshEarliest(maxAge); ok {
		return h, nil
	}
	if f.bo.tmClient == nil {
		return 0, fmt.Errorf("no tendermint client")
	}
	ctx, cancel := f.rpcCallCtx(ctx)
	defer cancel()
	st, err := f.bo.tmClient.Status(ctx)
	if err != nil || st == nil {
		if err == nil {
			err = fmt.Errorf("empty status")
		}
		return 0, err
	}
	h := st.SyncInfo.EarliestBlockHeight
	if h <= 0 {
		h = 1
	}
	f.bo.noteEarliest(h)
	return h, nil
}

func (f *HostEventFeed) emitHeight(ctx context.Context, height int64) bool {
	if !f.holdWriter(ctx) {
		return false
	}
	if f.built != nil && f.built.height != height {
		f.built = nil
	}
	if f.built != nil {
		if !f.commitHeight(ctx, f.built.height, f.built.epoch, f.built.events) {
			return false
		}
		f.built = nil
		f.clearChainFail()
		return true
	}
	res, err := f.blockResults(ctx, height)
	if err != nil || res == nil {
		logging.Warn("host_event_feed: BlockResults", types.EventProcessing, "height", height, "error", err)
		f.noteChainFail(height)
		return false
	}
	if f.bo.tmClient == nil {
		f.noteChainFail(height)
		return false
	}
	hdr, hash, err := f.headerFor(ctx, height, f.bo.currentBlockHeight.Load())
	if err != nil || hdr == nil {
		logging.Warn("host_event_feed: Header", types.EventProcessing, "height", height, "error", err)
		f.noteChainFail(height)
		return false
	}
	epoch, err := f.epochs.label(ctx, height, f.TipHeight())
	if err != nil {
		logging.Warn("host_event_feed: epoch", types.EventProcessing, "height", height, "error", err)
		f.noteChainFail(height)
		return false
	}
	events := f.eventsForHeight(ctx, res)
	blockEv, err := blockHostEvent(hdr, hash, epoch)
	if err != nil {
		logging.Warn("host_event_feed: block payload", types.EventProcessing, "height", height, "error", err)
		return false
	}
	events = append(events, blockEv)
	f.built = &builtHeight{height: height, epoch: epoch, events: events}
	if !f.commitHeight(ctx, height, epoch, events) {
		return false
	}
	f.built = nil
	f.clearChainFail()
	return true
}

func (f *HostEventFeed) holdWriter(ctx context.Context) bool {
	if f.store == nil {
		return true
	}
	storeCtx, cancel := storeCallCtx(ctx, hostEventStoreDeadline)
	defer cancel()
	if err := f.store.HoldWriter(storeCtx); err != nil {
		logging.Warn("host_event_feed: writer lock", types.EventProcessing, "error", err)
		f.noteWriterLost(err)
		return false
	}
	return true
}

// noteWriterLost stalls the feed. Losing the writer lock marks the ring
// unrestored so GetHostEvents takes head and generation from the store.
func (f *HostEventFeed) noteWriterLost(err error) {
	f.stalled.Store(true)
	if errors.Is(err, ErrWriterLocked) {
		f.bootPending.Store(true)
	}
}

type cachedHeader struct {
	hdr  *cmttypes.Header
	hash []byte
}

func (f *HostEventFeed) headerFor(ctx context.Context, height, tip int64) (*cmttypes.Header, []byte, error) {
	if h, ok := f.hdrs[height]; ok {
		delete(f.hdrs, height)
		return h.hdr, h.hash, nil
	}
	if tip > height {
		hi := height + hostEventHeaderBatch - 1
		if hi > tip {
			hi = tip
		}
		if hi > height {
			callCtx, cancel := f.rpcCallCtx(ctx)
			res, err := f.bo.tmClient.BlockchainInfo(callCtx, height, hi)
			cancel()
			if err == nil {
				f.rememberHeaders(res)
				if h, ok := f.hdrs[height]; ok {
					delete(f.hdrs, height)
					return h.hdr, h.hash, nil
				}
			}
		}
	}
	ctx, cancel := f.rpcCallCtx(ctx)
	defer cancel()
	hdrRes, err := f.bo.tmClient.Header(ctx, &height)
	if err != nil || hdrRes == nil || hdrRes.Header == nil {
		if err == nil {
			err = fmt.Errorf("empty header")
		}
		return nil, nil, err
	}
	return hdrRes.Header, hdrRes.Header.Hash(), nil
}

func (f *HostEventFeed) rememberHeaders(res *coretypes.ResultBlockchainInfo) {
	if res == nil {
		return
	}
	if f.hdrs == nil {
		f.hdrs = make(map[int64]cachedHeader, len(res.BlockMetas))
	}
	for _, meta := range res.BlockMetas {
		if meta == nil || meta.Header.Height == 0 {
			continue
		}
		hdr := meta.Header
		f.hdrs[hdr.Height] = cachedHeader{hdr: &hdr, hash: append([]byte(nil), meta.BlockID.Hash...)}
	}
}

func (f *HostEventFeed) blockResults(ctx context.Context, height int64) (*coretypes.ResultBlockResults, error) {
	ctx, cancel := f.rpcCallCtx(ctx)
	defer cancel()
	if f.results != nil {
		return f.results.Get(ctx, height)
	}
	if f.bo.tmClient == nil {
		return nil, fmt.Errorf("no tendermint client")
	}
	return f.bo.tmClient.BlockResults(ctx, &height)
}

type pendingEvent struct {
	ev       apiconfig.HostEvent
	escrowID string
}

func (f *HostEventFeed) eventsForHeight(ctx context.Context, res *coretypes.ResultBlockResults) []apiconfig.HostEvent {
	var pending []pendingEvent
	appendBlockEvents := func(mode string) {
		for _, ev := range res.FinalizeBlockEvents {
			if eventMode(ev) == mode {
				pending = append(pending, f.parseABCI(ev)...)
			}
		}
	}
	// The SDK leaves PreBlock events, including grants seeded at upgrade, without a mode attribute.
	appendBlockEvents(blockModePre)
	appendBlockEvents(blockModeBegin)
	for _, tx := range res.TxsResults {
		if tx == nil {
			continue
		}
		for _, ev := range tx.Events {
			pending = append(pending, f.parseABCI(ev)...)
		}
	}
	appendBlockEvents(blockModeEnd)
	if len(pending) > 0 {
		f.filterEscrow(ctx, pending)
	}
	out := make([]apiconfig.HostEvent, 0, len(pending))
	for _, p := range pending {
		if p.ev.Kind == 0 {
			continue
		}
		out = append(out, p.ev)
	}
	return out
}

func (f *HostEventFeed) parseABCI(ev abcitypes.Event) []pendingEvent {
	var parsed []apiconfig.HostEvent
	var err error
	switch ev.Type {
	case escrowCreatedEvent:
		attrs := attrsOf(ev)
		var one apiconfig.HostEvent
		var ok bool
		one, ok, err = parseEscrowCreated(attrs)
		if ok {
			parsed = []apiconfig.HostEvent{one}
		}
	case escrowSettledEvent:
		attrs := attrsOf(ev)
		var one apiconfig.HostEvent
		var ok bool
		one, ok, err = parseEscrowSettled(attrs)
		if ok {
			parsed = []apiconfig.HostEvent{one}
		}
	case maintenanceScheduledEvent:
		attrs := attrsOf(ev)
		var one apiconfig.HostEvent
		var ok bool
		one, ok, err = parseMaintenanceScheduled(attrs)
		if ok && !skipForeignMaintenance(f.addr(), one.Maintenance.Participant) {
			parsed = []apiconfig.HostEvent{one}
		}
	case maintenanceCanceledEvent:
		attrs := attrsOf(ev)
		var one apiconfig.HostEvent
		var ok bool
		one, ok, err = parseMaintenanceCanceled(attrs)
		if ok && !skipForeignMaintenance(f.addr(), one.Maintenance.Participant) {
			parsed = []apiconfig.HostEvent{one}
		}
	case warmKeyGrantedEvent:
		parsed, err = parseWarmKeyEvents(attrsOf(ev), warmKeyGrantedEvent, apiconfig.HostEventKindWarmKeyGranted)
	case warmKeyRevokedEvent:
		parsed, err = parseWarmKeyEvents(attrsOf(ev), warmKeyRevokedEvent, apiconfig.HostEventKindWarmKeyRevoked)
	default:
		return nil
	}
	if err != nil {
		logging.Warn("host_event_feed: skip malformed event", types.EventProcessing, "type", ev.Type, "error", err)
		return nil
	}
	out := make([]pendingEvent, 0, len(parsed))
	for _, evn := range parsed {
		p := pendingEvent{ev: evn}
		if evn.Escrow != nil && (evn.Kind == apiconfig.HostEventKindEscrowCreated || evn.Kind == apiconfig.HostEventKindEscrowSettled) {
			p.escrowID = strconv.FormatUint(evn.Escrow.EscrowID, 10)
		}
		out = append(out, p)
	}
	return out
}

func (f *HostEventFeed) addr() string {
	if f.localAddr == nil {
		return ""
	}
	return f.localAddr()
}

func (f *HostEventFeed) filterEscrow(ctx context.Context, pending []pendingEvent) {
	ids := make([]string, 0)
	seen := map[string]struct{}{}
	settled := map[string]bool{}
	for _, p := range pending {
		if p.escrowID == "" {
			continue
		}
		if p.ev.Kind == apiconfig.HostEventKindEscrowSettled {
			settled[p.escrowID] = true
		}
		if _, ok := seen[p.escrowID]; ok {
			continue
		}
		seen[p.escrowID] = struct{}{}
		ids = append(ids, p.escrowID)
	}
	if len(ids) == 0 {
		return
	}
	lookupCtx, cancel := context.WithTimeout(ctx, escrowLookupBudget)
	defer cancel()
	holds := make([]bool, len(ids))
	resolved := make([]bool, len(ids))
	var wg sync.WaitGroup
	for i := 0; i < len(ids); {
		select {
		case <-lookupCtx.Done():
			i = len(ids)
		case f.sem <- struct{}{}:
			if lookupCtx.Err() != nil {
				<-f.sem
				i = len(ids)
				continue
			}
			idx, id := i, ids[i]
			i++
			if settled[id] {
				if h, ok := f.escrowSlots.take(id); ok {
					holds[idx], resolved[idx] = h, true
					<-f.sem
					continue
				}
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-f.sem }()
				holds[idx], resolved[idx] = escrowMembership(lookupCtx, f.escrow, f.addr(), id)
				if resolved[idx] && !settled[id] {
					f.escrowSlots.put(id, holds[idx])
				}
			}()
		}
	}
	wg.Wait()
	byID := make(map[string]struct{ holds, resolved bool }, len(ids))
	for i, id := range ids {
		byID[id] = struct{ holds, resolved bool }{holds[i], resolved[i]}
	}
	for i := range pending {
		id := pending[i].escrowID
		if id == "" {
			continue
		}
		mem, ok := byID[id]
		if !ok {
			continue
		}
		if mem.resolved && !mem.holds {
			pending[i].ev = apiconfig.HostEvent{}
			continue
		}
		if !mem.resolved {
			logging.Warn("host_events: escrow membership unresolved; appending anyway", types.EventProcessing,
				"escrow_id", id, "kind", pending[i].ev.Kind)
		}
	}
}

func eventMode(ev abcitypes.Event) string {
	for _, attr := range ev.Attributes {
		if attr.Key == "mode" {
			return attr.Value
		}
	}
	return blockModePre
}

func attrsOf(ev abcitypes.Event) map[string][]string {
	out := make(map[string][]string, len(ev.Attributes))
	for _, attr := range ev.Attributes {
		if attr.Key == "mode" {
			continue
		}
		key := ev.Type + "." + attr.Key
		out[key] = append(out[key], attr.Value)
	}
	return out
}

func blockHostEvent(hdr *cmttypes.Header, hash []byte, epoch uint64) (apiconfig.HostEvent, error) {
	raw, err := gogoproto.Marshal(hdr.ToProto())
	if err != nil {
		return apiconfig.HostEvent{}, err
	}
	return apiconfig.HostEvent{
		Kind: apiconfig.HostEventKindBlock,
		Block: &apiconfig.BlockPayload{
			Height:           hdr.Height,
			Hash:             append([]byte(nil), hash...),
			HeaderTimeUnixMs: hdr.Time.UnixMilli(),
			EpochIndex:       epoch,
			Header:           raw,
		},
	}, nil
}
