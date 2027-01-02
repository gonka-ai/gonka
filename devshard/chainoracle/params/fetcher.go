package params

import (
	"context"

	"common/chain"
	commrc "common/runtimeconfig"
)

type SnapshotFetcher interface {
	FetchSnapshot(ctx context.Context) (commrc.Snapshot, error)
}

type StaticFetcher struct {
	Snap commrc.Snapshot
}

func (f StaticFetcher) FetchSnapshot(context.Context) (commrc.Snapshot, error) {
	return f.Snap, nil
}

type ChainClientFetcher struct {
	inner *commrc.ChainFetcher
}

func NewChainClientFetcher(client *chain.Client) SnapshotFetcher {
	return ChainClientFetcher{inner: commrc.NewChainFetcher(client)}
}

func (f ChainClientFetcher) FetchSnapshot(ctx context.Context) (commrc.Snapshot, error) {
	return f.inner.FetchSnapshot(ctx)
}
