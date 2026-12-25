package gossip

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"devshard/logging"
	"devshard/storage"
	"devshard/types"
	"google.golang.org/protobuf/proto"
)

// nonceRecord tracks state hash seen at a given nonce.
type nonceRecord struct {
	stateHash   []byte
	stateSig    []byte
	slotID      uint32
	seenAt      time.Time
	rebroadcast bool // true after first rebroadcast
}

// Gossip propagates nonce notifications and detects equivocation.
type Gossip struct {
	mu       sync.Mutex
	escrowID string
	slotID   uint32
	peers    []PeerClient
	seen     map[uint64]*nonceRecord
	K        int           // fanout, default 10
	StaleTTL time.Duration // how long unapplied nonces stay before re-gossip

	highestSeen uint64 // tracked O(1); the recovery target, capped by acceptWindow

	// recoveryFrom is the next nonce a recovery attempt will fetch.
	// recoveryLimit is the inclusive end of that attempt. Both are zero
	// when no attempt is in progress. An announced nonce past recoveryLimit
	// does not extend the attempt.
	recoveryFrom  uint64
	recoveryLimit uint64

	mempool           MempoolSink    // receives forwarded txs
	sigAccumulator    SigAccumulator // receives sigs for applied nonces
	diffFetcher       DiffFetcher    // fetches diffs from peers for recovery
	stateUpdater      StateUpdater   // applies recovered diffs
	RecoveryDelay     time.Duration  // delay before recovery triggers (default 60s)
	RecoveryTick      time.Duration  // recovery loop interval (default 60s)
	lastAfterReq      time.Time      // last time AfterRequest was called
	lastAfterReqNonce uint64         // nonce from the most recent AfterRequest call

	broadcastedTxs []map[uint64]bool
	failedTxs      []gossipRetryQueue

	stopCh    chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
	started   atomic.Bool
}

// NonceStatus is the local gossip record for a nonce. It is intended for
// diagnostics; callers receive copies of the signature material.
type NonceStatus struct {
	StateHash []byte
	StateSig  []byte
	SlotID    uint32
}

func NewGossip(escrowID string, slotID uint32, peers []PeerClient, mempool MempoolSink, opts ...GossipOption) *Gossip {
	g := &Gossip{
		escrowID:       escrowID,
		slotID:         slotID,
		peers:          peers,
		seen:           make(map[uint64]*nonceRecord),
		K:              10,
		StaleTTL:       120 * time.Second,
		RecoveryDelay:  60 * time.Second,
		RecoveryTick:   60 * time.Second,
		mempool:        mempool,
		broadcastedTxs: make([]map[uint64]bool, len(peers)),
		failedTxs:      make([]gossipRetryQueue, len(peers)),
		stopCh:         make(chan struct{}),
		stopped:        make(chan struct{}),
	}
	for _, o := range opts {
		o(g)
	}
	return g
}

// PeerCount is the number of outbound gossip peers (not including this host).
func (g *Gossip) PeerCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.peers)
}

// GossipOption configures optional Gossip behavior.
type GossipOption func(*Gossip)

// WithSigAccumulator sets the callback for accumulating gossip signatures.
func WithSigAccumulator(acc SigAccumulator) GossipOption {
	return func(g *Gossip) { g.sigAccumulator = acc }
}

// WithRecovery configures the recovery dependencies.
func WithRecovery(fetcher DiffFetcher, updater StateUpdater) GossipOption {
	return func(g *Gossip) {
		g.diffFetcher = fetcher
		g.stateUpdater = updater
	}
}

// SetRecovery configures the recovery dependencies after construction.
// Use WithRecovery option when deps are available at construction time.
func (g *Gossip) SetRecovery(fetcher DiffFetcher, updater StateUpdater) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.diffFetcher = fetcher
	g.stateUpdater = updater
}

// AfterRequest is called after a successful host request.
// It propagates the nonce+stateHash to K random peers.
func (g *Gossip) AfterRequest(ctx context.Context, nonce uint64, stateHash, stateSig []byte) {
	g.AfterRequestFrom(ctx, nonce, stateHash, stateSig, g.slotID)
}

