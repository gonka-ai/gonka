package escrow

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"devshard/cmd/gateway/chain"
	"devshard/signing"
	"devshard/types"
)

// ErrSettlementUnsignable means the gateway will not broadcast this settlement: after dropping the slot signatures the chain would deterministically reject, the signatures that remain fall short of the chain's quorum, or the chain already refused this exact payload. The escrow stays parked rather than spend a fee on a rejection a retry cannot change. A below-quorum payload broadcasts again on a later tick once its signatures change or a warm-key grant is restored on chain; a payload the chain already refused is not revived by a restored grant, because the rebuilt payload would be byte-for-byte the one it refused -- it waits for signatures that change it. It is a deferred outcome, not a failure -- deferredRetire reports it as "not yet". See README.md, "Settlement and retirement".
var ErrSettlementUnsignable = errors.New("settlement not broadcast: slot signatures will not verify on chain")

// settlementSigVerifier recovers the addresses behind slot signatures. Secp256k1Verifier is an empty struct, so the shared instance holds no state and is safe across concurrent settlements.
var settlementSigVerifier = signing.NewSecp256k1Verifier()

// sigContentMarshal is the deterministic proto marshal both the chain (over DevshardStateSignatureContent) and the devshard (over StateSignatureContent) apply to an identical three-field layout, so the bytes screened here are the bytes the chain recovers when it verifies the settle.
var sigContentMarshal = proto.MarshalOptions{Deterministic: true}

// droppedSig is one slot signature the screen dropped before broadcast, with what an operator needs to see why: the chain would refuse it, and whatever is broadcast now carries one fewer signature than the devshard built.
type droppedSig struct {
	Slot      uint64 // The slot id the signature claimed.
	Recovered string // The address the signature recovered to; empty when it did not recover at all.
	Expected  string // The slot's on-chain owner; empty when the slot id was out of range and no owner exists.
	Reason    string // Why the chain would refuse it.
}

// screenResult is the outcome of screening a settlement's slot signatures against the chain's rules before broadcast.
type screenResult struct {
	kept    []chain.SettlementSlotSig // The signatures that pass every per-slot check, in input order.
	dropped []droppedSig              // The signatures dropped, one entry each in input order, with the reason.
	quorum  int                       // The chain's minimum slot votes for the escrow's slot count: 2*len(slots)/3 + 1.
}

// belowQuorum reports whether the kept signatures fall short of the chain's quorum, so broadcasting them would be rejected deterministically.
func (r screenResult) belowQuorum() bool { return len(r.kept) < r.quorum }

// screenSlotSigs applies the chain's settlement-signature rule -- the same recover-and-compare VerifyDevshardSettlement performs -- to input.SlotSigs before the gateway broadcasts. It drops every signature the chain would reject: a duplicate slot id, a slot id out of range, a signature that fails to recover, or one that recovers to an address that is neither the slot's on-chain owner nor a warm key the owner currently delegates to under a live grant. What remains is what gets sent; the caller weighs it against the chain's quorum. Every dropped signature is described in the result so the caller can log why the payload it sends is smaller than the one it built.
//
// granted is consulted only for a signature whose recovered address differs from the slot owner, with the same (granter, grantee) pair the chain's HasWarmKeyGrant asks authz about, and is memoized per pair within one screen so a warm key signing several slots costs a single query, a failing query included. A grant-lookup failure is not evidence the chain would refuse the signature, so the screen fails open: the signature is kept and the chain itself decides. A real mismatch is caught when the chain executes and remembered by the deterministic-refusal backstop, which stops the re-broadcast; a lookup that failed must not park an escrow whose signatures the chain would accept.
func screenSlotSigs(ctx context.Context, input chain.SettlementInput, slots []string, verifier signing.Verifier, granted func(ctx context.Context, granter, grantee string) (bool, error)) (screenResult, error) {
	sigData, err := marshalSettlementSigContent(input)
	if err != nil {
		return screenResult{}, err
	}

	var (
		kept     []chain.SettlementSlotSig
		seenSlot = make(map[uint64]bool, len(input.SlotSigs))
		dropped  []droppedSig
		grantMem = make(map[[2]string]bool) // (owner, recovered) -> grant, so a pair seen once in this screen costs one query.
	)
	for _, sig := range input.SlotSigs {
		// The chain rejects the whole settlement on a duplicate or out-of-range slot id, so neither is ever sent.
		if seenSlot[sig.SlotID] {
			dropped = append(dropped, droppedSig{Slot: sig.SlotID, Reason: "duplicate slot id"})
			continue
		}
		if sig.SlotID >= uint64(len(slots)) {
			dropped = append(dropped, droppedSig{Slot: sig.SlotID, Reason: "slot id out of range"})
			continue
		}
		seenSlot[sig.SlotID] = true

		owner := slots[sig.SlotID]
		recovered, err := verifier.RecoverAddress(sigData, sig.Signature)
		if err != nil {
			// The chain refuses a signature it cannot recover; dropping it spares a fee on a guaranteed rejection.
			dropped = append(dropped, droppedSig{Slot: sig.SlotID, Expected: owner, Reason: "signature does not recover"})
			continue
		}
		if recovered == owner {
			kept = append(kept, sig)
			continue
		}

		// A warm-key signature: keep it only while the slot owner still delegates to this address under a live grant -- the chain's HasWarmKeyGrant rule.
		pair := [2]string{owner, recovered}
		allowed, queried := grantMem[pair]
		if !queried {
			var grantErr error
			if allowed, grantErr = granted(ctx, owner, recovered); grantErr != nil {
				// Fail open: an unreadable grant answer is not the chain refusing this signature. Record "allowed" for the pair, so a validator signing many slots costs one failing query and not one per slot; the deterministic-refusal backstop still stops a re-broadcast if the chain did refuse it.
				allowed = true
			}
			grantMem[pair] = allowed
		}
		if allowed {
			kept = append(kept, sig)
			continue
		}
		dropped = append(dropped, droppedSig{Slot: sig.SlotID, Recovered: recovered, Expected: owner, Reason: "no live warm-key grant"})
	}

	return screenResult{kept: kept, dropped: dropped, quorum: chainQuorum(len(slots))}, nil
}

