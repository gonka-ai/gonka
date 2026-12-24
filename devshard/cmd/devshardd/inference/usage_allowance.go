package inference

import (
	"context"
	"fmt"
	"sync"

	"golang.org/x/sync/singleflight"

	"devshard/types"
)

// UsageAllowanceSource reads the model allowance at the escrow's epoch or returns zero for an unknown model.
type UsageAllowanceSource interface {
	GetUsageAllowance(ctx context.Context, epochID uint64, modelID string) (types.UsageAllowance, error)
}

type usageAllowanceResolver struct {
	source UsageAllowanceSource
	cache  sync.Map
	reads  singleflight.Group
}

// SetUsageAllowanceSource configures the validator before it starts checking usage.
func (v *Validator) SetUsageAllowanceSource(source UsageAllowanceSource) {
	v.allowances.source = source
}

func (resolver *usageAllowanceResolver) resolve(ctx context.Context, epochID uint64, model string) (types.UsageAllowance, error) {
	if resolver.source == nil {
		allowance, _ := types.UsageAllowanceFor(model)
		return allowance, nil
	}
	key := thresholdCacheKey{epochID: epochID, model: model}
	if cached, ok := resolver.cache.Load(key); ok {
		return cached.(types.UsageAllowance), nil
	}
	if err := ctx.Err(); err != nil {
		return types.UsageAllowance{}, err
	}
	read := resolver.reads.DoChan(fmt.Sprintf("%d/%s", epochID, model), func() (any, error) {
		if cached, ok := resolver.cache.Load(key); ok {
			return cached, nil
		}
		// The source bounds the shared read independently of any one waiter's deadline.
		allowance, err := resolver.source.GetUsageAllowance(context.WithoutCancel(ctx), epochID, model)
		if err != nil {
			return nil, err
		}
		resolver.cache.Store(key, allowance)
		return allowance, nil
	})
	select {
	case <-ctx.Done():
		return types.UsageAllowance{}, ctx.Err()
	case result := <-read:
		if result.Err != nil {
			return types.UsageAllowance{}, result.Err
		}
		return result.Val.(types.UsageAllowance), nil
	}
}
