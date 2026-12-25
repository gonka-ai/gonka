package state

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"common/chainoracle/blocks/lightproof"
	"devshard/types"
)

// ValidateDiffsForAdmission checks first-seen work before the host may persist
// any of it. The historical trial collects grant IDs. Only after rolling back
// that trial and releasing sm.mu do we authenticate the live tip and grants.
func (sm *StateMachine) ValidateDiffsForAdmission(ctx context.Context, diffs []types.Diff) ([]*ValidatedDiff, error) {
	if !types.RequiresMainnetHeightProof(sm.ProtocolVersion()) {
		return sm.ValidateDiffs(diffs)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, mainnetCheckpointRPCTimeout)
	defer cancel()
	// A correction can affect an earlier diff even if it never uses that
	// grant again. Discard all trial journals and check the batch once more.
	for range 2 {
		var admission warmAdmission
		out, trialErr := sm.validateDiffs(diffs, &admission)
		n, liveErr := admission.validate(ctx, len(out))
		if admission.changed() {
			continue
		}
		if liveErr != nil {
			return out[:n], liveErr
		}
		return out, trialErr
	}
	return nil, fmt.Errorf("%w: warm-key history changed during admission", types.ErrHeaderPending)
}

type warmAdmission struct {
	source   MainnetHeightSource
	check    WarmKeyHeightChecker
	revision func(string) uint64

	current   []warmGrantKey
	uses      []warmAdmissionDiff
	revisions map[string]uint64
}

type warmAdmissionDiff struct {
	index      int
	checkpoint lightproof.Checkpoint
	keys       []warmGrantKey
}

func (sm *StateMachine) requireWarmAdmissionLocked(key warmGrantKey) {
	if a := sm.warmAdmission; a != nil {
		a.current = append(a.current, key)
	}
}

// Include only successful historical trials. A failure in a later diff must
// not cause its keys to be checked as part of the accepted prefix.
func (a *warmAdmission) finishDiff(index int, cp lightproof.Checkpoint) {
	if len(a.current) == 0 {
		return
	}
	if a.revisions == nil {
		a.revisions = make(map[string]uint64)
	}
	for _, key := range a.current {
		if _, seen := a.revisions[key.cold]; !seen {
			a.revisions[key.cold] = grantRevision(a.revision, key.cold)
		}
	}
	a.uses = append(a.uses, warmAdmissionDiff{index, cloneCheckpoint(cp), a.current})
	a.current = nil
}

// The decision cache and detached journals share this revision snapshot.
// Check even on error: the failing read may have corrected an earlier grant.
func (a *warmAdmission) changed() bool {
	for cold, before := range a.revisions {
		if before != grantRevision(a.revision, cold) {
			return true
		}
	}
	return false
}

func (a *warmAdmission) validate(ctx context.Context, count int) (int, error) {
	if len(a.uses) == 0 {
		return count, nil
	}
	first := a.uses[0]
	if a.source == nil || a.check == nil {
		return first.index, fmt.Errorf("%w: missing warm-key admission source", types.ErrHeaderPending)
	}
	tip, until, err := readMainnetTip(ctx, a.source)
	if err != nil {
		return first.index, err
	}
	if tip.Height < first.checkpoint.Height {
		return first.index, fmt.Errorf("%w: mainnet tip behind warm-key diff", types.ErrHeaderPending)
	}
	_, cp, err := lightproof.Build(ctx, first.checkpoint, tip.Height, a.source)
	if err != nil {
		return first.index, fmt.Errorf("%w: live warm-key proof: %v", types.ErrHeaderPending, err)
	}
	if !bytes.Equal(cp.Hash, tip.BlockHash) {
		return first.index, fmt.Errorf("%w: live warm-key admission tip hash", types.ErrHeaderMismatch)
	}
	if err := a.fresh(ctx, cp, until); err != nil {
		return first.index, err
	}
	n, err := a.checkGrants(ctx, cp, count)
	// A grant query can outlive the tip observation or a new block can
	// arrive while we wait. Never persist a warm prefix on a stale sample.
	if freshErr := a.fresh(ctx, cp, until); freshErr != nil {
		return first.index, freshErr
	}
	return n, err
}

func (a *warmAdmission) fresh(ctx context.Context, cp lightproof.Checkpoint, until time.Time) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: warm-key admission: %w", types.ErrHeaderPending, err)
	}
	now := time.Now()
	if !until.IsZero() && !now.Before(until) {
		return fmt.Errorf("%w: live mainnet tip expired", types.ErrHeaderPending)
	}
	if err := checkCheckpointAge(cp, now); err != nil {
		return err
	}
	if known, ok := a.source.(interface{ RecentProofTipHeight() int64 }); ok {
		return checkCheckpointTipLag(cp, known.RecentProofTipHeight())
	}
	return nil
}

func (a *warmAdmission) checkGrants(ctx context.Context, cp lightproof.Checkpoint, count int) (int, error) {
	decisions := make(map[warmGrantKey]bool)
	for _, use := range a.uses {
		if use.checkpoint.Height > cp.Height {
			return use.index, fmt.Errorf("%w: diff exceeds warm-key admission tip", types.ErrHeaderPending)
		}
		for _, key := range use.keys {
			if decisions[key] {
				continue
			}
			if err := ctx.Err(); err != nil {
				return use.index, fmt.Errorf("%w: warm-key admission: %w", types.ErrHeaderPending, err)
			}
			if err := checkGrant(key, cp, a.check, decisions); err != nil {
				return use.index, err
			}
			if !decisions[key] {
				return use.index, fmt.Errorf("%w: warm-key grant %s/%d inactive at height %d", types.ErrInvalidWarmKeyEntry, key.cold, key.id, cp.Height)
			}
		}
	}
	return count, nil
}
