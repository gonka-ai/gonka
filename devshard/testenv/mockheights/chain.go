package mockheights

import (
	"sync"
	"time"
)

var DefaultHash = []byte{0xaa}

type Block struct {
	Height int64
	Hash   []byte
	TimeMs int64
}

type Chain struct {
	mu    sync.Mutex
	hash  []byte
	tip   int64
	at    map[int64]Block
	watch []func(Block)
}

func New() *Chain {
	return &Chain{hash: append([]byte(nil), DefaultHash...), at: map[int64]Block{}}
}

func (c *Chain) SetHash(hash []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hash = append([]byte(nil), hash...)
}

func (c *Chain) Watch(fn func(Block)) {
	if fn == nil {
		return
	}
	c.mu.Lock()
	c.watch = append(c.watch, fn)
	c.mu.Unlock()
}

func (c *Chain) Progress(height int64) (Block, bool) {
	return c.ProgressAt(height, time.Now().UnixMilli())
}

func (c *Chain) ProgressAt(height int64, timeMs int64) (Block, bool) {
	if height <= 0 {
		return Block{}, false
	}
	c.mu.Lock()
	if c.tip > 0 && height < c.tip {
		c.at = map[int64]Block{}
		c.tip = 0
	}
	if b, ok := c.at[height]; ok {
		c.mu.Unlock()
		return b, false
	}
	b := Block{Height: height, Hash: append([]byte(nil), c.hash...), TimeMs: timeMs}
	c.at[height] = b
	if height > c.tip {
		c.tip = height
	}
	watch := make([]func(Block), len(c.watch))
	copy(watch, c.watch)
	c.mu.Unlock()
	for _, fn := range watch {
		fn(b)
	}
	return b, true
}

func (c *Chain) At(height int64) (Block, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.at[height]
	if !ok {
		return Block{}, false
	}
	b.Hash = append([]byte(nil), b.Hash...)
	return b, true
}
