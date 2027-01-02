package events

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	gogoproto "github.com/cosmos/gogoproto/proto"

	"common/chainoracle/blocks/observer"
	"devshard/hostevents"
)

const (
	defaultReconnectDelay = 5 * time.Second
	subscriberID          = "devshardd"
	subscriptionBuffer    = 100
	newBlockQuery         = "tm.event='NewBlock'"
)

// See devshard/docs/devshardd.md#chain-events.
type subscription struct {
	query    string
	parse    func(ctypes.ResultEvent) (any, bool)
	handlers []func(ctx context.Context, parsed any)
}

func Subscribe[T any](l *Listener, query string, parse func(ctypes.ResultEvent) (T, bool), handle func(context.Context, T)) {
	handler := func(ctx context.Context, parsed any) {
		handle(ctx, parsed.(T))
	}
	for i := range l.subs {
		if l.subs[i].query == query {
			l.subs[i].handlers = append(l.subs[i].handlers, handler)
			return
		}
	}
	l.subs = append(l.subs, subscription{
		query: query,
		parse: func(result ctypes.ResultEvent) (any, bool) {
			v, ok := parse(result)
			if !ok {
				return nil, false
			}
			return v, true
		},
		handlers: []func(context.Context, any){handler},
	})
}

func (s subscription) dispatch(ctx context.Context, result ctypes.ResultEvent) {
	if s.parse == nil {
		return
	}
	parsed, ok := s.parse(result)
	if !ok {
		return
	}
	for _, h := range s.handlers {
		h(ctx, parsed)
	}
}

type Listener struct {
	rpcURL         string
	subs           []subscription
	reconnectDelay time.Duration
	readyMu        sync.RWMutex
	ready          func(bool)
}

func NewListener(rpcURL string) *Listener {
	return &Listener{
		rpcURL:         rpcURL,
		reconnectDelay: defaultReconnectDelay,
	}
}

func (l *Listener) OnDevshardEscrowCreated(h DevshardEscrowCreatedHandler) {
	Subscribe(l, DevshardEscrowCreatedEvent{}.query(), parseTxEvent[DevshardEscrowCreatedEvent], h)
}

func (l *Listener) OnDevshardEscrowSettled(h DevshardEscrowSettledHandler) {
	Subscribe(l, DevshardEscrowSettledEvent{}.query(), parseTxEvent[DevshardEscrowSettledEvent], h)
}

func (l *Listener) OnNewBlock(h NewBlockHandler) {
	Subscribe(l, newBlockQuery, parseNewBlockEvent, h)
}

func (l *Listener) OnWarmKeyTx(h func(context.Context, ctypes.ResultEvent)) {
	if l == nil || h == nil {
		return
	}
	pass := func(result ctypes.ResultEvent) (ctypes.ResultEvent, bool) {
		return result, true
	}
	for _, q := range hostevents.WarmKeyQueries() {
		Subscribe(l, q, pass, h)
	}
}

// See devshard/docs/devshardd.md#chain-events.
func (l *Listener) ListenWarmKeys(p *hostevents.Poller) {
	if l == nil || p == nil {
		return
	}
	l.OnWarmKeyTx(func(_ context.Context, result ctypes.ResultEvent) {
		p.OfferCometWarm(hostevents.WarmKeysFromResult(result))
	})
	l.OnNewBlock(func(_ context.Context, e NewBlockEvent) {
		p.NoteCometHeight(e.BlockHeight)
		p.OfferCometWarm(hostevents.WarmKeysFromABCI(e.FinalizeEvents, e.BlockHeight))
	})
}

func (l *Listener) OnReady(h func(bool)) {
	l.readyMu.Lock()
	l.ready = h
	l.readyMu.Unlock()
}

func (l *Listener) setReady(ready bool) {
	l.readyMu.RLock()
	h := l.ready
	l.readyMu.RUnlock()
	if h != nil {
		h(ready)
	}
}

func (l *Listener) Start(ctx context.Context) error {
	for {
		if err := l.run(ctx); ctx.Err() != nil {
			return ctx.Err()
		} else {
			slog.Warn("chain events: disconnected, reconnecting",
				"err", err, "delay", l.reconnectDelay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(l.reconnectDelay):
		}
	}
}

func (l *Listener) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	slog.Info("chain events: connecting", "rpc", l.rpcURL, "subscriptions", len(l.subs))
	client, err := rpchttp.New(l.rpcURL, "/websocket")
	if err != nil {
		return fmt.Errorf("rpc client: %w", err)
	}
	client.SetLogger(cometSlog{})
	if err := client.Start(); err != nil {
		slog.Warn("chain events: websocket start failed", "rpc", l.rpcURL, "err", err)
		return fmt.Errorf("rpc start: %w", err)
	}
	defer client.Stop() //nolint:errcheck

	return l.serve(ctx, client)
}

