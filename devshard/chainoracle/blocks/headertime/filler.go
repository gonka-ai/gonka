package headertime

import (
	"context"
	"fmt"
	"time"

	"common/chainoracle/blocks"
)

type Filler interface {
	Fill(ctx context.Context, height int64) (Fill, error)
}

type BatchFiller interface {
	FillBatch(ctx context.Context, from, to int64) ([]Fill, error)
}

type Fill struct {
	Header   *blocks.Header
	Origin   Origin
	Verified bool
}

type HistoryOracle interface {
	HeaderAt(ctx context.Context, height int64) (*blocks.Header, error)
}

type WaitingOracle interface {
	HeaderAtWait(ctx context.Context, height int64, wait time.Duration) (*blocks.Header, error)
}

type oracleFiller struct {
	oracle   blocks.BlockOracle
	origin   Origin
	verified bool
}

type dapiOrigin interface {
	FromDAPI(height int64) bool
}

func OracleFiller(oracle blocks.BlockOracle, origin Origin, verified bool) Filler {
	return oracleFiller{oracle: oracle, origin: origin, verified: verified}
}

func (f oracleFiller) Fill(ctx context.Context, height int64) (Fill, error) {
	h, err := f.fetch(ctx, height)
	if err != nil {
		return Fill{}, err
	}
	return Fill{Header: h, Origin: f.originOf(h), Verified: f.verified}, nil
}

func (f oracleFiller) FillBatch(ctx context.Context, from, to int64) ([]Fill, error) {
	if from <= 0 || to < from {
		return nil, nil
	}
	// See devshard/docs/header-time-map.md#the-fillers-deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultBatchTimeout)
	defer cancel()
	var out []Fill
	for h := from; h <= to; h++ {
		if err := ctx.Err(); err != nil {
			if len(out) == 0 {
				return nil, err
			}
			return out, err
		}
		got, err := f.fetch(ctx, h)
		if err != nil || got == nil {
			continue
		}
		out = append(out, Fill{Header: got, Origin: f.originOf(got), Verified: f.verified})
	}
	if err := ctx.Err(); err != nil && len(out) == 0 {
		return nil, err
	}
	return out, nil
}

func (f oracleFiller) originOf(h *blocks.Header) Origin {
	if h != nil {
		if d, ok := f.oracle.(dapiOrigin); ok && d.FromDAPI(h.Height) {
			return OriginDAPI
		}
	}
	return f.origin
}

func (f oracleFiller) fetch(ctx context.Context, height int64) (*blocks.Header, error) {
	if f.oracle == nil {
		return nil, fmt.Errorf("no block oracle")
	}
	wait := time.Duration(0)
	if dl, ok := ctx.Deadline(); ok {
		wait = time.Until(dl) - time.Second
	}
	if w, ok := f.oracle.(WaitingOracle); ok && wait > 0 {
		return w.HeaderAtWait(ctx, height, wait)
	}
	if w, ok := f.oracle.(blocks.HeaderWaiter); ok && wait > 0 {
		return w.AtWait(ctx, height, wait)
	}
	if hist, ok := f.oracle.(HistoryOracle); ok {
		return hist.HeaderAt(ctx, height)
	}
	return f.oracle.At(ctx, height)
}
