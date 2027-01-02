package bridge

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"common/chain"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type WarmKeyEntry struct {
	Granter         string
	ID              uint64
	Grantee         string
	GrantedAtHeight int64
	RevokedAtHeight int64
	ExpiresAtUnix   int64
	End             string
}

func (e WarmKeyEntry) Ended() bool { return e.RevokedAtHeight != 0 || e.End != "" }

func (e WarmKeyEntry) LiveAt(now time.Time) bool {
	if e.Ended() {
		return false
	}
	return e.ExpiresAtUnix == 0 || e.ExpiresAtUnix >= now.UnixNano()
}

type WarmKeyGrantSource interface {
	LiveWarmKeys(granter string) ([]WarmKeyEntry, error)
	WarmKeyEntry(granter string, id uint64) (entry WarmKeyEntry, found bool, err error)
}

var ErrWarmKeyEntryMismatch = errors.New("warm-key log entry does not name this grantee")

var ErrWarmKeyEntryNotFound = errors.New("warm-key log entry not found")

func ConfirmWarmKeyBind(src WarmKeyGrantSource, cold, warm string, id uint64) error {
	entry, found, err := src.WarmKeyEntry(cold, id)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s/%d", ErrWarmKeyEntryNotFound, cold, id)
	}
	if entry.Grantee != warm {
		return fmt.Errorf("%w: %s/%d names %s, bind names %s", ErrWarmKeyEntryMismatch, cold, id, entry.Grantee, warm)
	}
	return nil
}

func IsWarmKeyLive(src WarmKeyGrantSource, cold, warm string, now time.Time) (bool, error) {
	live, err := src.LiveWarmKeys(cold)
	if err != nil {
		return false, err
	}
	for _, e := range live {
		if e.Grantee == warm && e.LiveAt(now) {
			return true, nil
		}
	}
	if n, ok := src.(interface{ NoteMiss(granter string) }); ok {
		n.NoteMiss(cold)
	}
	return false, nil
}

type WarmKeyLogFetcher interface {
	FetchWarmKeyLog(ctx context.Context, granter string) ([]WarmKeyEntry, error)
	FetchWarmKeyEntry(ctx context.Context, granter string, id uint64) (WarmKeyEntry, bool, error)
}

type ChainWarmKeyFetcher struct {
	client chain.InferenceClient
}

func NewChainWarmKeyFetcher(client chain.InferenceClient) *ChainWarmKeyFetcher {
	return &ChainWarmKeyFetcher{client: client}
}

func (f *ChainWarmKeyFetcher) FetchWarmKeyLog(ctx context.Context, granter string) ([]WarmKeyEntry, error) {
	if f == nil || f.client == nil {
		return nil, fmt.Errorf("warm-key log: chain client is nil")
	}
	resp, err := f.client.WarmKeyLog(ctx, &inferencetypes.QueryWarmKeyLogRequest{Granter: granter})
	if err != nil {
		return nil, ClassifyQueryError(fmt.Errorf("WarmKeyLog %s: %w", granter, err))
	}
	out := make([]WarmKeyEntry, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		if e != nil {
			out = append(out, warmKeyEntryFromQuery(e))
		}
	}
	return out, nil
}

func (f *ChainWarmKeyFetcher) FetchWarmKeyEntry(ctx context.Context, granter string, id uint64) (WarmKeyEntry, bool, error) {
	if f == nil || f.client == nil {
		return WarmKeyEntry{}, false, fmt.Errorf("warm-key log: chain client is nil")
	}
	resp, err := f.client.WarmKeyEntry(ctx, &inferencetypes.QueryWarmKeyEntryRequest{Granter: granter, Id: id})
	if status.Code(err) == codes.NotFound {
		return WarmKeyEntry{}, false, nil
	}
	if err != nil {
		return WarmKeyEntry{}, false, ClassifyQueryError(fmt.Errorf("WarmKeyEntry %s/%d: %w", granter, id, err))
	}
	if resp.GetEntry() == nil {
		return WarmKeyEntry{}, false, nil
	}
	return warmKeyEntryFromQuery(resp.GetEntry()), true, nil
}

func warmKeyEntryFromQuery(e *inferencetypes.WarmKeyLogEntry) WarmKeyEntry {
	out := WarmKeyEntry{
		Granter:         e.GetGranter(),
		ID:              e.GetId(),
		Grantee:         e.GetGrantee(),
		GrantedAtHeight: e.GetGrantedAtHeight(),
		RevokedAtHeight: e.GetRevokedAtHeight(),
		ExpiresAtUnix:   e.GetExpiresAtUnix(),
	}
	if e.GetEnd() != inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE {
		out.End = e.GetEnd().String()
	}
	return out
}

const (
	DefaultWarmKeyRefresh = 30 * time.Second
	warmKeyMissRefresh    = 5 * time.Second
	warmKeyFetchTimeout   = 10 * time.Second
	warmKeyEntryWait      = 30 * time.Second
	warmKeyEntryPoll      = 2 * time.Second
	warmKeyRetryMin       = warmKeyMissRefresh
	warmKeyRetryMax       = time.Minute
)