// AfterRequestFrom propagates a signature with its current authorized slot.
func (g *Gossip) AfterRequestFrom(ctx context.Context, nonce uint64, stateHash, stateSig []byte, senderSlot uint32) {
	g.mu.Lock()
	g.seen[nonce] = &nonceRecord{
		stateHash: stateHash,
		stateSig:  stateSig,
		slotID:    senderSlot,
		seenAt:    time.Now(),
	}
	if nonce > g.highestSeen {
		g.highestSeen = nonce
	}
	g.lastAfterReq = time.Now()
	g.lastAfterReqNonce = nonce
	peers := g.pickPeers()
	g.mu.Unlock()

	g.sendNonceToPeers(ctx, peers, nonce, stateHash, stateSig, senderSlot)
}

// OnNonceReceived handles incoming nonce notifications from peers.
// Returns an error if equivocation is detected (same nonce, different hash).
func (g *Gossip) OnNonceReceived(nonce uint64, stateHash, stateSig []byte, senderSlot uint32) error {
	g.mu.Lock()

	existing, ok := g.seen[nonce]
	if ok {
		if !bytes.Equal(existing.stateHash, stateHash) {
			g.mu.Unlock()
			g.checkStateConflict(nonce, existing.stateHash, stateHash, existing.slotID, senderSlot)
			return fmt.Errorf("equivocation at nonce %d: hash %x vs %x (slots %d vs %d)",
				nonce, existing.stateHash, stateHash, existing.slotID, senderSlot)
		}
		// Already seen with same hash. Try to accumulate signature.
		if g.sigAccumulator != nil {
			acc := g.sigAccumulator
			g.mu.Unlock()
			if err := acc.AccumulateGossipSig(nonce, stateHash, stateSig, senderSlot); err != nil {
				logging.Debug("accumulate gossip sig failed", "subsystem", "gossip", "nonce", nonce, "error", err)
			}
			return nil
		}
		g.mu.Unlock()
		return nil
	}

	// A signed nonce needs no stored diff. One past the window is dropped:
	// it is not stored, does not move the recovery target, and is not
	// forwarded. A host that far behind catches up through its own requests.
	if limit := acceptWindow(g.lastAfterReqNonce); nonce > limit {
		g.mu.Unlock()
		logging.Debug("gossip nonce past the accept window dropped", "subsystem", "gossip",
			"nonce", nonce, "limit", limit, "slot", senderSlot)
		return nil
	}

	g.seen[nonce] = &nonceRecord{
		stateHash: stateHash,
		stateSig:  stateSig,
		slotID:    senderSlot,
		seenAt:    time.Now(),
	}
	if nonce > g.highestSeen {
		g.highestSeen = nonce
	}
	peers := g.pickPeers()
	g.mu.Unlock()

	// Amplification: forward new nonce to K random peers.
	go g.sendNonceToPeers(context.Background(), peers, nonce, stateHash, stateSig, senderSlot)

	return nil
}

// acceptWindow is the highest gossiped nonce accepted while this host is at
// lastApplied.
func acceptWindow(lastApplied uint64) uint64 {
	if lastApplied > ^uint64(0)-maxRecoverySpan {
		return ^uint64(0)
	}
	return lastApplied + maxRecoverySpan
}

// NonceStatus returns the local record for a gossiped nonce.
func (g *Gossip) NonceStatus(nonce uint64) (NonceStatus, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	record, ok := g.seen[nonce]
	if !ok {
		return NonceStatus{}, false
	}
	return NonceStatus{
		StateHash: bytes.Clone(record.stateHash),
		StateSig:  bytes.Clone(record.stateSig),
		SlotID:    record.slotID,
	}, true
}

// OnTxsReceived handles incoming transactions from peers.
func (g *Gossip) OnTxsReceived(txs []*types.DevshardTx) {
	if g.mempool == nil {
		return
	}
	for _, tx := range txs {
		g.mempool.AddTx(tx)
	}
}

// HighestSeen returns the highest nonce seen via gossip or AfterRequest.
func (g *Gossip) HighestSeen() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.highestSeen
}

// PruneBelow removes seen-map entries below nonce - margin.
// Called by the host after successful finalization. The 100-nonce margin
// keeps a window for late-arriving equivocation evidence.
func (g *Gossip) PruneBelow(nonce uint64) {
	const margin = 100
	g.mu.Lock()
	defer g.mu.Unlock()

	if nonce <= margin {
		return
	}
	cutoff := nonce - margin
	for n := range g.seen {
		if n < cutoff {
			delete(g.seen, n)
		}
	}

	// Cap dedup map to prevent unbounded growth. Clearing causes at most
	// one redundant broadcast per tx, which is harmless.
	const maxBroadcastedTxs = 10000
	for i, sent := range g.broadcastedTxs {
		if len(sent) > maxBroadcastedTxs && !g.failedTxs[i].overflow {
			for hash, delivered := range sent {
				if delivered {
					delete(sent, hash)
				}
			}
		}
	}
}

