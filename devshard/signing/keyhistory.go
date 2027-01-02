package signing

import (
	"errors"
	"fmt"
	"sort"
)

// MaxBindingsPerSlot bounds the lifetime history hashed and restored for a
// single escrow slot. Revocation is still possible when the limit is reached.
const MaxBindingsPerSlot = 128

var ErrWarmKeyLimit = errors.New("warm key binding history is full")

// WarmKeyBinding is one warm key bound to a slot for a range of diff nonces.
// It comes from a MsgWarmKeyBind applied at FromNonce and ends at the nonce
// of the MsgWarmKeyRevoke that ends it; RevokedAtNonce is zero while the key
// is live.
//
// GrantID names the entry of the chain's warm-key log the binding points at:
// the id the module gave the grant, increasing per granter, so a later grant
// of the same key has a larger id and the same grant can never be bound twice
// after its revoke. The log is append-only, so every host that looks the
// entry up gets the same answer, whenever it asks. The heights the chain
// recorded on the entry are not part of the binding: the rule here is a
// function of nonces alone. See docs/warm-keys-v7.md.
type WarmKeyBinding struct {
	Addr           string
	FromNonce      uint64
	GrantID        uint64
	RevokedAtNonce uint64
}

// Covers reports whether the binding is in force in the diff at nonce: at or
// after FromNonce and before the revoke, if any.
func (b WarmKeyBinding) Covers(nonce uint64) bool {
	if nonce < b.FromNonce {
		return false
	}
	return b.RevokedAtNonce == 0 || nonce < b.RevokedAtNonce
}

// WarmKeyHistory records bindings in diff order per slot. The nonce rule
// selects candidate signers. SlotActors also requires their grants to have
// been live at the corresponding authenticated chain checkpoint.
type WarmKeyHistory map[uint32][]WarmKeyBinding

var (
	ErrWarmKeyEmpty    = errors.New("warm key address is empty")
	ErrWarmKeyLive     = errors.New("warm key is already live on this slot")
	ErrWarmKeyNotLive  = errors.New("warm key is not live on this slot")
	ErrWarmKeyNonce    = errors.New("warm key nonce is zero or precedes the previous entry")
	ErrWarmKeyGrant    = errors.New("warm key grant id is zero or does not advance this key")
	ErrWarmKeyNotFound = errors.New("warm key is not bound on this slot")
)

// Bind appends a live binding of addr to slot from nonce on, pointing at the
// chain log entry grantID. A key that is already
// live on the slot cannot be bound twice; a key revoked earlier can be bound
// again with a later grant, one whose id is above the id of every earlier
// grant of that key on the slot, so an old grant cannot bring a revoked key
// back, and a grant replaced in the same block as its predecessor still
// orders after it. Entries are append-only and ordered by nonce, so a bind
// at a nonce before the slot's latest entry is refused: the diffs would have
// been applied out of order.
func (h WarmKeyHistory) Bind(slot uint32, addr string, nonce, grantID uint64) error {
	if nonce == 0 {
		return ErrWarmKeyNonce
	}
	if grantID == 0 {
		return ErrWarmKeyGrant
	}
	if addr == "" {
		return ErrWarmKeyEmpty
	}
	if h == nil {
		return fmt.Errorf("uninitialized warm key history")
	}
	entries := h[slot]
	if len(entries) >= MaxBindingsPerSlot {
		return fmt.Errorf("%w: slot %d", ErrWarmKeyLimit, slot)
	}
	if last, ok := latestEntryNonce(entries); ok && nonce < last {
		return fmt.Errorf("%w: slot %d nonce %d after %d", ErrWarmKeyNonce, slot, nonce, last)
	}
	for _, b := range entries {
		if b.Addr != addr {
			continue
		}
		if b.RevokedAtNonce == 0 {
			return fmt.Errorf("%w: slot %d %s", ErrWarmKeyLive, slot, addr)
		}
		if grantID <= b.GrantID {
			return fmt.Errorf("%w: slot %d %s grant %d after %d", ErrWarmKeyGrant, slot, addr, grantID, b.GrantID)
		}
	}
	h[slot] = append(entries, WarmKeyBinding{Addr: addr, FromNonce: nonce, GrantID: grantID})
	return nil
}

