package state

import (
	"fmt"
	"strings"
	"time"

	"common/chainoracle/blocks/lightproof"
	"devshard/signing"
	"devshard/types"
)

// WarmKeyHeightChecker answers from a chain view complete through height.
// It must use the supplied authenticated block time, including on replay.
type WarmKeyHeightChecker func(cold, warm string, grantID uint64, height int64, blockTime time.Time) (bool, error)

type warmGrantKey struct {
	cold string
	id   uint64
	warm string
}

func WithWarmKeyHeightChecker(check WarmKeyHeightChecker) SMOption {
	return WithWarmKeyHeightSource(check, nil)
}

// WithWarmKeyHeightSource pairs point checks with the revision of the underlying participant log.
func WithWarmKeyHeightSource(check WarmKeyHeightChecker, revision func(string) uint64) SMOption {
	return func(sm *StateMachine) { sm.warmHeightCheck, sm.warmRevision = check, revision }
}

func (sm *StateMachine) SetWarmKeyHeightChecker(check WarmKeyHeightChecker) {
	sm.SetWarmKeyHeightSource(check, nil)
}

// SetWarmKeyHeightSource replaces both callbacks together.
func (sm *StateMachine) SetWarmKeyHeightSource(check WarmKeyHeightChecker, revision func(string) uint64) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.warmHeightCheck, sm.warmRevision = check, revision
}

// prepareWarmHeightLocked preloads decisions for the diff's bindings before
// signature verification. The derived cache is replaced atomically with its
// checkpoint and journaled for preview/rollback. It is not hashed and is
// rebuilt from the chain on snapshot recovery. Completeness errors fail closed
// on every apply path, including ApplyLocalPersisted.
func (sm *StateMachine) prepareWarmHeightLocked(nonce uint64, txs []*types.DevshardTx) error {
	if !types.RequiresMainnetHeightProof(sm.state.StateRootAndProtocolVersion) {
		return nil
	}
	checks := warmGrantBatch{}
	for slot, entries := range sm.state.WarmKeyHistory {
		for _, b := range entries {
			if bindingActive(b, nonce) {
				checks.add(sm.slotToAddress[slot], b.Addr, b.GrantID)
			}
		}
	}
	for _, tx := range txs {
		if b := tx.GetWarmKeyBind(); b != nil {
			checks.add(sm.slotToAddress[b.SlotId], b.Address, b.GrantId)
		}
	}
	checked := make(map[warmGrantKey]bool)
	for cold, grants := range checks {
		if err := grants.resolve(cold, sm.state.MainnetCheckpoint, sm.warmHeightCheck, sm.warmRevision, checked, nil); err != nil {
			return err
		}
	}
	sm.warmHeightValidity = checked
	return nil
}

func bindingActive(b signing.WarmKeyBinding, nonce uint64) bool {
	return b.FromNonce <= nonce && (b.RevokedAtNonce == 0 || b.RevokedAtNonce > nonce)
}

// restrictWarmActors keeps all nonce bindings, including occupied slots whose
// grants are no longer valid. Removing them would enable sibling fallback.
func restrictWarmActors(actors signing.SlotActors, valid func(uint32, signing.WarmKeyBinding) bool) signing.SlotActors {
	checked := make(map[warmGrantKey]bool)
	keys := actors.SlotKeys
	for slot, entries := range actors.History {
		for _, b := range entries {
			if bindingActive(b, actors.Nonce) {
				checked[warmGrantKey{keys[slot], b.GrantID, b.Addr}] = valid(slot, b)
			}
		}
	}
	actors.BindingAllowed = func(slot uint32, b signing.WarmKeyBinding) bool {
		return checked[warmGrantKey{keys[slot], b.GrantID, b.Addr}]
	}
	return actors
}