// BroadcastTxs sends txs to ALL peers with dedup.
// Stale txs are rare and critical, so we broadcast to everyone (not K random).
func (g *Gossip) BroadcastTxs(ctx context.Context, txs []*types.DevshardTx) {
	if len(txs) == 0 {
		g.retryBroadcasts(ctx)
		return
	}
	entries := make([]gossipTx, 0, len(txs))
	for _, tx := range txs {
		item := newGossipTx(tx)
		if item.wireBytes > gossipBatchWireBytes {
			logging.Warn("transaction exceeds gossip wire limit", "subsystem", "gossip", "tx_hash", item.hash)
			continue
		}
		entries = append(entries, item)
	}
	var wg sync.WaitGroup
	for peerIndex, peer := range g.peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for remaining := entries; len(remaining) != 0; {
				count := gossipBatchPrefix(remaining)
				batch := remaining[:count]
				remaining = remaining[count:]
				g.mu.Lock()
				pending := make([]gossipTx, 0, len(batch))
				sent := g.sentTxsLocked(peerIndex)
				retry := &g.failedTxs[peerIndex]
				for _, item := range batch {
					if _, exists := sent[item.hash]; exists || retry.contains(item.hash) {
						continue
					}
					sent[item.hash] = false
					pending = append(pending, item)
				}
				g.mu.Unlock()
				if len(pending) == 0 {
					continue
				}
				delivered, err := sendGossipBatch(ctx, peer, pending)
				g.mu.Lock()
				for i, item := range pending {
					if i >= delivered {
						delete(sent, item.hash)
						retry.push(item)
					} else {
						sent[item.hash] = true
					}
				}
				g.mu.Unlock()
				if err != nil {
					logging.Debug("gossip send failed", "subsystem", "gossip", "error", err)
				}
			}
		}()
	}
	wg.Wait()
}

const (
	maxGossipRetryEntries = 10000
	gossipRetryInterval   = 2 * time.Second
	gossipBatchTimeout    = 5 * time.Second
	gossipRetryBudget     = gossipBatchTimeout + time.Second
	gossipBatchWireBytes  = types.PeerRequestWireLimit - types.PeerWireFramingReserve
)

type gossipTx struct {
	hash      uint64
	tx        *types.DevshardTx
	wireBytes int
}

func newGossipTx(tx *types.DevshardTx) gossipTx {
	return gossipTx{hash: types.TxHash(tx), tx: tx, wireBytes: types.TxListEntryWireBytes(proto.Size(tx))}
}

func gossipBatchPrefix(entries []gossipTx) int {
	left := gossipBatchWireBytes
	for i, item := range entries[:min(len(entries), types.MaxTxListSize)] {
		left -= item.wireBytes
		if left < 0 {
			return i
		}
	}
	return min(len(entries), types.MaxTxListSize)
}

type gossipRetryQueue struct {
	items    []gossipTx
	keys     map[uint64]struct{}
	overflow bool
	draining bool
}

func (q *gossipRetryQueue) contains(hash uint64) bool {
	_, ok := q.keys[hash]
	return ok
}

func (q *gossipRetryQueue) push(item gossipTx) {
	if q.contains(item.hash) {
		return
	}
	if len(q.items) == maxGossipRetryEntries {
		q.overflow = true
		return
	}
	if q.keys == nil {
		q.keys = make(map[uint64]struct{})
	}
	q.keys[item.hash] = struct{}{}
	q.items = append(q.items, item)
}

func (g *Gossip) sentTxsLocked(index int) map[uint64]bool {
	if g.broadcastedTxs[index] == nil {
		g.broadcastedTxs[index] = make(map[uint64]bool)
	}
	return g.broadcastedTxs[index]
}

