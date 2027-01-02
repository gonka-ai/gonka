package gossip

import (
	"context"

	"devshard/types"
)

type PeerClient interface {
	GossipNonce(ctx context.Context, nonce uint64, stateHash, stateSig []byte, slotID uint32) error
	GossipTxs(ctx context.Context, txs []*types.DevshardTx) error
}

type GossipSig = types.GossipSig

type DiffFetcher interface {
	GetDiffPages(ctx context.Context, fromNonce, toNonce uint64, fn func([]types.Diff) error) error
}

type StateUpdater interface {
	ApplyRecoveredDiffs(ctx context.Context, diffs []types.Diff) ([]GossipSig, error)
}

type SigAccumulator interface {
	AccumulateGossipSig(nonce uint64, stateHash, sig []byte, senderSlot uint32) error
}

type MempoolSink interface {
	AddTx(tx *types.DevshardTx)
}
