// Package warmkeys plans and checks escrow slot bindings at a verified mainnet
// checkpoint. The caller must authenticate the height and block time first.
package warmkeys

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"devshard/bridge"
	"devshard/signing"
	"devshard/types"
)

// View holds the grants for one signed diff. The gateway and each host
// construct their own view. Neither a peer's clock nor its list of grants
// determines the result.
type View struct {
	escrowID string
	nonce    uint64
	cold     map[uint32]string
	grants   map[string]map[uint64]bridge.WarmKeyEntry
	live     map[string][]uint64
	height   int64
	at       time.Time
}

// At loads each distinct participant once. Read failures leave the decision
// pending: the absence of a log is not evidence that a grant ended.
func At(src bridge.WarmKeyLogHeightSource, escrowID string, group []types.SlotAssignment, nonce uint64, height int64, at time.Time) (*View, error) {
	return readView(src, escrowID, group, nonce, height, at, nil)
}

// PlanAt isolates unavailable logs during discovery without exposing a partial verification view.
func PlanAt(src bridge.WarmKeyLogHeightSource, escrowID string, group []types.SlotAssignment, nonce uint64, height int64, at time.Time, history signing.WarmKeyHistory) ([]*types.DevshardTx, map[string]error, error) {
	unavailable := make(map[string]error)
	view, err := readView(src, escrowID, group, nonce, height, at, unavailable)
	if err != nil {
		return nil, nil, err
	}
	changes, err := view.Plan(history)
	return changes, unavailable, err
}

func readView(src bridge.WarmKeyLogHeightSource, escrowID string, group []types.SlotAssignment, nonce uint64, height int64, at time.Time, unavailable map[string]error) (*View, error) {
	if err := types.ValidateGroup(group); err != nil {
		return nil, err
	}
	if src == nil || escrowID == "" || nonce == 0 || height <= 0 || at.IsZero() {
		return nil, errors.New("warm keys: expected an escrow, nonce, grant source and verified checkpoint")
	}
	v := &View{
		escrowID: escrowID, nonce: nonce, height: height, at: at,
		cold:   make(map[uint32]string, len(group)),
		grants: make(map[string]map[uint64]bridge.WarmKeyEntry),
		live:   make(map[string][]uint64),
	}
	for _, slot := range group {
		cold := slot.ValidatorAddress
		if cold == "" {
			return nil, types.ErrInvalidGroup
		}
		v.cold[slot.SlotID] = cold
		if _, ok := v.grants[cold]; ok || unavailable[cold] != nil {
			continue
		}
		entries, err := src.WarmKeyLogAtHeight(cold, height)
		if err != nil {
			if unavailable == nil {
				return nil, fmt.Errorf("warm keys: read %s at %d: %w", cold, height, err)
			}
			unavailable[cold] = err
			continue
		}
		v.grants[cold] = entries
		seen := make(map[string]bool)
		for id, e := range entries {
			if id == 0 || e.ID != id || e.Granter != cold || e.Grantee == "" ||
				e.GrantedAtHeight <= 0 || e.GrantedAtHeight > height ||
				(e.End != "" && e.RevokedAtHeight == 0) ||
				(e.RevokedAtHeight != 0 && e.RevokedAtHeight < e.GrantedAtHeight) {
				return nil, fmt.Errorf("warm keys: inconsistent grant %s/%d", cold, id)
			}
			if e.Grantee == cold || !e.LiveAtHeight(height, at) {
				continue
			}
			if seen[e.Grantee] {
				return nil, fmt.Errorf("warm keys: duplicate live grants for %s/%s", cold, e.Grantee)
			}
			seen[e.Grantee] = true
			v.live[cold] = append(v.live[cold], id)
		}
		slices.Sort(v.live[cold])
	}
	return v, nil
}

func (v *View) grant(slot uint32, address string, id uint64) (bool, error) {
	cold, ok := v.cold[slot]
	if !ok {
		return false, types.ErrSlotNotInGroup
	}
	if id == 0 || address == "" || address == cold || strings.TrimSpace(address) != address {
		return false, errors.New("warm keys: invalid binding")
	}
	e, ok := v.grants[cold][id]
	if !ok || e.Grantee != address {
		return false, fmt.Errorf("warm keys: %s/%d does not identify %s", cold, id, address)
	}
	return e.LiveAtHeight(v.height, v.at), nil
}

