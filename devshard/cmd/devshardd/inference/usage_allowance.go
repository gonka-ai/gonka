package inference

import (
	"context"
	"fmt"

	"devshard/types"
)

// UsageAllowanceSource reads the allowance of the model pinned to an escrow's epoch; the zero value
// is a model without one.
type UsageAllowanceSource interface {
	GetUsageAllowance(ctx context.Context, epochID uint64, modelID string) (types.UsageAllowance, error)
}

// SetUsageAllowanceSource configures the validator before it starts checking usage.
func (v *Validator) SetUsageAllowanceSource(source UsageAllowanceSource) {
	v.usageAllowanceSource = source
}

// usageAllowance reads an epoch's allowance once: the chain's record of an epoch does not change.
// A failed read is not kept.
func (v *Validator) usageAllowance(ctx context.Context, epochID uint64, model string) (types.UsageAllowance, error) {
	if v.usageAllowanceSource == nil {
		allowance, _ := types.UsageAllowanceFor(model)
		return allowance, nil
	}
	key := thresholdCacheKey{epochID: epochID, model: model}
	if cached, ok := v.usageAllowances.Load(key); ok {
		return cached.(types.UsageAllowance), nil
	}
	if err := ctx.Err(); err != nil {
		return types.UsageAllowance{}, err
	}
	read := v.usageAllowanceReads.DoChan(fmt.Sprintf("%d/%s", epochID, model), func() (any, error) {
		if cached, ok := v.usageAllowances.Load(key); ok {
			return cached, nil
		}
		// The source bounds the shared read independently of any one waiter's deadline.
		allowance, err := v.usageAllowanceSource.GetUsageAllowance(context.WithoutCancel(ctx), epochID, model)
		if err != nil {
			return nil, err
		}
		v.usageAllowances.Store(key, allowance)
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
