package registry

import (
	"context"

	"devshard/types"
)

// SweepBeforeFinalize posts the execution votes left due on an escrow about to finalize, after any vote holding it ends. A non-resident escrow is rehydrated with a serving session. With no schedule there is nothing to post.
func (r *Registry) SweepBeforeFinalize(ctx context.Context, escrowID string, budget int) (due, applied, failed int, err error) {
	err = r.withServingSession(ctx, escrowID, func(session EscrowSession) error {
		handle, ok := session.(sessionHandle)
		if !ok {
			return nil
		}
		if lockErr := handle.finalizing.LockContext(ctx); lockErr != nil {
			return lockErr
		}
		defer handle.finalizing.Unlock()
		if r.schedule == nil || handle.Phase() != types.PhaseActive {
			return nil
		}
		due, applied, failed = r.schedule.Flush(ctx, escrowID, budget)
		return ctx.Err()
	})
	return due, applied, failed, err
}