// Revoke ends the live binding of addr on slot at nonce: the binding whose
// grant is grantID. Signatures in diffs before nonce keep verifying; from
// nonce on the key is refused on this slot.
func (h WarmKeyHistory) Revoke(slot uint32, addr string, nonce, grantID uint64) error {
	if nonce == 0 {
		return ErrWarmKeyNonce
	}
	if grantID == 0 {
		return ErrWarmKeyGrant
	}
	if addr == "" {
		return ErrWarmKeyEmpty
	}
	entries := h[slot]
	if last, ok := latestEntryNonce(entries); ok && nonce < last {
		return fmt.Errorf("%w: slot %d nonce %d after %d", ErrWarmKeyNonce, slot, nonce, last)
	}
	for i := range entries {
		if entries[i].Addr != addr || entries[i].RevokedAtNonce != 0 {
			continue
		}
		if entries[i].GrantID != grantID {
			return fmt.Errorf("%w: slot %d %s grant %d, live binding is grant %d", ErrWarmKeyGrant, slot, addr, grantID, entries[i].GrantID)
		}
		entries[i].RevokedAtNonce = nonce
		return nil
	}
	for _, b := range entries {
		if b.Addr == addr {
			return fmt.Errorf("%w: slot %d %s", ErrWarmKeyNotLive, slot, addr)
		}
	}
	return fmt.Errorf("%w: slot %d %s", ErrWarmKeyNotFound, slot, addr)
}

// ActiveAt returns the warm keys that cover nonce on slot, in binding order.
func (h WarmKeyHistory) ActiveAt(slot uint32, nonce uint64) []string {
	var keys []string
	for _, b := range h[slot] {
		if b.Covers(nonce) {
			keys = append(keys, b.Addr)
		}
	}
	return keys
}

// Live returns the warm keys with no revoke on slot, in binding order.
func (h WarmKeyHistory) Live(slot uint32) []string {
	var keys []string
	for _, b := range h[slot] {
		if b.RevokedAtNonce == 0 {
			keys = append(keys, b.Addr)
		}
	}
	return keys
}

// Allows reports whether recovered may act for slot in the diff at nonce.
// slotKeys maps every slot of the group to its cold address.
//
// The rule mirrors SlotActors.Allows, with the history in place of the single
// binding: the cold key; a warm key covering nonce on this slot; and, only
// while nothing covers nonce on this slot, a warm key covering nonce on a
// sibling slot of the same validator. A key revoked on this slot at or before
// nonce is refused on this slot whatever its sibling bindings say: a revoke
// is final for the slot it names. There is no chain fallback here: a key the
// history does not cover is refused until a MsgWarmKeyBind for it is applied.
func (h WarmKeyHistory) Allows(slotKeys map[uint32]string, slot uint32, recovered string, nonce uint64) bool {
	return h.allows(slotKeys, slot, recovered, nonce, nil)
}

func (h WarmKeyHistory) allows(slotKeys map[uint32]string, slot uint32, recovered string, nonce uint64, allowed func(uint32, WarmKeyBinding) bool) bool {
	if recovered == "" {
		return false
	}
	cold, ok := slotKeys[slot]
	if !ok || cold == "" {
		return false
	}
	if recovered == cold {
		return true
	}
	occupied := false
	for _, b := range h[slot] {
		if !b.Covers(nonce) {
			continue
		}
		occupied = true
		if b.Addr == recovered && (allowed == nil || allowed(slot, b)) {
			return true
		}
	}
	if occupied {
		return false
	}
	if h.RevokedOn(slot, recovered, nonce) {
		return false
	}
	siblings := make([]uint32, 0, len(h))
	for other := range h {
		if other != slot && slotKeys[other] == cold {
			siblings = append(siblings, other)
		}
	}
	sort.Slice(siblings, func(i, j int) bool { return siblings[i] < siblings[j] })
	for _, other := range siblings {
		for _, b := range h[other] {
			if b.Covers(nonce) && b.Addr == recovered && (allowed == nil || allowed(other, b)) {
				return true
			}
		}
	}
	return false
}

// RevokedOn reports whether addr has a binding on slot that was revoked at
// or before nonce. A revoke is final for the slot it names: callers that
// consult a grant source for keys the history does not cover check this
// first.
func (h WarmKeyHistory) RevokedOn(slot uint32, addr string, nonce uint64) bool {
	for _, b := range h[slot] {
		if b.Addr == addr && b.RevokedAtNonce != 0 && b.RevokedAtNonce <= nonce {
			return true
		}
	}
	return false
}

// Clone returns a deep copy, for state snapshots and journal undo.
func (h WarmKeyHistory) Clone() WarmKeyHistory {
	if h == nil {
		return nil
	}
	out := make(WarmKeyHistory, len(h))
	for slot, entries := range h {
		out[slot] = append([]WarmKeyBinding(nil), entries...)
	}
	return out
}

// latestEntryNonce is the nonce of the slot's most recent change: the last
// bind, or a later revoke of any entry.
func latestEntryNonce(entries []WarmKeyBinding) (uint64, bool) {
	if len(entries) == 0 {
		return 0, false
	}
	latest := entries[len(entries)-1].FromNonce
	for _, b := range entries {
		if b.RevokedAtNonce > latest {
			latest = b.RevokedAtNonce
		}
	}
	return latest, true
}
