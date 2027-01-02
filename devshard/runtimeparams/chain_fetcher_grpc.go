package runtimeparams

import (
	"context"

	"common/chain"
	commrc "common/runtimeconfig"
	"devshard/runtimeconfig"
)

type GRPCChainFetcher struct {
	inner *commrc.ChainFetcher
}

func NewGRPCChainFetcher(client *chain.Client) *GRPCChainFetcher {
	return &GRPCChainFetcher{inner: commrc.NewChainFetcher(client)}
}

func (f *GRPCChainFetcher) FetchSnapshot(ctx context.Context) (runtimeconfig.Snapshot, error) {
	return f.inner.FetchSnapshot(ctx)
}

var _ runtimeconfig.ChainParamsFetcher = (*GRPCChainFetcher)(nil)