// marshalSettlementSigContent builds the bytes every slot signature is made over: proto(StateSignatureContent{state_root, escrow_id, nonce}), deterministically marshalled. The escrow id is encoded as a decimal string to match the chain's fmt.Sprint(escrow.Id) and the gateway's decimal encoding everywhere else.
func marshalSettlementSigContent(input chain.SettlementInput) ([]byte, error) {
	sigData, err := sigContentMarshal.Marshal(&types.StateSignatureContent{
		StateRoot: input.StateRoot,
		EscrowId:  strconv.FormatUint(input.EscrowID, 10),
		Nonce:     input.Nonce,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal settlement signature content: %w", err)
	}
	return sigData, nil
}

// chainQuorum is the chain's DevshardQuorumFor: 2*groupSize/3 + 1 in integer arithmetic.
func chainQuorum(groupSize int) int { return 2*groupSize/3 + 1 }

// settlementFingerprint is a stable identity for a settlement payload: sha256 over the nonce, the state root, and the sorted (slot id, signature) pairs, each length-prefixed so the encoding is unambiguous. Two builds of the same settlement hash alike whatever order the signatures arrive in, letting the manager narrate a below-quorum payload once and refuse to re-broadcast a payload the chain already refused.
func settlementFingerprint(input chain.SettlementInput) string {
	h := sha256.New()
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.BigEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeBytes := func(b []byte) {
		writeU64(uint64(len(b)))
		h.Write(b)
	}

	writeU64(input.Nonce)
	writeBytes(input.StateRoot)
	sigs := slices.Clone(input.SlotSigs)
	slices.SortFunc(sigs, func(a, b chain.SettlementSlotSig) int { return cmp.Compare(a.SlotID, b.SlotID) })
	for _, s := range sigs {
		writeU64(s.SlotID)
		writeBytes(s.Signature)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// dropSetKey identifies the set of drops a screen narrated for one built payload: the payload's fingerprint plus the sorted dropped slot ids. The same built payload can drop a different set of signatures as warm-key grants change on chain, and a newly dropped signature is new news that must be logged; keying on the built payload alone would silence it.
func dropSetKey(builtFingerprint string, dropped []droppedSig) string {
	ids := make([]string, len(dropped))
	for i, drop := range dropped {
		ids[i] = strconv.FormatUint(drop.Slot, 10)
	}
	slices.Sort(ids)
	return builtFingerprint + "|" + strings.Join(ids, ",")
}

// isDeterministicSignatureRejection reports whether a chain raw log describes a settlement refusal that re-broadcasting the same payload cannot fix: a slot signature that recovered to the wrong address, or a quorum the payload cannot reach. Transient refusals -- sequence mismatch, mempool full, timeout -- do not match and keep the current retry.
func isDeterministicSignatureRejection(rawLog string) bool {
	return strings.Contains(rawLog, "signature for slot") || strings.Contains(rawLog, "insufficient quorum")
}

// fingerprintMemo is a mutex-guarded map from escrow id to the last settlement fingerprint recorded for it. It lets the manager narrate a below-quorum settlement once per payload and refuse to re-broadcast a payload the chain already refused, across concurrent settlement ticks. Like markSet it is safe as a zero value: the map is created on the first write.
type fingerprintMemo struct {
	mu   sync.Mutex
	seen map[string]string
}

// markChanged reports whether fingerprint is new for escrowID -- different from the last one recorded, or the first seen -- and records it.
func (m *fingerprintMemo) markChanged(escrowID, fingerprint string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = make(map[string]string)
	}
	if prev, ok := m.seen[escrowID]; ok && prev == fingerprint {
		return false
	}
	m.seen[escrowID] = fingerprint
	return true
}

// matches reports whether escrowID's last recorded fingerprint is fingerprint.
func (m *fingerprintMemo) matches(escrowID, fingerprint string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.seen[escrowID]
	return ok && prev == fingerprint
}

// remember records fingerprint as escrowID's last seen value.
func (m *fingerprintMemo) remember(escrowID, fingerprint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = make(map[string]string)
	}
	m.seen[escrowID] = fingerprint
}

// forget drops escrowID's recorded fingerprint, once its row is gone and no tick can ask for it again.
func (m *fingerprintMemo) forget(escrowID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.seen, escrowID)
}

// clearUnless forgets escrowID's recorded fingerprint unless it is fingerprint. A memo read with matches -- the refusal that stops a re-broadcast -- must not suppress a payload the gateway has not sent yet: once the escrow's signatures change, the remembered refusal is about a payload that no longer exists, and the new one deserves its trip to the chain.
func (m *fingerprintMemo) clearUnless(escrowID, fingerprint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if prev, ok := m.seen[escrowID]; ok && prev != fingerprint {
		delete(m.seen, escrowID)
	}
}
