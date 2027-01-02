package storage

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"

	"devshard/observability"
	"devshard/types"
)

// See docs/storage.md, "Writing diffs".
var ErrDiffFork = errors.New("diff fork: conflicting payload at same nonce")

func checkDiffReplayIdentity(escrowID string, want, have types.DiffRecord) error {
	if want.Nonce != have.Nonce ||
		!bytes.Equal(want.UserSig, have.UserSig) ||
		!bytes.Equal(want.PostStateRoot, have.PostStateRoot) ||
		!bytes.Equal(want.StateHash, have.StateHash) ||
		!equalWarmKeyDelta(want.WarmKeyDelta, have.WarmKeyDelta) ||
		!equalTxs(want.Txs, have.Txs) {
		observability.IncDiffForkDetected(escrowID)
		slog.Error("diff_fork_detected",
			"escrow_id", escrowID,
			"nonce", want.Nonce,
			"error", ErrDiffFork,
		)
		return fmt.Errorf("%w: escrow %s nonce %d", ErrDiffFork, escrowID, want.Nonce)
	}
	return nil
}

func checkDiffReplayIdentityRaw(
	escrowID string,
	nonce uint64,
	wantTxsProto, wantUserSig, wantPost, wantHash []byte,
	wantWarmJSON *string,
	haveTxsProto, haveUserSig, havePost, haveHash []byte,
	haveWarmJSON *string,
) error {
	warmEqual := (wantWarmJSON == nil && haveWarmJSON == nil) ||
		(wantWarmJSON != nil && haveWarmJSON != nil && *wantWarmJSON == *haveWarmJSON)
	if !bytes.Equal(wantTxsProto, haveTxsProto) ||
		!bytes.Equal(wantUserSig, haveUserSig) ||
		!bytes.Equal(wantPost, havePost) ||
		!bytes.Equal(wantHash, haveHash) ||
		!warmEqual {
		observability.IncDiffForkDetected(escrowID)
		slog.Error("diff_fork_detected",
			"escrow_id", escrowID,
			"nonce", nonce,
			"error", ErrDiffFork,
		)
		return fmt.Errorf("%w: escrow %s nonce %d", ErrDiffFork, escrowID, nonce)
	}
	return nil
}
