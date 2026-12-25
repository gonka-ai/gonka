package signing

// SlotActors is the identity set that may produce a host signature for a slot.
//
// Both binaries (devshardd and devshardctl) recover signatures with Verifier
// and then call Allows. The same rule applies to HeightAck, confirm, finish,
// votes, repair, settlement, and gossip: the cold slot key, or a warm key the
// history binds to the slot at Nonce, or, while the slot has no binding at
// Nonce, a sibling slot's binding for the same validator; and, only where
// AcceptWarm is set, the grant source for a key the history does not cover.
type SlotActors struct {
	SlotKeys map[uint32]string
	// History is the consensus binding history of the escrow and Nonce the
	// authorization nonce of the caller's path: the diff being applied, the
	// signed state nonce, or the next diff for a local admission decision.
	History WarmKeyHistory
	// NonceOnly is explicit for legacy and offline signature checks. A
	// checkpoint-aware view must never silently omit the grant check.
	NonceOnly bool
	// LocalAdmission permits a current grant before its binding is sequenced.
	LocalAdmission bool
	Nonce          uint64
	// BindingAllowed checks a bound key's chain grant without removing the
	// binding from slot policy. An expired own grant still occupies its slot.
	// Nil preserves the nonce-only policy used by legacy protocols.
	BindingAllowed func(slotID uint32, binding WarmKeyBinding) bool
	// AuthorizationError reports unavailable evidence in this request-scoped
	// view. A false Allows with an error is uncertainty, not proof that a queued
	// proposal is invalid. This observer never grants signing authority.
	AuthorizationError func(slotID uint32, recovered string) error
	// AcceptWarm is the local-admission fallback for a key the history does
	// not cover: the grant source (the chain's warm-key log). It is never
	// consulted on a consensus path, which leaves it nil, and never for a key
	// the history has revoked on the slot at or before Nonce.
	AcceptWarm func(slotID uint32, recovered, expected string) bool
	// RefuseWarm is the local-admission backstop for a key the history does
	// cover: it reports that the grant source has seen the key's grant from
	// expected end, so a revoke the sequencer has not sequenced yet already
	// refuses the key here. A source that cannot answer reports false; the
	// history's verdict then stands. Nil on consensus paths.
	RefuseWarm func(slotID uint32, recovered, expected string) bool
}

// Exact is a SlotActors that accepts only key for slotID. Tests and callers
// that have already resolved the acting address use this.
func Exact(slotID uint32, key string) SlotActors {
	if key == "" {
		return SlotActors{}
	}
	return SlotActors{SlotKeys: map[uint32]string{slotID: key}}
}

// Expected is the cold slot address, if the slot is in the group.
func (a SlotActors) Expected(slotID uint32) (string, bool) {
	key, ok := a.SlotKeys[slotID]
	return key, ok && key != ""
}

// Allows reports whether recovered may act for slotID.
//
// Everything except AcceptWarm and RefuseWarm is decided from consensus state
// alone, so every replica answers it identically. Those two consult the grant
// source on local-admission paths only, and a revoke in the history on this
// slot overrides AcceptWarm.
func (a SlotActors) Allows(slotID uint32, recovered string) bool {
	if recovered == "" {
		return false
	}
	key, ok := a.Expected(slotID)
	if !ok {
		return false
	}
	if recovered == key {
		return true
	}
	if a.History != nil && !a.NonceOnly && a.BindingAllowed == nil {
		return false
	}
	if a.History.allows(a.SlotKeys, slotID, recovered, a.Nonce, a.BindingAllowed) {
		return a.RefuseWarm == nil || !a.RefuseWarm(slotID, recovered, key)
	}
	// A stale live cache must not override a failed checkpoint lookup.
	if a.AuthorizationError != nil && a.AuthorizationError(slotID, recovered) != nil {
		return false
	}
	if (a.History != nil && !a.LocalAdmission) || a.AcceptWarm == nil || a.History.RevokedOn(slotID, recovered, a.Nonce) {
		return false
	}
	return a.AcceptWarm(slotID, recovered, key)
}

// SignerMismatch identifies a recovered signer that the slot does not currently authorize.
type SignerMismatch struct {
	SlotID uint32
	Err    error
}

func (e *SignerMismatch) Error() string { return e.Err.Error() }
func (e *SignerMismatch) Unwrap() error { return e.Err }
