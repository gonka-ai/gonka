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

// ErrSettlementUnsignable means the gateway will not broadcast this settlement: the signatures that remain fall short of the chain's quorum, or the chain already refused this exact payload and it stays suppressed until its fingerprint changes or the gateway restarts. See README.md, "Settlement and retirement".
var ErrSettlementUnsignable = errors.New("settlement not broadcast: slot signatures will not verify on chain")

var settlementSigVerifier = signing.NewSecp256k1Verifier()

var sigContentMarshal = proto.MarshalOptions{Deterministic: true}

type droppedSig struct {
	Slot      uint64
	Recovered string
	Expected  string
	Reason    dropReason
}

type screenResult struct {
	kept    []chain.SettlementSlotSig
	dropped []droppedSig
	quorum  int
}

func (r screenResult) belowQuorum() bool { return len(r.kept) < r.quorum }

func screenSlotSigs(ctx context.Context, input chain.SettlementInput, slots []string, verifier signing.Verifier, granted func(ctx context.Context, granter, grantee string) (bool, error)) (screenResult, error) {
	sigData, err := marshalSettlementSigContent(input)
	if err != nil {
		return screenResult{}, err
	}

	var (
		kept     []chain.SettlementSlotSig
		seenSlot = make(map[uint64]bool, len(input.SlotSigs))
		dropped  []droppedSig
		grantMem = make(map[[2]string]bool)
	)
	keep := func(sig chain.SettlementSlotSig) {
		seenSlot[sig.SlotID] = true
		kept = append(kept, sig)
	}
	for _, sig := range input.SlotSigs {
		if seenSlot[sig.SlotID] {
			dropped = append(dropped, droppedSig{Slot: sig.SlotID, Recovered: noAddress, Expected: noAddress, Reason: dropDuplicateSlot})
			continue
		}
		if sig.SlotID >= uint64(len(slots)) {
			dropped = append(dropped, droppedSig{Slot: sig.SlotID, Recovered: noAddress, Expected: noAddress, Reason: dropSlotOutOfRange})
			continue
		}

		owner := slots[sig.SlotID]
		recovered, err := verifier.RecoverAddress(sigData, sig.Signature)
		if err != nil {
			dropped = append(dropped, droppedSig{Slot: sig.SlotID, Recovered: noAddress, Expected: owner, Reason: dropUnrecoverable})
			continue
		}
		if recovered == owner {
			keep(sig)
			continue
		}

		pair := [2]string{owner, recovered}
		allowed, queried := grantMem[pair]
		if !queried {
			var grantErr error
			if allowed, grantErr = granted(ctx, owner, recovered); grantErr != nil {
				allowed = true
			}
			grantMem[pair] = allowed
		}
		if allowed {
			keep(sig)
			continue
		}
		dropped = append(dropped, droppedSig{Slot: sig.SlotID, Recovered: recovered, Expected: owner, Reason: dropNoLiveGrant})
	}

	return screenResult{kept: kept, dropped: dropped, quorum: chainQuorum(len(slots))}, nil
}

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

func chainQuorum(groupSize int) int { return 2*groupSize/3 + 1 }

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

func dropSetKey(builtFingerprint string, dropped []droppedSig) string {
	ids := make([]string, len(dropped))
	for i, drop := range dropped {
		ids[i] = strconv.FormatUint(drop.Slot, 10)
	}
	slices.Sort(ids)
	return builtFingerprint + "|" + strings.Join(ids, ",")
}

type fingerprintMemo struct {
	mu   sync.Mutex
	seen map[string]string
}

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

func (m *fingerprintMemo) matches(escrowID, fingerprint string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.seen[escrowID]
	return ok && prev == fingerprint
}

func (m *fingerprintMemo) remember(escrowID, fingerprint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = make(map[string]string)
	}
	m.seen[escrowID] = fingerprint
}

func (m *fingerprintMemo) forget(escrowID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.seen, escrowID)
}

func (m *fingerprintMemo) clearUnless(escrowID, fingerprint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if prev, ok := m.seen[escrowID]; ok && prev != fingerprint {
		delete(m.seen, escrowID)
	}
}