// Plan emits revokes before binds on each slot. A replacement can therefore
// change the grant ID at one nonce, without a gap or reuse of the old grant.
func (v *View) Plan(history signing.WarmKeyHistory) ([]*types.DevshardTx, error) {
	var changes []*types.DevshardTx
	for i := range len(v.cold) {
		slot := uint32(i)
		cold := v.cold[slot]
		if _, loaded := v.grants[cold]; !loaded {
			continue
		}
		// A live grant can have been explicitly revoked by the participant.
		// Only a newer grant may rebind that address.
		last := make(map[string]uint64)
		for _, b := range history[slot] {
			last[b.Addr] = b.GrantID
			if b.RevokedAtNonce != 0 {
				continue
			}
			live, err := v.grant(slot, b.Addr, b.GrantID)
			if err != nil {
				return nil, err
			}
			if live {
				continue
			}
			msg := &types.MsgWarmKeyRevoke{SlotId: slot, Address: b.Addr, GrantId: b.GrantID}
			changes = append(changes, &types.DevshardTx{Tx: &types.DevshardTx_WarmKeyRevoke{WarmKeyRevoke: msg}})
		}
		remaining := signing.MaxBindingsPerSlot - len(history[slot])
		for _, id := range v.live[cold] {
			if remaining <= 0 {
				break
			}
			e := v.grants[cold][id]
			if id <= last[e.Grantee] {
				continue
			}
			remaining--
			msg := &types.MsgWarmKeyBind{SlotId: slot, Address: e.Grantee, GrantId: id}
			changes = append(changes, &types.DevshardTx{Tx: &types.DevshardTx_WarmKeyBind{WarmKeyBind: msg}})
		}
	}
	return changes, nil
}

// Apply stages the binding transactions in wire order on an independent
// history. Publish the result only once the rest of the diff succeeds.
func (v *View) Apply(history signing.WarmKeyHistory, changes []*types.DevshardTx, verifier signing.Verifier) (signing.WarmKeyHistory, error) {
	next := history.Clone()
	if next == nil {
		next = make(signing.WarmKeyHistory)
	}
	for _, tx := range changes {
		switch {
		case tx.GetWarmKeyBind() != nil:
			b := tx.GetWarmKeyBind()
			live, err := v.grant(b.SlotId, b.Address, b.GrantId)
			if err != nil {
				return nil, err
			}
			if !live {
				return nil, fmt.Errorf("warm keys: grant %d inactive at height %d", b.GrantId, v.height)
			}
			if err := next.Bind(b.SlotId, b.Address, v.nonce, b.GrantId); err != nil {
				return nil, err
			}
		case tx.GetWarmKeyRevoke() != nil:
			r := tx.GetWarmKeyRevoke()
			live, err := v.grant(r.SlotId, r.Address, r.GrantId)
			if err != nil {
				return nil, err
			}
			if err := next.Revoke(r.SlotId, r.Address, v.nonce, r.GrantId); err != nil {
				return nil, err
			}
			if live {
				if verifier == nil {
					return nil, errors.New("warm keys: missing verifier for live revoke")
				}
				data, err := types.WarmKeyRevokeSignBytes(v.escrowID, r)
				if err != nil {
					return nil, err
				}
				signer, err := verifier.RecoverAddress(data, r.ParticipantSig)
				if err != nil || (signer != v.cold[r.SlotId] && signer != r.Address) {
					return nil, errors.New("warm keys: live revoke requires participant consent")
				}
			}
		default:
			return nil, errors.New("warm keys: expected a bind or revoke")
		}
	}
	return next, nil
}

// Actors validates signatures at this view's nonce. Even when the gateway
// omits a revoke, a closed grant cannot authorize a signature. Keep the
// invalid binding in slot history to prevent fallback to a sibling slot.
func (v *View) Actors(history signing.WarmKeyHistory) signing.SlotActors {
	if history == nil {
		history = make(signing.WarmKeyHistory)
	}
	return signing.SlotActors{
		SlotKeys: maps.Clone(v.cold),
		History:  history,
		Nonce:    v.nonce,
		BindingAllowed: func(slot uint32, b signing.WarmKeyBinding) bool {
			live, err := v.grant(slot, b.Addr, b.GrantID)
			return err == nil && live
		},
	}
}

// SigningSlots returns a replica's eligible slots for this checkpoint, in slot
// order. Recompute it for each signed nonce. A revoke can take away one slot
// while the same replica remains authorized on another.
func (v *View) SigningSlots(history signing.WarmKeyHistory, participant, signer string) []uint32 {
	actors := v.Actors(history)
	var slots []uint32
	for i := range len(v.cold) {
		slot := uint32(i)
		if v.cold[slot] == participant && actors.Allows(slot, signer) {
			slots = append(slots, slot)
		}
	}
	return slots
}