// See docs/signature-verification.md, "The warm-key log copy".
type WarmKeyLogCopy struct {
	fetch        WarmKeyLogFetcher
	refreshAfter time.Duration
	now          func() time.Time
	after        func(d time.Duration, f func())

	mu       sync.Mutex
	granters map[string]*granterLog
	loading  map[string]chan struct{}
	resetGen uint64
}

type granterLog struct {
	entries     map[uint64]WarmKeyEntry
	loadedAt    time.Time
	attemptedAt time.Time
	complete    bool
	retryArmed  bool
	retryDelay  time.Duration
}

func NewWarmKeyLogCopy(fetch WarmKeyLogFetcher, refreshAfter time.Duration) *WarmKeyLogCopy {
	if refreshAfter <= 0 {
		refreshAfter = DefaultWarmKeyRefresh
	}
	return &WarmKeyLogCopy{
		fetch:        fetch,
		refreshAfter: refreshAfter,
		now:          time.Now,
		after:        func(d time.Duration, f func()) { time.AfterFunc(d, f) },
		granters:     make(map[string]*granterLog),
		loading:      make(map[string]chan struct{}),
	}
}

func (c *WarmKeyLogCopy) LiveWarmKeys(granter string) ([]WarmKeyEntry, error) {
	log, err := c.loaded(granter)
	if err != nil {
		return nil, err
	}
	now := c.now()
	var out []WarmKeyEntry
	for _, e := range log {
		if e.LiveAt(now) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c *WarmKeyLogCopy) WarmKeyEntry(granter string, id uint64) (WarmKeyEntry, bool, error) {
	if e, ok := c.cached(granter, id); ok {
		return e, true, nil
	}
	if c.fetch == nil {
		return WarmKeyEntry{}, false, nil
	}
	deadline := c.now().Add(warmKeyEntryWait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), warmKeyFetchTimeout)
		e, found, err := c.fetch.FetchWarmKeyEntry(ctx, granter, id)
		cancel()
		if err != nil {
			return WarmKeyEntry{}, false, err
		}
		if found {
			c.apply(e)
			return e, true, nil
		}
		if !c.now().Before(deadline) {
			return WarmKeyEntry{}, false, nil
		}
		time.Sleep(warmKeyEntryPoll)
	}
}

func (c *WarmKeyLogCopy) Apply(e WarmKeyEntry) {
	c.apply(e)
}

func (c *WarmKeyLogCopy) NoteMiss(granter string) {
	c.mu.Lock()
	g := c.granters[granter]
	due := g != nil && g.complete && c.now().Sub(g.attemptedAt) > warmKeyMissRefresh
	if due {
		g.attemptedAt = c.now()
	}
	c.mu.Unlock()
	if due {
		go func() { _ = c.load(granter, true) }()
	}
}

func (c *WarmKeyLogCopy) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetGen++
	for _, g := range c.granters {
		g.complete = false
		g.attemptedAt = time.Time{}
	}
}

func (c *WarmKeyLogCopy) HasUnendedGrant(cold, warm string) (bool, error) {
	if c == nil {
		return false, fmt.Errorf("warm-key log: copy is nil")
	}
	entries, err := c.loaded(cold)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Grantee == warm && !e.Ended() {
			return true, nil
		}
	}
	c.NoteMiss(cold)
	return false, nil
}

// See docs/signature-verification.md, "The warm-key log copy".
func ApplyWarmKeyCheck(b MainnetBridge) func(warmAddress, validatorAddress string) (bool, error) {
	type consensusWarmKey interface {
		ConsensusWarmKey(warmAddress, validatorAddress string) (bool, error)
	}
	if c, ok := b.(consensusWarmKey); ok {
		return c.ConsensusWarmKey
	}
	return b.VerifyWarmKey
}

