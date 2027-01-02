package mockdapi

import (
	"context"
	"sync"
	"time"

	"common/chainoracle/blocks"
	"common/nodemanager/gen"
	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/devshardd/events"
	"devshard/testenv/mockheights"
)

type HeightFeed struct {
	mu       sync.Mutex
	dapiDown bool
	chain    *mockheights.Chain
	ring     *hostEventRing
	srv      *nodeManagerServer
	blocks   []func(context.Context, events.NewBlockEvent)
}

func NewHeightFeed() *HeightFeed {
	chain := mockheights.New()
	ring := newHostEventRing()
	f := &HeightFeed{
		chain: chain,
		ring:  ring,
		srv:   newNodeManagerServer(nil, ring, nil, false),
	}
	chain.Watch(f.onProgress)
	return f
}

func (f *HeightFeed) Chain() *mockheights.Chain { return f.chain }

func (f *HeightFeed) Progress(height int64) (mockheights.Block, bool) {
	return f.chain.Progress(height)
}

func (f *HeightFeed) ProgressAt(height int64, timeMs int64) (mockheights.Block, bool) {
	return f.chain.ProgressAt(height, timeMs)
}

func (f *HeightFeed) Server() gen.NodeManagerServer { return f.srv }

func (f *HeightFeed) StopClient() {
	f.mu.Lock()
	f.dapiDown = true
	f.mu.Unlock()
	f.ring.SetStalled(true)
}

func (f *HeightFeed) StartClient() {
	f.mu.Lock()
	f.dapiDown = false
	f.mu.Unlock()
	f.ring.SetStalled(false)
}

func (f *HeightFeed) ServeChain(src *headertime.Source) {
	if src == nil {
		return
	}
	f.mu.Lock()
	f.blocks = append(f.blocks, func(_ context.Context, e events.NewBlockEvent) {
		src.Observe(blocks.HashOnlyHeader(e.BlockHeight, e.Time, e.ChainID, e.BlockHash), headertime.OriginChain, false)
	})
	f.mu.Unlock()
}

func (f *HeightFeed) onProgress(b mockheights.Block) {
	ev := events.NewBlockEvent{
		BlockHeight: b.Height,
		BlockHash:   append([]byte(nil), b.Hash...),
		Time:        time.UnixMilli(b.TimeMs).UTC(),
		ChainID:     "mockchain",
	}
	f.mu.Lock()
	down := f.dapiDown
	handlers := make([]func(context.Context, events.NewBlockEvent), len(f.blocks))
	copy(handlers, f.blocks)
	f.mu.Unlock()
	if down {
		for _, h := range handlers {
			h(context.Background(), ev)
		}
		return
	}
	f.ring.AppendBlock(&gen.BlockPayload{
		Height:           b.Height,
		Hash:             append([]byte(nil), b.Hash...),
		HeaderTimeUnixMs: b.TimeMs,
		Header:           append([]byte(nil), b.Hash...),
	})
}
