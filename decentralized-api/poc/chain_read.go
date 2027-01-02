package poc

import (
	"context"
	"time"

	"common/logging"

	"github.com/productscience/inference/x/inference/types"
)

const chainReadTimeout = 30 * time.Second

// readBeforeValidation repeats a chain read until it succeeds or the validation window of the stage is over: a stage started without the read casts no votes at all.
func readBeforeValidation[T any](
	v *OffChainValidator,
	pocStageStartBlockHeight int64,
	readName string,
	read func(ctx context.Context) (T, error),
) (T, error) {
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), chainReadTimeout)
		value, err := read(ctx)
		cancel()
		if err == nil || shouldStopValidationForStage(v.phaseTracker.GetCurrentEpochState(), pocStageStartBlockHeight) {
			return value, err
		}

		logging.Warn("OffChainValidator: chain read before validation failed, retrying", types.PoC,
			"read", readName,
			"pocStageStartBlockHeight", pocStageStartBlockHeight,
			"attempt", attempt, "error", err)
		time.Sleep(retryBackoffDelay(v.config.RetryBackoff, attempt))
	}
}