func sendGossipBatch(ctx context.Context, peer PeerClient, entries []gossipTx) (int, error) {
	sendCtx, cancel := context.WithTimeout(ctx, gossipBatchTimeout)
	if err := sendCtx.Err(); err != nil {
		cancel()
		return 0, err
	}
	txs := make([]*types.DevshardTx, len(entries))
	for i, item := range entries {
		txs[i] = item.tx
	}
	err := peer.GossipTxs(sendCtx, txs)
	cancel()
	if err == nil {
		return len(entries), nil
	}
	if !errors.Is(err, types.ErrGossipBatchRejected) {
		return 0, err
	}
	if len(entries) == 1 {
		logging.Warn("peer permanently rejected gossip transaction", "subsystem", "gossip", "tx_hash", entries[0].hash, "error", err)
		return 1, nil
	}
	mid := len(entries) / 2
	left, err := sendGossipBatch(ctx, peer, entries[:mid])
	if err != nil {
		return left, err
	}
	right, err := sendGossipBatch(ctx, peer, entries[mid:])
	return left + right, err
}

func (g *Gossip) retryBroadcasts(ctx context.Context) {
	var wg sync.WaitGroup
	for index, peer := range g.peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, gossipRetryBudget)
			defer cancel()
			g.drainRetryQueue(ctx, index, peer)
		}()
	}
	wg.Wait()
}

func (g *Gossip) drainRetryQueue(ctx context.Context, index int, peer PeerClient) {
	g.mu.Lock()
	q := &g.failedTxs[index]
	if q.draining || (len(q.items) == 0 && !q.overflow) {
		g.mu.Unlock()
		return
	}
	q.draining = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		q.draining = false
		g.mu.Unlock()
	}()

	for ctx.Err() == nil {
		g.mu.Lock()
		count := gossipBatchPrefix(q.items)
		batch := slices.Clone(q.items[:count])
		refill := count == 0 && q.overflow
		g.mu.Unlock()
		if refill {
			if g.refillGossipOverflow(ctx, index) {
				continue
			}
			return
		}
		if len(batch) == 0 {
			return
		}
		delivered, err := sendGossipBatch(ctx, peer, batch)
		g.mu.Lock()
		sent := g.sentTxsLocked(index)
		for _, item := range batch[:delivered] {
			sent[item.hash] = true
			delete(q.keys, item.hash)
		}
		clear(q.items[:delivered])
		q.items = q.items[delivered:]
		if len(q.items) == 0 {
			q.items = nil
		}
		g.mu.Unlock()
		if err != nil {
			logging.Debug("gossip retry failed", "subsystem", "gossip", "error", err)
			return
		}
	}
}