func (c *WarmKeyLogCopy) KnownGranters() []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.granters))
	for g := range c.granters {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

func (c *WarmKeyLogCopy) ReloadKnown() {
	if c == nil {
		return
	}
	for _, g := range c.KnownGranters() {
		_ = c.load(g, false)
	}
}

func (c *WarmKeyLogCopy) apply(e WarmKeyEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.granters[e.Granter]
	if g == nil {
		g = &granterLog{entries: make(map[uint64]WarmKeyEntry)}
		c.granters[e.Granter] = g
	}
	if have, ok := g.entries[e.ID]; ok {
		if have.Ended() && !e.Ended() {
			return
		}
		if e.Ended() {
			e = mergeWarmKeyEnd(have, e)
		}
	}
	g.entries[e.ID] = e
}

func mergeWarmKeyEnd(have, end WarmKeyEntry) WarmKeyEntry {
	if end.GrantedAtHeight == 0 {
		end.GrantedAtHeight = have.GrantedAtHeight
	}
	if end.ExpiresAtUnix == 0 {
		end.ExpiresAtUnix = have.ExpiresAtUnix
	}
	return end
}

func (c *WarmKeyLogCopy) cached(granter string, id uint64) (WarmKeyEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.granters[granter]
	if g == nil {
		return WarmKeyEntry{}, false
	}
	e, ok := g.entries[id]
	return e, ok
}

func (c *WarmKeyLogCopy) loaded(granter string) ([]WarmKeyEntry, error) {
	c.mu.Lock()
	g := c.granters[granter]
	now := c.now()
	held := g != nil && !g.loadedAt.IsZero()
	due := held && (!g.complete || now.Sub(g.loadedAt) > c.refreshAfter) && now.Sub(g.attemptedAt) > warmKeyMissRefresh
	if due {
		g.attemptedAt = now
	}
	c.mu.Unlock()

	if !held {
		if err := c.load(granter, false); err != nil {
			return nil, err
		}
	} else if due {
		go func() { _ = c.load(granter, true) }()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	g = c.granters[granter]
	if g == nil {
		return nil, nil
	}
	out := make([]WarmKeyEntry, 0, len(g.entries))
	for _, e := range g.entries {
		out = append(out, e)
	}
	return out, nil
}

func (c *WarmKeyLogCopy) load(granter string, background bool) error {
	if c.fetch == nil {
		c.mu.Lock()
		if c.granters[granter] == nil {
			c.granters[granter] = &granterLog{entries: make(map[uint64]WarmKeyEntry)}
		}
		c.granters[granter].complete = true
		c.granters[granter].loadedAt = c.now()
		c.mu.Unlock()
		return nil
	}
	c.mu.Lock()
	startedGen := c.resetGen
	if wait, ok := c.loading[granter]; ok {
		c.mu.Unlock()
		<-wait
		if background {
			return nil
		}
		c.mu.Lock()
		g := c.granters[granter]
		complete := g != nil && g.complete
		c.mu.Unlock()
		if !complete {
			return fmt.Errorf("%w: warm-key log of %s", ErrChainUnavailable, granter)
		}
		return nil
	}
	done := make(chan struct{})
	c.loading[granter] = done
	if !background {
		g := c.granters[granter]
		if g == nil {
			g = &granterLog{entries: make(map[uint64]WarmKeyEntry)}
			c.granters[granter] = g
		}
		g.attemptedAt = c.now()
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.loading, granter)
		c.mu.Unlock()
		close(done)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), warmKeyFetchTimeout)
	entries, err := c.fetch.FetchWarmKeyLog(ctx, granter)
	cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.retryLocked(granter)
		return err
	}
	if c.resetGen != startedGen {
		c.retryLocked(granter)
		return errWarmKeyLogReset
	}
	g := c.granters[granter]
	if g == nil {
		g = &granterLog{entries: make(map[uint64]WarmKeyEntry)}
		c.granters[granter] = g
	}
	for _, e := range entries {
		if have, ok := g.entries[e.ID]; ok && have.Ended() && !e.Ended() {
			continue
		}
		g.entries[e.ID] = e
	}
	g.complete = true
	g.loadedAt = c.now()
	g.retryDelay = 0
	return nil
}

func (c *WarmKeyLogCopy) retryLocked(granter string) {
	g := c.granters[granter]
	if g == nil || g.retryArmed || c.after == nil {
		return
	}
	g.retryDelay = nextWarmKeyRetry(g.retryDelay)
	g.retryArmed = true
	c.after(g.retryDelay, func() {
		c.mu.Lock()
		g.retryArmed = false
		fresh := g.complete && c.now().Sub(g.loadedAt) <= c.refreshAfter
		if !fresh {
			g.attemptedAt = c.now()
		}
		c.mu.Unlock()
		if !fresh {
			_ = c.load(granter, true)
		}
	})
}

func nextWarmKeyRetry(cur time.Duration) time.Duration {
	if cur <= 0 {
		return warmKeyRetryMin
	}
	if next := 2 * cur; next < warmKeyRetryMax {
		return next
	}
	return warmKeyRetryMax
}

var errWarmKeyLogReset = errors.New("warm-key log reset during load")

var sharedWarmKeyCopies sync.Map

func WarmKeyCopyFor(client *chain.Client) *WarmKeyLogCopy {
	return sharedWarmKeyCopy(client)
}

func sharedWarmKeyCopy(client *chain.Client) *WarmKeyLogCopy {
	if client == nil {
		return NewWarmKeyLogCopy(nil, 0)
	}
	if v, ok := sharedWarmKeyCopies.Load(client); ok {
		return v.(*WarmKeyLogCopy)
	}
	cp := NewWarmKeyLogCopy(NewChainWarmKeyFetcher(client.InferenceQueryClient()), 0)
	v, _ := sharedWarmKeyCopies.LoadOrStore(client, cp)
	return v.(*WarmKeyLogCopy)
}