type eventSubscriber interface {
	Subscribe(ctx context.Context, subscriber, query string, outCapacity ...int) (<-chan ctypes.ResultEvent, error)
}

// See devshard/docs/devshardd.md#chain-events.
func (l *Listener) subscribeOrder() []subscription {
	block := -1
	var required, warm []subscription
	for i := range l.subs {
		sub := l.subs[i]
		switch {
		case sub.query == newBlockQuery:
			block = i
		case warmKeyQuery(sub.query):
			warm = append(warm, sub)
		default:
			required = append(required, sub)
		}
	}
	out := make([]subscription, 0, len(l.subs))
	if block >= 0 {
		out = append(out, l.subs[block])
	}
	out = append(out, required...)
	out = append(out, warm...)
	return out
}

func warmKeyQuery(query string) bool {
	for _, q := range hostevents.WarmKeyQueries() {
		if q == query {
			return true
		}
	}
	return false
}

func (l *Listener) serve(ctx context.Context, client eventSubscriber) error {
	errCh := make(chan error, len(l.subs))
	queries := make([]string, 0, len(l.subs))
	for _, sub := range l.subscribeOrder() {
		ch, err := client.Subscribe(ctx, subscriberID, sub.query, subscriptionBuffer)
		if err != nil {
			if warmKeyQuery(sub.query) {
				slog.Warn("chain events: warm-key subscribe refused, continuing",
					"rpc", l.rpcURL, "query", sub.query, "err", err)
				continue
			}
			slog.Warn("chain events: subscribe failed", "rpc", l.rpcURL, "query", sub.query, "err", err)
			return fmt.Errorf("subscribe %q: %w", sub.query, err)
		}
		queries = append(queries, sub.query)
		sub := sub
		go func() {
			for {
				result, ok := <-ch
				if !ok {
					errCh <- fmt.Errorf("subscription closed: %s", sub.query)
					return
				}
				sub.dispatch(ctx, result)
			}
		}()
	}
	slog.Info("chain events: subscribed", "rpc", l.rpcURL, "queries", queries)
	l.setReady(true)
	defer l.setReady(false)

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

type txEventParser[T any] interface {
	fromEvent(height int64, ev abci.Event) T
	eventType() string
	query() string
}

func parseTxEvent[T txEventParser[T]](result ctypes.ResultEvent) (out T, ok bool) {
	data, isTx := result.Data.(cmttypes.EventDataTx)
	if !isTx {
		slog.Warn("chain events: unexpected data type", "event_type", out.eventType(), "got", fmt.Sprintf("%T", result.Data))
		return
	}
	for _, ev := range data.TxResult.Result.Events {
		if ev.Type == out.eventType() {
			return out.fromEvent(data.TxResult.Height, ev), true
		}
	}
	return
}

var marshalBlockHeader = func(h cmttypes.Header) ([]byte, error) {
	return gogoproto.Marshal(h.ToProto())
}

func parseNewBlockEvent(result ctypes.ResultEvent) (NewBlockEvent, bool) {
	data, ok := observer.AsEventDataNewBlock(result.Data)
	if !ok {
		slog.Warn("chain events: unexpected NewBlock data type",
			"query", result.Query, "got", fmt.Sprintf("%T", result.Data))
		return NewBlockEvent{}, false
	}
	hdr, ok := observer.HeaderFromNewBlock(data)
	if !ok {
		slog.Warn("chain events: NewBlock missing block payload", "query", result.Query)
		return NewBlockEvent{}, false
	}
	raw, err := marshalBlockHeader(data.Block.Header)
	if err != nil {
		slog.Warn("chain events: NewBlock header marshal failed", "query", result.Query, "err", err)
	}
	return NewBlockEvent{
		BlockHeight:    hdr.Height,
		BlockHash:      hdr.BlockHash,
		Time:           hdr.Time,
		ChainID:        hdr.ChainID,
		Header:         raw,
		FinalizeEvents: append([]abci.Event(nil), data.ResultFinalizeBlock.Events...),
	}, true
}

func attr(ev abci.Event, key string) string {
	for _, a := range ev.Attributes {
		if a.Key == key {
			return a.Value
		}
	}
	return ""
}

func parseUint64(s string) uint64 {
	var n uint64
	fmt.Sscanf(s, "%d", &n)
	return n
}
