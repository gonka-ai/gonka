package app

import (
	"context"
	"sync/atomic"

	"devshard/cmd/gateway/api"
	"devshard/cmd/gateway/nonces"
	"devshard/cmd/gateway/registry"
	"devshard/types"
)

type cachedReplies interface {
	InvalidateCachedReply(escrowID string, nonce uint64)
}

// The cache belongs to the API server, which is built after the session factory.
type replyInvalidationNotice struct{ server atomic.Pointer[api.Server] }

func (n *replyInvalidationNotice) InvalidateCachedReply(escrowID string, nonce uint64) {
	if server := n.server.Load(); server != nil {
		server.InvalidateCachedReply(escrowID, nonce)
	}
}

func watchUsageChallengeReplies(serving registry.SessionFactory, replies cachedReplies) registry.SessionFactory {
	return func(ctx context.Context, escrowID string) (registry.EscrowSession, error) {
		opened, err := serving(ctx, escrowID)
		if err != nil {
			return nil, err
		}
		if session := opened.UserSession(); session != nil {
			session.SetUsageChallengeInvalidatedHandler(replies.InvalidateCachedReply)
		}
		return opened, nil
	}
}

type verdictWatchingDiffs struct {
	diffs   nonces.DiffJournal
	replies cachedReplies
}

func (g *gateway) diffJournal() nonces.DiffJournal {
	return verdictWatchingDiffs{diffs: g.events, replies: g.replies}
}

func (watching verdictWatchingDiffs) DiffComposed(escrowID string, diff *types.Diff) {
	watching.diffs.DiffComposed(escrowID, diff)
	for _, transaction := range diff.Txs {
		if validation := transaction.GetValidation(); validation != nil && !validation.Valid {
			watching.replies.InvalidateCachedReply(escrowID, validation.InferenceId)
		}
	}
}
