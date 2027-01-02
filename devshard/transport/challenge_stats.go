package transport

import (
	"context"

	"devshard/memwatch"
	"devshard/observability"
	"devshard/types"
)

type predecodedKey struct{}

func WithPredecodedDiffs(ctx context.Context, diffs []types.Diff) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, predecodedKey{}, diffs)
}

func PredecodedDiffs(ctx context.Context) []types.Diff {
	if ctx == nil {
		return nil
	}
	diffs, _ := ctx.Value(predecodedKey{}).([]types.Diff)
	return diffs
}

func recordRefusalBody(always bool, ctx context.Context, build func() ([]byte, error)) ([]byte, error) {
	raw, err := build()
	if err != nil {
		return nil, err
	}
	recordRefusalSize(always, ctx, len(raw))
	return raw, nil
}

func recordRefusalSize(always bool, ctx context.Context, n int) {
	if !always && !memwatch.ChallengeStatsOn(ctx) {
		return
	}
	observability.ObserveRefusalChallengeBytes(n)
	memwatch.RecordChallengeRequest(n)
}