// historicalWarmActors runs after releasing sm.mu. The current checkpoint
// covers latest and the next admission nonce. Earlier state signatures use
// their own already verified journal prelude, never today's grant status.
func (sm *StateMachine) historicalWarmActors(actors signing.SlotActors, cp lightproof.Checkpoint, latest uint64, checker WarmKeyHeightChecker, revision func(string) uint64, escrowID string, lazy bool) signing.SlotActors {
	if actors.Nonce < latest {
		records, err := sm.inferenceStore.GetDiffs(escrowID, actors.Nonce, actors.Nonce)
		if err != nil || len(records) != 1 {
			actors.History = nil
			actors.AuthorizationError = func(uint32, string) error {
				return fmt.Errorf("%w: historical authorization prelude unavailable", types.ErrHeaderPending)
			}
			return actors
		}
		var height *types.MsgMainnetHeight
		if len(records[0].Txs) > 0 {
			height = records[0].Txs[0].GetMainnetHeight()
		}
		if height == nil || height.Height <= 0 || height.TimeUnixNano == 0 {
			actors.History = nil
			actors.AuthorizationError = func(uint32, string) error {
				return fmt.Errorf("%w: historical authorization prelude unavailable", types.ErrHeaderPending)
			}
			return actors
		}
		cp.Height = height.Height
		cp.Time = time.Unix(0, height.TimeUnixNano).UTC()
	}
	keys := actors.SlotKeys
	valid := make(map[warmGrantKey]bool)
	lookupErrors := make(map[[2]string]error)
	actors.AuthorizationError = func(slot uint32, recovered string) error { return lookupErrors[[2]string{keys[slot], recovered}] }
	if lazy {
		// Local admission reads only the keys it actually uses. Do not reuse
		// an answer after another read has corrected that participant's log.
		revisions := make(map[warmGrantKey]uint64)
		actors.BindingAllowed = func(slot uint32, b signing.WarmKeyBinding) bool {
			key := warmGrantKey{keys[slot], b.GrantID, b.Addr}
			rev := grantRevision(revision, key.cold)
			if prior, seen := revisions[key]; !seen || prior != rev {
				lookupErrors[[2]string{key.cold, key.warm}] = checkGrant(key, cp, checker, valid)
				revisions[key] = rev
			}
			return valid[key]
		}
		return actors
	}
	checks := warmGrantBatch{}
	for slot, entries := range actors.History {
		for _, b := range entries {
			if bindingActive(b, actors.Nonce) {
				checks.add(keys[slot], b.Addr, b.GrantID)
			}
		}
	}
	for cold, grants := range checks {
		if err := grants.resolve(cold, cp, checker, revision, valid, lookupErrors); err != nil {
			for _, key := range grants {
				lookupErrors[[2]string{cold, key.warm}] = err
			}
		}
	}
	actors.BindingAllowed = func(slot uint32, b signing.WarmKeyBinding) bool {
		return valid[warmGrantKey{keys[slot], b.GrantID, b.Addr}]
	}
	return actors
}

// Snapshots skip the diffs which normally enforce these invariants. Use the
// original escrow roster and check every grant identity, including ended keys.
func (sm *StateMachine) validateWarmSnapshot(st *types.EscrowState) error {
	if len(st.Group) != len(sm.slotToAddress) {
		return fmt.Errorf("%w: snapshot has %d slots, expected %d", types.ErrInvalidGroup, len(st.Group), len(sm.slotToAddress))
	}
	for index, participant := range st.Group {
		slot := uint32(index)
		if participant.SlotID != slot || participant.ValidatorAddress != sm.slotToAddress[slot] {
			return fmt.Errorf("%w: snapshot roster differs at slot %d", types.ErrInvalidGroup, slot)
		}
	}
	for slot, entries := range st.WarmKeyHistory {
		cold, ok := sm.slotToAddress[slot]
		if !ok {
			return fmt.Errorf("%w: snapshot slot %d", types.ErrSlotNotInGroup, slot)
		}
		if len(entries) > signing.MaxBindingsPerSlot {
			return signing.ErrWarmKeyLimit
		}
		last := make(map[string]signing.WarmKeyBinding)
		var prev uint64
		for _, b := range entries {
			old, seen := last[b.Addr]
			if b.FromNonce == 0 || b.FromNonce < prev || b.FromNonce > st.LatestNonce ||
				b.GrantID == 0 || b.Addr == "" || b.Addr == cold || strings.TrimSpace(b.Addr) != b.Addr ||
				b.RevokedAtNonce > st.LatestNonce || (b.RevokedAtNonce != 0 && b.RevokedAtNonce < b.FromNonce) ||
				(seen && (old.RevokedAtNonce == 0 || old.RevokedAtNonce > b.FromNonce || old.GrantID >= b.GrantID)) {
				return fmt.Errorf("%w: invalid snapshot history on slot %d", types.ErrInvalidWarmKeyEntry, slot)
			}
			last[b.Addr] = b
			prev = b.FromNonce
			if sm.warmConfirm != nil && types.RequiresMainnetHeightProof(st.StateRootAndProtocolVersion) {
				if err := sm.warmConfirm(cold, b.Addr, b.GrantID); err != nil {
					return fmt.Errorf("%w: snapshot slot %d grant %d: %w", types.ErrWarmKeyUnconfirmed, slot, b.GrantID, err)
				}
			}
		}
	}
	return nil
}
