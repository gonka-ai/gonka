package app

import (
	"time"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/env"
	"devshard/cmd/gateway/shadow"
)

type probeBounds struct {
	configuration *config.Holder
	snapshots     phaseSnapshots
}

func (b probeBounds) Of(model string) shadow.ModelBounds {
	limits := b.configuration.Load().For(model).Limits
	return shadow.ModelBounds{
		OutputCap:     uint64(max(limits.MaxTokensCap, 0)),
		ContextLength: limits.ContextLength(b.snapshots.Snapshot().Models[model].MaxModelLen),
	}
}

func shadowVoteCap(configuration *config.Holder) func(model string) int64 {
	return func(model string) int64 {
		return configuration.Load().For(model).Scheduler.MaxOwedShadowVotes
	}
}

func probeHardTimeout(configuration *config.Holder, e2e env.E2E) func() time.Duration {
	return func() time.Duration {
		return engine.PolicyFor(configuration.Load().Engine, engine.E2EOverrides{HardTimeout: e2e.StreamingHardTimeout}).HardTimeoutOrDefault()
	}
}
