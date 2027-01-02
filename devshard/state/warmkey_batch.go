package state

import (
	"fmt"

	"common/chainoracle/blocks/lightproof"
	"devshard/types"
)

type warmGrantBatch map[string]participantGrants
type participantGrants []warmGrantKey

func (batch warmGrantBatch) add(cold, warm string, id uint64) {
	batch[cold] = append(batch[cold], warmGrantKey{cold, id, warm})
}

func grantRevision(revision func(string) uint64, cold string) uint64 {
	if revision == nil {
		return 0
	}
	return revision(cold)
}

func checkGrant(key warmGrantKey, cp lightproof.Checkpoint, check WarmKeyHeightChecker, valid map[warmGrantKey]bool) error {
	if check == nil {
		return fmt.Errorf("%w: no height-aware warm-key source", types.ErrHeaderPending)
	}
	allowed, err := check(key.cold, key.warm, key.id, cp.Height, cp.Time)
	valid[key] = err == nil && allowed
	if err != nil {
		return fmt.Errorf("%w: warm-key grant %s/%d at height %d: %w", types.ErrHeaderPending, key.cold, key.id, cp.Height, err)
	}
	return nil
}

// A later point read can reveal a missed replacement and invalidate an earlier
// decision for this participant. Retry the group once against the repaired log.
func (grants participantGrants) resolve(cold string, cp lightproof.Checkpoint, check WarmKeyHeightChecker, revision func(string) uint64, valid map[warmGrantKey]bool, lookupErrors map[[2]string]error) error {
	for range 2 {
		before := grantRevision(revision, cold)
		for _, key := range grants {
			if _, seen := valid[key]; seen {
				continue
			}
			if err := checkGrant(key, cp, check, valid); err != nil {
				if lookupErrors == nil {
					return err
				}
				lookupErrors[[2]string{cold, key.warm}] = err
			}
		}
		if before == grantRevision(revision, cold) {
			return nil
		}
		for _, key := range grants {
			delete(valid, key)
			delete(lookupErrors, [2]string{cold, key.warm})
		}
	}
	return fmt.Errorf("%w: warm-key log for %s changed during verification", types.ErrHeaderPending, cold)
}