func (g *Gossip) refillGossipOverflow(ctx context.Context, index int) bool {
	source, ok := g.mempool.(interface{ Txs() []*types.DevshardTx })
	if !ok {
		g.mu.Lock()
		g.failedTxs[index].overflow = false
		g.mu.Unlock()
		logging.Warn("gossip overflow needs transaction re-offer", "subsystem", "gossip", "peer_index", index)
		return false
	}
	txs := source.Txs()
	entries := make([]gossipTx, 0, len(txs))
	for _, tx := range txs {
		if ctx.Err() != nil {
			return false
		}
		item := newGossipTx(tx)
		if item.wireBytes <= gossipBatchWireBytes {
			entries = append(entries, item)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	q := &g.failedTxs[index]
	q.overflow = false
	sent := g.sentTxsLocked(index)
	for _, item := range entries {
		if _, exists := sent[item.hash]; !exists {
			q.push(item)
		}
	}
	return len(q.items) != 0
}

// Start begins the background re-propagation and recovery loops.
func (g *Gossip) Start(ctx context.Context) {
	g.started.Store(true)
	go g.backgroundLoop(ctx)
}

// Stop halts the background loop. Safe to call multiple times.
func (g *Gossip) Stop() {
	g.closeOnce.Do(func() {
		close(g.stopCh)
		if !g.started.Load() {
			close(g.stopped)
		}
	})
	<-g.stopped
}

func (g *Gossip) backgroundLoop(ctx context.Context) {
	defer close(g.stopped)
	retryCtx, cancelRetry := context.WithCancel(ctx)
	retryDone := make(chan struct{})
	go func() {
		defer close(retryDone)
		g.runBroadcastRetries(retryCtx)
	}()
	defer func() {
		cancelRetry()
		<-retryDone
	}()
	rebroadcastTicker := time.NewTicker(30 * time.Second)
	defer rebroadcastTicker.Stop()

	recoveryTick := g.RecoveryTick
	if recoveryTick <= 0 {
		recoveryTick = 60 * time.Second
	}
	recoveryTicker := time.NewTicker(recoveryTick)
	defer recoveryTicker.Stop()

	for {
		select {
		case <-g.stopCh:
			return
		case <-ctx.Done():
			return
		case <-rebroadcastTicker.C:
			g.rebroadcastStale(ctx)
		case <-recoveryTicker.C:
			g.tryRecovery(ctx)
		}
	}
}

func (g *Gossip) runBroadcastRetries(ctx context.Context) {
	ticker := time.NewTicker(gossipRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.stopCh:
			return
		case <-ticker.C:
			g.retryBroadcasts(ctx)
		}
	}
}

func (g *Gossip) rebroadcastStale(ctx context.Context) {
	g.mu.Lock()
	now := time.Now()
	var stale []nonceRecord
	var staleNonces []uint64
	for nonce, rec := range g.seen {
		if rec.rebroadcast {
			continue
		}
		if now.Sub(rec.seenAt) > g.StaleTTL {
			stale = append(stale, *rec)
			staleNonces = append(staleNonces, nonce)
			rec.rebroadcast = true
		}
	}
	peers := g.pickPeers()
	g.mu.Unlock()

	for i, rec := range stale {
		logging.Debug("re-gossip stale nonce", "subsystem", "gossip", "nonce", staleNonces[i])
		g.sendNonceToPeers(ctx, peers, staleNonces[i], rec.stateHash, rec.stateSig, rec.slotID)
	}
}

// maxRecoverySpan is how far one recovery attempt chases an announced nonce
// past the last applied nonce. maxRecoveryPagesPerTick is how many windows
// one tick fetches before returning.
const (
	maxRecoverySpan         = 4096
	maxRecoveryPagesPerTick = 8
)

// recoveryTarget is the inclusive end of a new attempt. highestSeen can sit
// past the span when lastApplied moved back, so the attempt stops at the span.
func recoveryTarget(lastApplied, highestSeen uint64) uint64 {
	if highestSeen <= lastApplied {
		return lastApplied
	}
	return min(highestSeen, acceptWindow(lastApplied))
}

func (g *Gossip) tryRecovery(ctx context.Context) {
	g.mu.Lock()
	fetcher := g.diffFetcher
	updater := g.stateUpdater
	if fetcher == nil || updater == nil {
		g.mu.Unlock()
		return
	}
	lastReq := g.lastAfterReq
	recoveryDelay := g.RecoveryDelay
	highestSeen := g.highestSeen
	lastApplied := g.lastAfterReqNonce
	from := g.recoveryFrom
	limit := g.recoveryLimit
	if from <= lastApplied {
		from = lastApplied + 1
	}
	newAttempt := limit == 0 || limit < from
	if newAttempt {
		if !lastReq.IsZero() && time.Since(lastReq) < recoveryDelay {
			g.mu.Unlock()
			return
		}
		limit = recoveryTarget(lastApplied, highestSeen)
	}
	if limit > highestSeen {
		limit = highestSeen
	}
	if from > limit {
		g.recoveryLimit = 0
		g.mu.Unlock()
		return
	}
	g.recoveryLimit = limit
	g.recoveryFrom = from
	g.mu.Unlock()

	logging.Debug("gossip recovery triggered",
		"subsystem", "gossip",
		"highest_seen", highestSeen,
		"last_after_req_nonce", lastApplied,
		"from", from,
		"limit", limit,
	)

	// One nonce window per fetch, and at most maxRecoveryPagesPerTick windows
	// per tick. The resume nonce is saved, so the next tick continues. An
	// empty window advances the resume nonce. A failed page keeps the resume
	// nonce on the first nonce that was not applied.
	//
	// The attempt ends at limit, which is at most lastApplied+maxRecoverySpan
	// when the attempt started. Reaching it sets lastAfterReq, and the same
	// gap is retried only after RecoveryDelay. Applied pages are published
	// before the next page is fetched.
	var applyErr error
	apply := func(diffs []types.Diff) error {
		sigs, err := updater.ApplyRecoveredDiffs(ctx, diffs)
		g.publishRecovered(ctx, sigs)
		if err != nil {
			applyErr = err
			return err
		}
		return nil
	}
	for pages := 0; pages < maxRecoveryPagesPerTick && from <= limit; pages++ {
		pageTo := limit
		if limit-from >= uint64(storage.DiffPageMaxNonces) {
			pageTo = from + uint64(storage.DiffPageMaxNonces) - 1
		}
		applied := false
		err := fetcher.GetDiffPages(ctx, from, pageTo, func(diffs []types.Diff) error {
			applied = true
			return apply(diffs)
		})
		if err != nil {
			g.mu.Lock()
			resume := g.lastAfterReqNonce + 1
			if resume < from {
				resume = from
			}
			g.recoveryFrom = resume
			g.mu.Unlock()
			if applyErr != nil {
				logging.Debug("recovery apply diffs failed", "subsystem", "gossip", "error", err)
			} else {
				logging.Debug("recovery fetch diffs failed", "subsystem", "gossip", "error", err)
			}
			return
		}
		if applied {
			g.mu.Lock()
			from = g.lastAfterReqNonce + 1
			g.mu.Unlock()
			if from <= pageTo {
				from = pageTo + 1
			}
		} else {
			from = pageTo + 1
		}
		g.mu.Lock()
		g.recoveryFrom = from
		g.mu.Unlock()
	}
	if from > limit {
		g.mu.Lock()
		g.lastAfterReq = time.Now()
		g.recoveryFrom = 0
		g.recoveryLimit = 0
		g.mu.Unlock()
	}
}

// publishRecovered records recovered signatures, advances lastAfterReqNonce
// to the highest recovered nonce, and rebroadcasts them. Already-applied
// pages are published before the next page is fetched.
func (g *Gossip) publishRecovered(ctx context.Context, sigs []GossipSig) {
	if len(sigs) == 0 {
		return
	}
	var maxRecovered uint64
	for _, sig := range sigs {
		if sig.Nonce > maxRecovered {
			maxRecovered = sig.Nonce
		}
	}

	g.mu.Lock()
	for _, sig := range sigs {
		if _, ok := g.seen[sig.Nonce]; !ok {
			g.seen[sig.Nonce] = &nonceRecord{
				stateHash: sig.StateHash,
				stateSig:  sig.Sig,
				slotID:    sig.SlotID,
				seenAt:    time.Now(),
			}
		}
		if sig.Nonce > g.highestSeen {
			g.highestSeen = sig.Nonce
		}
	}
	if maxRecovered > g.lastAfterReqNonce {
		g.lastAfterReqNonce = maxRecovered
	}
	peers := g.pickPeers()
	g.mu.Unlock()

	for _, sig := range sigs {
		g.sendNonceToPeers(ctx, peers, sig.Nonce, sig.StateHash, sig.Sig, sig.SlotID)
	}
}

// checkStateConflict is called when two different state hashes are observed
// for the same nonce. This means a host computed a divergent state.
// TODO: submit slashing evidence to chain, alert operator, or trigger session abort.
func (g *Gossip) checkStateConflict(nonce uint64, hashA, hashB []byte, slotA, slotB uint32) {
	logging.Debug("state conflict detected",
		"subsystem", "gossip",
		"nonce", nonce,
		"hash_a", fmt.Sprintf("%x", hashA),
		"hash_b", fmt.Sprintf("%x", hashB),
		"slot_a", slotA,
		"slot_b", slotB,
	)
}

func (g *Gossip) pickPeers() []PeerClient {
	if len(g.peers) <= g.K {
		result := make([]PeerClient, len(g.peers))
		copy(result, g.peers)
		return result
	}
	indices := rand.Perm(len(g.peers))[:g.K]
	result := make([]PeerClient, len(indices))
	for i, idx := range indices {
		result[i] = g.peers[idx]
	}
	return result
}

// sendParallel sends to all peers in parallel with a per-peer timeout.
func sendParallel(ctx context.Context, peers []PeerClient, fn func(context.Context, PeerClient) error) {
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Add(1)
		go func(peer PeerClient) {
			defer wg.Done()
			sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := fn(sendCtx, peer); err != nil {
				logging.Debug("gossip send failed", "subsystem", "gossip", "error", err)
			}
		}(p)
	}
	wg.Wait()
}

func (g *Gossip) sendNonceToPeers(ctx context.Context, peers []PeerClient, nonce uint64, stateHash, stateSig []byte, slotID uint32) {
	sendParallel(ctx, peers, func(ctx context.Context, peer PeerClient) error {
		return peer.GossipNonce(ctx, nonce, stateHash, stateSig, slotID)
	})
}
