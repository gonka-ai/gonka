package escrow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/store"
	"devshard/signing"
)

// newSlotSigners generates n independent signing keys, one per validator slot the way each slot's cold key would be.
func newSlotSigners(t *testing.T, n int) []*signing.Secp256k1Signer {
	t.Helper()
	signers := make([]*signing.Secp256k1Signer, n)
	for i := range signers {
		signers[i] = testSigner(t)
	}
	return signers
}

// signerAddresses returns the bech32 addresses behind signers, indexed by slot.
func signerAddresses(signers []*signing.Secp256k1Signer) []string {
	addresses := make([]string, len(signers))
	for i, signer := range signers {
		addresses[i] = signer.Address()
	}
	return addresses
}

// settlementSigData returns the bytes a slot signature over this payload is made over: the same deterministic content the chain recovers over when it verifies the settle.
func settlementSigData(t *testing.T, input chain.SettlementInput) []byte {
	t.Helper()
	sigData, err := marshalSettlementSigContent(input)
	require.NoError(t, err)
	return sigData
}

// signSlotSigs signs the payload's signature bytes with each signer in turn, emitting one signature per slot in the order given.
func signSlotSigs(t *testing.T, input chain.SettlementInput, signers ...*signing.Secp256k1Signer) []chain.SettlementSlotSig {
	t.Helper()
	sigData := settlementSigData(t, input)
	sigs := make([]chain.SettlementSlotSig, len(signers))
	for i, signer := range signers {
		sig, err := signer.Sign(sigData)
		require.NoError(t, err)
		sigs[i] = chain.SettlementSlotSig{SlotID: uint64(i), Signature: sig}
	}
	return sigs
}

// newSettleRecord seeds one active devshard row for the given escrow id.
func newSettleRecord(t *testing.T, testStore *fakeStore, escrowID string) store.DevshardRecord {
	t.Helper()
	record := store.DevshardRecord{EscrowID: escrowID, PrivateKeyEnv: "MODEL_A_KEY", Model: "model-a", Active: true}
	testStore.devshards[record.EscrowID] = record
	return record
}

// Test flow:
//  1. Build a four-slot escrow owned by four generated keys; three slots sign the settlement's signature bytes with their own owner key and the fourth slot's signature comes from an unrelated key, the way a revoked warm key's signature would.
//  2. Configure a fake chain that rejects, exactly as the real chain does, any payload carrying a signature that recovers to an address other than its slot's owner, and commits an otherwise valid payload. The grant oracle answers that nothing is delegated to the wrong key.
//  3. Call settle with a recording narrator, then call it again as the next tick would.
//  4. Assert the first tick broadcast once, carrying the three owner-signed signatures and not the wrong-key one, and that the chain committed it.
//  5. Assert the second tick broadcast nothing more: the escrow reconciled against the committed tx instead of spending another fee.
//  6. Assert the warm-key grant query happened exactly once, for the (owner, wrong key) pair.
//  7. Assert the gateway logged the dropped signature exactly once, carrying the slot, the recovered wrong-key address, the expected owner address and the reason.
func TestSettleDropsTheWrongKeySignatureAndBroadcastsOnce(t *testing.T) {
	ownerSigners := newSlotSigners(t, 4)
	wrongKey := testSigner(t)
	owners := signerAddresses(ownerSigners)

	input := chain.SettlementInput{EscrowID: 42, StateRoot: []byte("state-root"), Nonce: 7}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], ownerSigners[1], ownerSigners[2], wrongKey)

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "42")
	settlementSource := &fakeSettlementSource{buildInput: input}

	var (
		broadcasts   []chain.SettlementInput
		grantQueries []string
	)
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "42", Slots: owners}, true, nil
		},
		warmKeyGrantedFn: func(_ context.Context, granter, grantee string) (bool, error) {
			grantQueries = append(grantQueries, granter+"->"+grantee)
			return false, nil // the wrong key's warm grant is revoked: nothing is delegated.
		},
		txCommittedFn: func(string) (bool, error) { return true, nil },
		settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
			broadcasts = append(broadcasts, in)
			for _, sig := range in.SlotSigs {
				recovered, err := settlementSigVerifier.RecoverAddress(settlementSigData(t, in), sig.Signature)
				if err != nil || recovered != owners[sig.SlotID] {
					return chain.SettleEscrowResult{}, &chain.TxFailureError{
						TxHash:    "SETTLE-TX",
						Code:      5,
						Codespace: "sdk",
						RawLog:    fmt.Sprintf("signature for slot %d recovered %s, expected %s", sig.SlotID, recovered, owners[sig.SlotID]),
					}
				}
			}
			return chain.SettleEscrowResult{EscrowID: in.EscrowID, TxHash: "SETTLE-TX"}, nil
		},
	}

	narrator := &recordingLifecycleNarrator{}
	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	if _, err := m.settle(context.Background(), record, false); err != nil {
		t.Fatalf("settle() on the first tick = %v, want nil (the wrong-key signature should be dropped before the broadcast)", err)
	}
	if _, err := m.settle(context.Background(), record, false); err != nil {
		t.Fatalf("settle() on the second tick = %v, want nil (reconciled against the committed tx)", err)
	}

	if len(broadcasts) != 1 {
		t.Fatalf("SettleEscrow received %d payloads, want exactly 1", len(broadcasts))
	}
	sent := broadcasts[0]
	if len(sent.SlotSigs) != 3 {
		t.Fatalf("the broadcast carried %d slot signatures, want 3 (the wrong-key one dropped)", len(sent.SlotSigs))
	}
	for _, sig := range sent.SlotSigs {
		if sig.SlotID == 3 {
			t.Fatal("the broadcast carried a signature for slot 3, the slot whose warm grant is revoked")
		}
		recovered, err := settlementSigVerifier.RecoverAddress(settlementSigData(t, sent), sig.Signature)
		require.NoError(t, err)
		require.Equal(t, owners[sig.SlotID], recovered, "the broadcast's signature for slot %d does not recover to the slot owner", sig.SlotID)
	}
	if want := []string{owners[3] + "->" + wrongKey.Address()}; !slices.Equal(grantQueries, want) {
		t.Fatalf("warm key grant queries = %v, want exactly one for the dropped slot's (owner, recovered) pair %v", grantQueries, want)
	}
	var dropped []string
	for _, line := range narrator.recorded() {
		if strings.Contains(line, "dropped slot 3 of 42") {
			dropped = append(dropped, line)
		}
	}
	if len(dropped) != 1 {
		t.Fatalf("logged %d lines for the dropped slot 3 signature, want 1: %v", len(dropped), narrator.recorded())
	}
	require.Contains(t, dropped[0], wrongKey.Address(), "the drop line carries the recovered address")
	require.Contains(t, dropped[0], owners[3], "the drop line carries the expected owner address")
	require.Contains(t, dropped[0], "no live warm-key grant", "the drop line carries the reason")
}

// Test flow:
//  1. Build a five-slot escrow: three slots carry owner signatures, the fourth slot carries a signature from a key whose warm grant the chain answers not-found -- the (false, nil) the chain's WarmKeyGranted now maps from its own authz answer -- and the fifth carries a signature from a key whose grant query fails with an error.
//  2. Configure the fake chain to accept whatever the screen broadcasts.
//  3. Call settle with a recording narrator.
//  4. Assert the broadcast carried the three owner signatures and the signature whose grant answer was unreadable, and not the revoked one: the not-found answer drops, the failed query fails open.
//  5. Assert the warm-key grant query happened once per stray pair, and that the gateway logged the revoked signature's drop exactly once, carrying the slot, both addresses and the reason.
func TestSettleDropsTheNotFoundGrantSignatureAndKeepsTheUnreadableOne(t *testing.T) {
	ownerSigners := newSlotSigners(t, 5)
	owners := signerAddresses(ownerSigners)
	revoked := testSigner(t)
	unreadable := testSigner(t)

	input := chain.SettlementInput{EscrowID: 44, StateRoot: []byte("state-root"), Nonce: 9}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], ownerSigners[1], ownerSigners[2])
	revokedSig, err := revoked.Sign(settlementSigData(t, input))
	require.NoError(t, err)
	unreadableSig, err := unreadable.Sign(settlementSigData(t, input))
	require.NoError(t, err)
	input.SlotSigs = append(input.SlotSigs,
		chain.SettlementSlotSig{SlotID: 3, Signature: revokedSig},
		chain.SettlementSlotSig{SlotID: 4, Signature: unreadableSig},
	)

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "44")
	settlementSource := &fakeSettlementSource{buildInput: input}

	var (
		broadcasts   []chain.SettlementInput
		grantQueries []string
	)
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "44", Slots: owners}, true, nil
		},
		warmKeyGrantedFn: func(_ context.Context, granter, grantee string) (bool, error) {
			grantQueries = append(grantQueries, granter+"->"+grantee)
			switch grantee {
			case revoked.Address():
				return false, nil
			case unreadable.Address():
				return false, errors.New("chain unreachable")
			}
			return false, nil
		},
		txCommittedFn: func(string) (bool, error) { return true, nil },
		settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
			broadcasts = append(broadcasts, in)
			return chain.SettleEscrowResult{EscrowID: in.EscrowID, TxHash: "SETTLE-TX"}, nil
		},
	}

	narrator := &recordingLifecycleNarrator{}
	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	if _, err := m.settle(context.Background(), record, false); err != nil {
		t.Fatalf("settle() = %v, want nil (the not-found grant answer drops one signature, the failed query keeps the other)", err)
	}

	if len(broadcasts) != 1 {
		t.Fatalf("SettleEscrow received %d payloads, want exactly 1", len(broadcasts))
	}
	sent := broadcasts[0]
	bySlot := make(map[uint64][]byte, len(sent.SlotSigs))
	for _, sig := range sent.SlotSigs {
		bySlot[sig.SlotID] = sig.Signature
	}
	if _, ok := bySlot[3]; ok {
		t.Fatal("the broadcast carried a signature for slot 3, whose warm grant the chain answered not-found: the screen must drop it instead of failing open")
	}
	require.Equal(t, unreadableSig, bySlot[4], "the signature whose grant query failed is kept: a failed query is not the chain refusing the signature")
	for _, slot := range []uint64{0, 1, 2} {
		recovered, err := settlementSigVerifier.RecoverAddress(settlementSigData(t, sent), bySlot[slot])
		require.NoError(t, err)
		require.Equal(t, owners[slot], recovered, "the broadcast's signature for slot %d does not recover to the slot owner", slot)
	}
	if want := []string{owners[3] + "->" + revoked.Address(), owners[4] + "->" + unreadable.Address()}; !slices.Equal(grantQueries, want) {
		t.Fatalf("warm key grant queries = %v, want exactly the two stray pairs in input order %v", grantQueries, want)
	}
	var dropped []string
	for _, line := range narrator.recorded() {
		if strings.Contains(line, "dropped slot 3 of 44") {
			dropped = append(dropped, line)
		}
	}
	if len(dropped) != 1 {
		t.Fatalf("logged %d lines for the dropped slot 3 signature, want 1: %v", len(dropped), narrator.recorded())
	}
	require.Contains(t, dropped[0], revoked.Address(), "the drop line carries the recovered address")
	require.Contains(t, dropped[0], owners[3], "the drop line carries the expected owner address")
	require.Contains(t, dropped[0], "no live warm-key grant", "the drop line carries the reason")
}

// Test flow:
//  1. Build a three-slot escrow whose settlement carries one owner-signed signature, one signature from an unrelated key with no live grant, and one of unrecoverable garbage bytes, so what verifies falls short of the chain's quorum.
//  2. Configure the fake chain's settle to fail the test if it is ever called: the payload can never reach the chain.
//  3. Call settle on two successive ticks with a recording narrator.
//  4. Assert both calls return an error wrapping ErrSettlementUnsignable and nothing was broadcast.
//  5. Assert the escrow was narrated unsignable exactly once: the same payload is not re-narrated on every tick.
//  6. Assert each dropped signature was narrated exactly once, carrying the slot, the recovered and expected addresses and the reason: the same payload is re-screened every tick and the same drops are not new news every time.
func TestBelowQuorumSettlementIsRefusedAndNarratedOnce(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)
	stray := testSigner(t)

	input := chain.SettlementInput{EscrowID: 43, StateRoot: []byte("state-root"), Nonce: 11}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], stray)
	input.SlotSigs = append(input.SlotSigs, chain.SettlementSlotSig{SlotID: 2, Signature: []byte("garbage-bytes")})

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "43")
	settlementSource := &fakeSettlementSource{buildInput: input}
	narrator := &recordingLifecycleNarrator{}
	txClient := &fakeTxClient{
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "43", Slots: owners}, true, nil
		},
		warmKeyGrantedFn: func(context.Context, string, string) (bool, error) { return false, nil },
		settleEscrowFn: func(context.Context, *signing.Secp256k1Signer, chain.SettlementInput) (chain.SettleEscrowResult, error) {
			t.Fatal("SettleEscrow called for a payload short of the chain's quorum")
			return chain.SettleEscrowResult{}, nil
		},
	}

	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	for tick := range 2 {
		_, err := m.settle(context.Background(), record, false)
		if !errors.Is(err, ErrSettlementUnsignable) {
			t.Fatalf("settle() on tick %d = %v, want ErrSettlementUnsignable", tick+1, err)
		}
	}

	var unsignable []string
	for _, line := range narrator.recorded() {
		if strings.Contains(line, "unsignable 43") {
			unsignable = append(unsignable, line)
		}
	}
	if len(unsignable) != 1 {
		t.Fatalf("narrated %d unsignable lines, want 1 (a payload that stays unsignable is narrated once, not every tick): %v", len(unsignable), narrator.recorded())
	}
	require.Equal(t, "unsignable 43 nonce 11: 1 of 3 slot signatures verify on chain; quorum needs 3", unsignable[0])
	var dropped []string
	for _, line := range narrator.recorded() {
		if strings.Contains(line, "dropped slot") {
			dropped = append(dropped, line)
		}
	}
	require.Equal(t, []string{
		fmt.Sprintf("dropped slot 1 of 43: recovered %s expected %s: no live warm-key grant", stray.Address(), owners[1]),
		"dropped slot 2 of 43: recovered  expected " + owners[2] + ": signature does not recover",
	}, dropped, "each dropped signature is logged once with its slot, recovered address, expected address and reason; the unrecoverable signature recovered to nothing")
}

// Test flow:
//  1. Build a two-slot escrow whose second slot is signed by the owner's warm key, with the warm key's grant initially revoked on chain, so the settlement falls one signature short of the chain's quorum and the first tick refuses to broadcast.
//  2. In the "restored grant" case, re-delegate the warm key on chain, then settle again.
//  3. In the "fresh signature" case, replace the settlement with one freshly signed by the slot owner, then settle again.
//  4. Assert both cases broadcast nothing on the refused tick and exactly one payload on the recovered tick, carrying the signatures that now verify.
func TestUnsignableSettlementBroadcastsOnceThePayloadCanVerify(t *testing.T) {
	t.Run("a restored warm key grant settles the same payload", func(t *testing.T) {
		ownerSigners := newSlotSigners(t, 2)
		owners := signerAddresses(ownerSigners)
		warm := testSigner(t)

		input := chain.SettlementInput{EscrowID: 44, StateRoot: []byte("state-root"), Nonce: 5}
		input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], warm)

		testStore := newFakeStore()
		record := newSettleRecord(t, testStore, "44")
		settlementSource := &fakeSettlementSource{buildInput: input}
		granted := false
		var broadcasts []chain.SettlementInput
		txClient := &fakeTxClient{
			settleTxHash: "SETTLE-TX",
			getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
				return chain.EscrowInfo{EscrowID: "44", Slots: owners}, true, nil
			},
			warmKeyGrantedFn: func(_ context.Context, _, grantee string) (bool, error) {
				return granted && grantee == warm.Address(), nil
			},
			settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
				broadcasts = append(broadcasts, in)
				return chain.SettleEscrowResult{EscrowID: in.EscrowID, TxHash: "SETTLE-TX"}, nil
			},
		}
		m := &Manager{
			narrator:         silentNarrator{},
			tx:               txClient,
			store:            testStore,
			signer:           &fakeSignerSource{signer: testSigner(t)},
			settlementSource: settlementSource,
		}

		if _, err := m.settle(context.Background(), record, false); !errors.Is(err, ErrSettlementUnsignable) {
			t.Fatalf("settle() before the grant is restored = %v, want ErrSettlementUnsignable", err)
		}
		if len(broadcasts) != 0 {
			t.Fatalf("broadcast %d payloads before the grant is restored, want 0", len(broadcasts))
		}

		granted = true
		if _, err := m.settle(context.Background(), record, false); err != nil {
			t.Fatalf("settle() after the grant is restored = %v, want nil", err)
		}
		if len(broadcasts) != 1 {
			t.Fatalf("broadcast %d payloads after the grant is restored, want exactly 1", len(broadcasts))
		}
		require.Len(t, broadcasts[0].SlotSigs, 2, "the restored grant should let both signatures through")
	})

	t.Run("a freshly signed payload settles", func(t *testing.T) {
		ownerSigners := newSlotSigners(t, 2)
		owners := signerAddresses(ownerSigners)
		stray := testSigner(t)

		input := chain.SettlementInput{EscrowID: 45, StateRoot: []byte("state-root"), Nonce: 6}
		input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], stray)

		testStore := newFakeStore()
		record := newSettleRecord(t, testStore, "45")
		settlementSource := &fakeSettlementSource{buildInput: input}
		var broadcasts []chain.SettlementInput
		txClient := &fakeTxClient{
			settleTxHash: "SETTLE-TX",
			getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
				return chain.EscrowInfo{EscrowID: "45", Slots: owners}, true, nil
			},
			warmKeyGrantedFn: func(context.Context, string, string) (bool, error) { return false, nil },
			settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
				broadcasts = append(broadcasts, in)
				return chain.SettleEscrowResult{EscrowID: in.EscrowID, TxHash: "SETTLE-TX"}, nil
			},
		}
		m := &Manager{
			narrator:         silentNarrator{},
			tx:               txClient,
			store:            testStore,
			signer:           &fakeSignerSource{signer: testSigner(t)},
			settlementSource: settlementSource,
		}

		if _, err := m.settle(context.Background(), record, false); !errors.Is(err, ErrSettlementUnsignable) {
			t.Fatalf("settle() with the stray signature = %v, want ErrSettlementUnsignable", err)
		}
		if len(broadcasts) != 0 {
			t.Fatalf("broadcast %d payloads with the stray signature, want 0", len(broadcasts))
		}

		fresh := chain.SettlementInput{EscrowID: 45, StateRoot: []byte("state-root"), Nonce: 6}
		fresh.SlotSigs = signSlotSigs(t, fresh, ownerSigners[0], ownerSigners[1])
		settlementSource.buildInput = fresh

		if _, err := m.settle(context.Background(), record, false); err != nil {
			t.Fatalf("settle() with the fresh signature = %v, want nil", err)
		}
		if len(broadcasts) != 1 {
			t.Fatalf("broadcast %d payloads after the fresh signature, want exactly 1", len(broadcasts))
		}
		require.Len(t, broadcasts[0].SlotSigs, 2, "the fresh payload carries both owner signatures")
	})
}

// Test flow:
//  1. Build a twelve-slot escrow whose slots 3, 4 and 5 belong to the same validator; slots 0-2 and 6-11 sign with their own owner key, and slots 3, 4 and 5 carry signatures from that validator's two warm keys, neither of which holds a live grant.
//  2. The nine remaining signatures meet the chain's quorum for twelve slots (2*12/3+1 = 9), so the settlement should still broadcast despite the three drops.
//  3. Call settle once; the grant oracle answers every queried pair with "nothing delegated".
//  4. Assert the broadcast carries exactly the nine owner-signed signatures and none of the warm-key ones.
//  5. Assert the grant oracle was consulted once per (owner, recovered) pair, not once per owner: the one validator behind all three drops holds two distinct warm keys, so it is asked twice, and the two signatures recovering to the same warm key share a single query -- the memo keys on the pair.
func TestWarmKeyGrantLookupHappensOncePerOwnerGranteePair(t *testing.T) {
	slotSigners := newSlotSigners(t, 12)
	warmA, warmB := testSigner(t), testSigner(t)
	owners := signerAddresses(slotSigners)
	validator := slotSigners[3].Address()
	owners[3], owners[4], owners[5] = validator, validator, validator // slots 3, 4, 5: one validator, three slots.

	input := chain.SettlementInput{EscrowID: 51, StateRoot: []byte("state-root"), Nonce: 15}
	input.SlotSigs = signSlotSigs(t, input,
		slotSigners[0], slotSigners[1], slotSigners[2], warmA, warmA, warmB,
		slotSigners[6], slotSigners[7], slotSigners[8], slotSigners[9], slotSigners[10], slotSigners[11])

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "51")
	settlementSource := &fakeSettlementSource{buildInput: input}
	var (
		broadcasts   []chain.SettlementInput
		grantQueries []string
	)
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "51", Slots: owners}, true, nil
		},
		warmKeyGrantedFn: func(_ context.Context, granter, grantee string) (bool, error) {
			grantQueries = append(grantQueries, granter+"->"+grantee)
			return false, nil // neither of the validator's warm keys holds a live grant.
		},
		settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
			broadcasts = append(broadcasts, in)
			return chain.SettleEscrowResult{EscrowID: in.EscrowID, TxHash: "SETTLE-TX"}, nil
		},
	}
	m := &Manager{
		narrator:         silentNarrator{},
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	if _, err := m.settle(context.Background(), record, false); err != nil {
		t.Fatalf("settle() = %v, want nil (nine valid signatures meet the quorum for twelve slots)", err)
	}
	if len(broadcasts) != 1 {
		t.Fatalf("broadcast %d payloads, want exactly 1", len(broadcasts))
	}
	sent := broadcasts[0]
	gotSlots := make([]uint64, len(sent.SlotSigs))
	for i, sig := range sent.SlotSigs {
		gotSlots[i] = sig.SlotID
	}
	if want := []uint64{0, 1, 2, 6, 7, 8, 9, 10, 11}; !slices.Equal(gotSlots, want) {
		t.Fatalf("broadcast slot ids = %v, want %v (all three warm-key signatures dropped)", gotSlots, want)
	}
	want := []string{validator + "->" + warmA.Address(), validator + "->" + warmB.Address()}
	if !slices.Equal(grantQueries, want) {
		t.Fatalf("warm key grant queries = %v, want one per distinct (owner, recovered) pair %v: asked per owner would ask once, asked per signature would ask three times", grantQueries, want)
	}
}

// Test flow:
//  1. Build a three-slot escrow whose settlement carries three valid owner signatures, so the gateway's screen lets it through.
//  2. Configure the chain to commit with the deterministic signature failure: the grant expired between the gateway's read and the chain's execution, the one divergence the screen cannot see.
//  3. Call settle on three ticks.
//  4. Assert the first tick returns the chain's *chain.TxFailureError, and the second and third refuse to re-broadcast with ErrSettlementUnsignable: SettleEscrow was called exactly once across all three ticks.
//  5. Assert the gateway narrated exactly once that it stopped retrying the refused payload, so a parked escrow is not silent about why it is not settling.
func TestDeterministicChainRefusalIsNotReBroadcast(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)

	input := chain.SettlementInput{EscrowID: 47, StateRoot: []byte("state-root"), Nonce: 9}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], ownerSigners[1], ownerSigners[2])

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "47")
	settlementSource := &fakeSettlementSource{buildInput: input}
	settleCalls := 0
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "47", Slots: owners}, true, nil
		},
		txCommittedFn: func(string) (bool, error) { return false, nil }, // committed but failed: the tx hash clears for a retry.
		settleEscrowFn: func(context.Context, *signing.Secp256k1Signer, chain.SettlementInput) (chain.SettleEscrowResult, error) {
			settleCalls++
			return chain.SettleEscrowResult{}, &chain.TxFailureError{
				TxHash:    "SETTLE-TX",
				Code:      5,
				Codespace: "sdk",
				RawLog:    "signature for slot 2 recovered gonka1stray, expected " + owners[2],
			}
		},
	}
	narrator := &recordingLifecycleNarrator{}
	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	_, err := m.settle(context.Background(), record, false)
	var txFail *chain.TxFailureError
	if !errors.As(err, &txFail) {
		t.Fatalf("settle() on the first tick = %v, want the chain's *chain.TxFailureError", err)
	}
	_, err = m.settle(context.Background(), record, false)
	if !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the second tick = %v, want ErrSettlementUnsignable (the refused payload must not be re-broadcast)", err)
	}
	_, err = m.settle(context.Background(), record, false)
	if !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the third tick = %v, want ErrSettlementUnsignable (the refusal persists while the payload is unchanged)", err)
	}
	if settleCalls != 1 {
		t.Fatalf("SettleEscrow was called %d times, want 1: the deterministically refused payload was re-broadcast", settleCalls)
	}
	var refused []string
	for _, line := range narrator.recorded() {
		if strings.Contains(line, "chain refused this settlement payload") {
			refused = append(refused, line)
		}
	}
	if len(refused) != 1 {
		t.Fatalf("narrated %d lines about the chain refusing the payload, want 1 (a payload the chain refused is narrated once, not every tick): %v", len(refused), narrator.recorded())
	}
	require.Contains(t, refused[0], "unsignable 47", "the refusal line names the escrow")
}

// Test flow:
//  1. Build the same three-slot escrow and manager as the deterministic-refusal test, but configure the chain to commit with a transient failure: an account sequence mismatch.
//  2. Call settle on two ticks.
//  3. Assert both ticks attempt the broadcast: a transient refusal keeps the current retry, so SettleEscrow was called twice and neither error is ErrSettlementUnsignable.
func TestTransientChainRefusalKeepsRetrying(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)

	input := chain.SettlementInput{EscrowID: 48, StateRoot: []byte("state-root"), Nonce: 10}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], ownerSigners[1], ownerSigners[2])

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "48")
	settlementSource := &fakeSettlementSource{buildInput: input}
	settleCalls := 0
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "48", Slots: owners}, true, nil
		},
		txCommittedFn: func(string) (bool, error) { return false, nil },
		settleEscrowFn: func(context.Context, *signing.Secp256k1Signer, chain.SettlementInput) (chain.SettleEscrowResult, error) {
			settleCalls++
			return chain.SettleEscrowResult{}, &chain.TxFailureError{
				TxHash:    "SETTLE-TX",
				Code:      5,
				Codespace: "sdk",
				RawLog:    "account sequence mismatch: got 12, want 13",
			}
		},
	}
	m := &Manager{
		narrator:         silentNarrator{},
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	_, err := m.settle(context.Background(), record, false)
	var txFail *chain.TxFailureError
	if !errors.As(err, &txFail) {
		t.Fatalf("settle() on the first tick = %v, want the chain's *chain.TxFailureError", err)
	}
	_, err = m.settle(context.Background(), record, false)
	if errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the second tick = %v, want a retry: a transient refusal must keep the current retry behavior", err)
	}
	if settleCalls != 2 {
		t.Fatalf("SettleEscrow was called %d times, want 2: the transient refusal must be retried", settleCalls)
	}
}

// Test flow:
//  1. Build a three-slot escrow whose slots 0 and 1 belong to one validator and are signed by that validator's warm key, and whose slot 2 is signed by its own owner key, with the grant oracle erroring on every query.
//  2. The screen fails open: a failed grant query is not the chain's answer, so the warm-key signatures are kept and the payload is broadcast -- the chain decides whether the signature passes or is refused, and the deterministic-refusal backstop stops any re-broadcast of a refused payload.
//  3. Call settle once.
//  4. Assert the call succeeds and broadcasts exactly once carrying all three signatures, and narrates nothing unsignable.
//  5. Assert the grant oracle was asked once and not once per warm-key slot: the fail-open answer is memoized for the (owner, recovered) pair, so one validator signing many slots does not cost a failing query each.
func TestGrantLookupFailureFailsOpenAndTheChainDecides(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)
	warm := testSigner(t)
	validator := ownerSigners[0].Address()
	owners[0], owners[1] = validator, validator // slots 0 and 1: one validator, one warm key signing both slots.

	input := chain.SettlementInput{EscrowID: 49, StateRoot: []byte("state-root"), Nonce: 13}
	input.SlotSigs = signSlotSigs(t, input, warm, warm, ownerSigners[2])

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "49")
	settlementSource := &fakeSettlementSource{buildInput: input}
	var (
		broadcasts   []chain.SettlementInput
		grantQueries []string
	)
	narrator := &recordingLifecycleNarrator{}
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "49", Slots: owners}, true, nil
		},
		warmKeyGrantedFn: func(_ context.Context, granter, grantee string) (bool, error) {
			grantQueries = append(grantQueries, granter+"->"+grantee)
			return false, errors.New("chain unreachable") // the grant oracle cannot answer.
		},
		settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
			broadcasts = append(broadcasts, in)
			return chain.SettleEscrowResult{EscrowID: in.EscrowID, TxHash: "SETTLE-TX"}, nil
		},
	}
	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	if _, err := m.settle(context.Background(), record, false); err != nil {
		t.Fatalf("settle() with the grant oracle erroring = %v, want nil (the screen fails open and lets the chain decide)", err)
	}
	if len(broadcasts) != 1 {
		t.Fatalf("broadcast %d payloads with the grant oracle erroring, want 1: an unreadable grant keeps the signature, it does not withhold the payload", len(broadcasts))
	}
	require.Len(t, broadcasts[0].SlotSigs, 3, "both warm-key signatures are kept when their grant cannot be read")
	if want := []string{validator + "->" + warm.Address()}; !slices.Equal(grantQueries, want) {
		t.Fatalf("warm key grant queries = %v, want %v: the fail-open answer is memoized per (owner, recovered) pair, so the second slot signed by the same warm key is kept without a second failing query", grantQueries, want)
	}
	for _, line := range narrator.recorded() {
		require.NotContains(t, line, "unsignable", "a grant lookup failure fails open, it is not an unsignable settlement")
	}
}

// Test flow:
//  1. Build a three-slot escrow whose settlement carries three valid owner signatures, so the gateway's screen lets it through.
//  2. Configure the chain to refuse the nonce-9 payload with the deterministic signature failure and to accept anything else.
//  3. Call settle twice on the refused payload: the first tick returns the chain's error and the refusal is remembered, the second refuses to re-broadcast.
//  4. Replace the settlement with a freshly signed payload (a new nonce) and call settle again.
//  5. Assert the new payload broadcasts exactly once: a refusal remembered for one payload must not suppress a different payload. The refusal of the old payload was narrated exactly once, and only for that payload.
func TestChainRefusalDoesNotSuppressANewPayload(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)

	input := chain.SettlementInput{EscrowID: 52, StateRoot: []byte("state-root"), Nonce: 9}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], ownerSigners[1], ownerSigners[2])

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "52")
	settlementSource := &fakeSettlementSource{buildInput: input}
	var broadcasts []chain.SettlementInput
	narrator := &recordingLifecycleNarrator{}
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "52", Slots: owners}, true, nil
		},
		txCommittedFn: func(string) (bool, error) { return false, nil }, // committed but failed: the tx hash clears for a retry.
		settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
			broadcasts = append(broadcasts, in)
			if in.Nonce == 9 {
				return chain.SettleEscrowResult{}, &chain.TxFailureError{
					TxHash:    "SETTLE-TX",
					Code:      5,
					Codespace: "sdk",
					RawLog:    "signature for slot 2 recovered gonka1stray, expected " + owners[2],
				}
			}
			return chain.SettleEscrowResult{EscrowID: in.EscrowID, TxHash: "SETTLE-TX"}, nil
		},
	}
	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	_, err := m.settle(context.Background(), record, false)
	var txFail *chain.TxFailureError
	if !errors.As(err, &txFail) {
		t.Fatalf("settle() on the first tick = %v, want the chain's *chain.TxFailureError", err)
	}
	if _, err = m.settle(context.Background(), record, false); !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the second tick = %v, want ErrSettlementUnsignable (the refused payload must not be re-broadcast)", err)
	}
	if len(broadcasts) != 1 {
		t.Fatalf("broadcast %d payloads before the fresh signature, want 1", len(broadcasts))
	}

	fresh := chain.SettlementInput{EscrowID: 52, StateRoot: []byte("state-root"), Nonce: 10}
	fresh.SlotSigs = signSlotSigs(t, fresh, ownerSigners[0], ownerSigners[1], ownerSigners[2])
	settlementSource.buildInput = fresh

	if _, err = m.settle(context.Background(), record, false); err != nil {
		t.Fatalf("settle() with the fresh payload = %v, want nil (the old payload's refusal must not suppress a new payload)", err)
	}
	if len(broadcasts) != 2 {
		t.Fatalf("broadcast %d payloads after the fresh signature, want exactly 2", len(broadcasts))
	}
	require.Equal(t, uint64(10), broadcasts[1].Nonce, "the second broadcast carries the fresh payload")
	var refused []string
	for _, line := range narrator.recorded() {
		if strings.Contains(line, "chain refused this settlement payload") {
			refused = append(refused, line)
		}
	}
	if len(refused) != 1 {
		t.Fatalf("narrated %d lines about the chain refusing the payload, want 1 (only the refused payload is narrated, once): %v", len(refused), narrator.recorded())
	}
}

// Test flow:
//  1. Build a three-slot escrow whose settlement carries three valid owner signatures, and configure the chain to refuse every payload with the deterministic signature failure.
//  2. Call settle twice on the nonce-9 payload: the first tick broadcasts and the chain refuses it, the second refuses to re-broadcast and narrates the refusal once.
//  3. Swap the settlement to a freshly signed nonce-10 payload and settle: the changed signatures clear the refusal, and the new payload broadcasts and is refused too.
//  4. Swap back to the nonce-9 payload and settle twice: it broadcasts again, is refused, and the gateway stops retrying it again.
//  5. Assert the refusal line appears exactly twice, once per refusal of the nonce-9 payload: the first refusal was cleared when the signatures changed, so the second is new news, and a narration memo that outlives the refusal it narrated would park the escrow silently.
func TestChainRefusalIsNarratedAgainWhenTheRefusedPayloadReturns(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)

	input := chain.SettlementInput{EscrowID: 53, StateRoot: []byte("state-root"), Nonce: 9}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], ownerSigners[1], ownerSigners[2])

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "53")
	settlementSource := &fakeSettlementSource{buildInput: input}
	var broadcasts []chain.SettlementInput
	narrator := &recordingLifecycleNarrator{}
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "53", Slots: owners}, true, nil
		},
		txCommittedFn: func(string) (bool, error) { return false, nil }, // committed but failed: the tx hash clears for a retry.
		settleEscrowFn: func(_ context.Context, _ *signing.Secp256k1Signer, in chain.SettlementInput) (chain.SettleEscrowResult, error) {
			broadcasts = append(broadcasts, in)
			return chain.SettleEscrowResult{}, &chain.TxFailureError{
				TxHash:    "SETTLE-TX",
				Code:      5,
				Codespace: "sdk",
				RawLog:    "signature for slot 2 recovered gonka1stray, expected " + owners[2],
			}
		},
	}
	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	if _, err := m.settle(context.Background(), record, false); err == nil {
		t.Fatal("settle() on the first tick = nil, want the chain's refusal")
	}
	if _, err := m.settle(context.Background(), record, false); !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the second tick = %v, want ErrSettlementUnsignable (the refused payload must not be re-broadcast)", err)
	}

	fresh := chain.SettlementInput{EscrowID: 53, StateRoot: []byte("state-root"), Nonce: 10}
	fresh.SlotSigs = signSlotSigs(t, fresh, ownerSigners[0], ownerSigners[1], ownerSigners[2])
	settlementSource.buildInput = fresh
	if _, err := m.settle(context.Background(), record, false); err == nil {
		t.Fatal("settle() with the fresh payload = nil, want the chain's refusal")
	}

	settlementSource.buildInput = input
	if _, err := m.settle(context.Background(), record, false); err == nil {
		t.Fatal("settle() with the returned payload = nil, want the chain's refusal")
	}
	if _, err := m.settle(context.Background(), record, false); !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() after the returned payload was refused = %v, want ErrSettlementUnsignable (the gateway must stop retrying it)", err)
	}

	if len(broadcasts) != 3 {
		t.Fatalf("broadcast %d payloads, want 3: the refused payload, the fresh one, and the refused one again", len(broadcasts))
	}
	var refused []string
	for _, line := range narrator.recorded() {
		if strings.Contains(line, "chain refused this settlement payload") {
			refused = append(refused, line)
		}
	}
	if len(refused) != 2 {
		t.Fatalf("narrated %d lines about the chain refusing the payload, want 2: the second refusal of the nonce-9 payload is new news after the signatures changed and back, and a narration memo that outlives the refusal it narrated would park the escrow silently: %v", len(refused), narrator.recorded())
	}
}

// Test flow:
//  1. Build a four-slot escrow (quorum 3) whose settlement carries a signature for slot 0 from its owner, a signature for slot 1 from the owner's warm key, and a signature for slot 2 from an unrelated key with no grant; slot 3 carries no signature, so the payload is one signature short of quorum while the warm key's grant is live.
//  2. The grant oracle answers "granted" for the warm key on the first tick and "revoked" afterwards; the same built payload screens both times, and the fake chain fails the test if it is ever called: nothing can reach quorum.
//  3. Call settle twice.
//  4. Assert both ticks return ErrSettlementUnsignable and nothing was broadcast.
//  5. Assert the first tick logged the drop of slot 2, the wrong-key signature, and the second tick logged the drop of slot 1 as well: the built payload did not change, but the revoked grant made the screen drop one more signature, and a newly dropped signature is new news that must reach the log.
func TestNewlyDroppedSignatureIsLoggedWhenTheGrantIsRevoked(t *testing.T) {
	ownerSigners := newSlotSigners(t, 4)
	owners := signerAddresses(ownerSigners)
	warmKey := testSigner(t)
	stray := testSigner(t)

	input := chain.SettlementInput{EscrowID: 54, StateRoot: []byte("state-root"), Nonce: 12}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], warmKey, stray)

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "54")
	settlementSource := &fakeSettlementSource{buildInput: input}
	grantLive := true
	narrator := &recordingLifecycleNarrator{}
	txClient := &fakeTxClient{
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "54", Slots: owners}, true, nil
		},
		warmKeyGrantedFn: func(_ context.Context, granter, grantee string) (bool, error) {
			if granter == owners[1] && grantee == warmKey.Address() {
				return grantLive, nil
			}
			return false, nil // the stray key's grant never exists.
		},
		settleEscrowFn: func(context.Context, *signing.Secp256k1Signer, chain.SettlementInput) (chain.SettleEscrowResult, error) {
			t.Fatal("SettleEscrow called for a payload short of the chain's quorum")
			return chain.SettleEscrowResult{}, nil
		},
	}
	m := &Manager{
		narrator:         narrator,
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: settlementSource,
	}

	if _, err := m.settle(context.Background(), record, false); !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the first tick = %v, want ErrSettlementUnsignable (2 of 3 signatures verify, quorum needs 3)", err)
	}
	afterFirst := narrator.recorded()

	grantLive = false

	if _, err := m.settle(context.Background(), record, false); !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the second tick = %v, want ErrSettlementUnsignable (the revoked grant drops the warm-key signature)", err)
	}
	afterSecond := narrator.recorded()

	var firstDropped []string
	for _, line := range afterFirst {
		if strings.Contains(line, "dropped slot") {
			firstDropped = append(firstDropped, line)
		}
	}
	require.Len(t, firstDropped, 1, "the first tick logged one dropped signature, the stray key's: %v", afterFirst)
	require.Contains(t, firstDropped[0], "dropped slot 2 of 54")
	require.Contains(t, firstDropped[0], stray.Address(), "the drop line carries the recovered address")
	require.Contains(t, firstDropped[0], owners[2], "the drop line carries the expected owner address")

	var slot1Lines []string
	for _, line := range afterSecond[len(afterFirst):] {
		if strings.Contains(line, "dropped slot 1 of 54") {
			slot1Lines = append(slot1Lines, line)
		}
	}
	if len(slot1Lines) != 1 {
		t.Fatalf("logged %d lines for the newly dropped slot 1 signature on the second tick, want 1: the built payload did not change, but the revoked grant made the screen drop it, and a newly dropped signature is new news: %v", len(slot1Lines), afterSecond[len(afterFirst):])
	}
	require.Contains(t, slot1Lines[0], warmKey.Address(), "the drop line carries the recovered warm-key address")
	require.Contains(t, slot1Lines[0], owners[1], "the drop line carries the expected owner address")
	require.Contains(t, slot1Lines[0], "no live warm-key grant", "the drop line carries the reason")
}

// Test flow:
//  1. Evaluate chainQuorum for every group size in the table, including the degenerate zero-slot case.
//  2. Assert each answer against the two-thirds-plus-one arithmetic written into the table: 2*groupSize/3 + 1 in integer arithmetic, the chain's DevshardQuorumFor rule transcribed.
func TestChainQuorumPinsTheTwoThirdsPlusOneArithmetic(t *testing.T) {
	for _, testCase := range []struct{ slots, quorum int }{
		{0, 1}, {1, 1}, {2, 2}, {3, 3}, {4, 3}, {5, 4}, {6, 5}, {7, 5}, {9, 7}, {10, 7},
	} {
		if got := chainQuorum(testCase.slots); got != testCase.quorum {
			t.Errorf("chainQuorum(%d) = %d, want %d", testCase.slots, got, testCase.quorum)
		}
	}
}

// Test flow:
//  1. Fingerprint the same settlement twice, then with the signatures in reverse order, then with each payload field varied on its own.
//  2. Assert identical payloads fingerprint alike whatever order the signatures arrive in, and that a changed nonce, state root or signature byte each changes the fingerprint. The escrow id is not part of the digest: the memo keys fingerprints per escrow, so the scoping lives in the memo's map key.
func TestSettlementFingerprintIsStableAndSensitive(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	base := chain.SettlementInput{EscrowID: 60, StateRoot: []byte("state-root"), Nonce: 4}
	base.SlotSigs = signSlotSigs(t, base, ownerSigners[0], ownerSigners[1], ownerSigners[2])

	require.Equal(t, settlementFingerprint(base), settlementFingerprint(base), "the same payload fingerprinted twice differs")

	reversed := base
	reversed.SlotSigs = slices.Clone(base.SlotSigs)
	slices.Reverse(reversed.SlotSigs)
	require.Equal(t, settlementFingerprint(base), settlementFingerprint(reversed), "the fingerprint depends on signature order")

	variations := map[string]func(in *chain.SettlementInput){
		"nonce":     func(in *chain.SettlementInput) { in.Nonce++ },
		"stateRoot": func(in *chain.SettlementInput) { in.StateRoot = slices.Clone(in.StateRoot); in.StateRoot[0] ^= 1 },
		"signature": func(in *chain.SettlementInput) {
			sigs := slices.Clone(in.SlotSigs)
			sigs[1].Signature = slices.Clone(sigs[1].Signature)
			sigs[1].Signature[0] ^= 1
			in.SlotSigs = sigs
		},
	}
	for name, vary := range variations {
		changed := base
		vary(&changed)
		require.NotEqualf(t, settlementFingerprint(base), settlementFingerprint(changed), "the fingerprint did not change when the %s changed", name)
	}
}

// Test flow:
//  1. Use a zero-value fingerprintMemo: match before anything is recorded, mark a first fingerprint, re-mark the same and a different one, and remember across escrow ids.
//  2. Exercise clearUnless: a different fingerprint forgets the recorded one, the same fingerprint keeps it, and an unknown escrow id is a no-op.
//  3. Hammer the same zero-constructed memo from several goroutines at once so the race detector sees concurrent marks, matches, remembers and clearUnless calls.
//  4. Assert the answers stay consistent with "last fingerprint per escrow" throughout.
func TestFingerprintMemoIsZeroValueSafeAndConcurrencySafe(t *testing.T) {
	var memo fingerprintMemo
	require.False(t, memo.matches("1", "anything"), "a zero memo matches nothing")
	require.True(t, memo.markChanged("1", "fp-a"), "the first fingerprint is new")
	require.False(t, memo.markChanged("1", "fp-a"), "the same fingerprint is not new")
	require.True(t, memo.markChanged("1", "fp-b"), "a different fingerprint is new")
	require.True(t, memo.matches("1", "fp-b"), "the last recorded fingerprint matches")
	require.False(t, memo.matches("1", "fp-a"), "an earlier fingerprint no longer matches")
	require.False(t, memo.matches("2", "fp-b"), "escrow ids are isolated")
	memo.remember("2", "fp-c")
	require.True(t, memo.matches("2", "fp-c"), "remember records the fingerprint")

	memo.clearUnless("2", "fp-d")
	require.False(t, memo.matches("2", "fp-c"), "clearUnless forgets the recorded fingerprint when the given one differs")
	memo.remember("2", "fp-c")
	memo.clearUnless("2", "fp-c")
	require.True(t, memo.matches("2", "fp-c"), "clearUnless keeps the recorded fingerprint when the given one is the recorded one")
	memo.clearUnless("3", "anything")
	require.False(t, memo.matches("3", "anything"), "clearUnless on an unknown escrow id records nothing")

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 100 {
				id := fmt.Sprintf("%d", worker%3)
				fingerprint := fmt.Sprintf("fp-%d", i%4)
				memo.markChanged(id, fingerprint)
				memo.matches(id, fingerprint)
				memo.remember(id, fingerprint)
				memo.clearUnless(id, fingerprint)
			}
		}(worker)
	}
	wg.Wait()
}

// Test flow:
//  1. Screen a three-slot settlement of real owner signatures, then variants carrying one bad signature each: a stray key with no grant, a stray key with a live grant, garbage bytes followed by the valid one for the same slot, two valid signatures for one slot, and a payload mixing a duplicate slot id with an out-of-range one.
//  2. Assert the kept signatures, the drop details (slot, recovered address, expected address, reason) and the quorum verdict in each case.
//  3. Screen with a grant oracle that fails and assert the screen fails open: no error, the unreadable signature is kept, nothing is dropped.
func TestScreenSlotSigsDropsWhatTheChainWouldRefuse(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)
	stray := testSigner(t)

	base := chain.SettlementInput{EscrowID: 70, StateRoot: []byte("state-root"), Nonce: 2}
	base.SlotSigs = signSlotSigs(t, base, ownerSigners[0], ownerSigners[1], ownerSigners[2])
	ownerSigs := slices.Clone(base.SlotSigs)
	straySig, err := stray.Sign(settlementSigData(t, base))
	require.NoError(t, err)
	noGrants := func(context.Context, string, string) (bool, error) { return false, nil }

	t.Run("owner signatures are all kept", func(t *testing.T) {
		screen, err := screenSlotSigs(context.Background(), base, owners, settlementSigVerifier, noGrants)
		require.NoError(t, err)
		require.Len(t, screen.kept, 3)
		require.Empty(t, screen.dropped)
		require.Equal(t, 3, screen.quorum)
		require.False(t, screen.belowQuorum())
	})

	t.Run("a stray key with no grant is dropped", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = slices.Clone(ownerSigs)
		dirty.SlotSigs[1] = chain.SettlementSlotSig{SlotID: 1, Signature: straySig}
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier, noGrants)
		require.NoError(t, err)
		require.Len(t, screen.kept, 2, "only the owner-signed slots survive")
		require.Equal(t, []droppedSig{{Slot: 1, Recovered: stray.Address(), Expected: owners[1], Reason: "no live warm-key grant"}}, screen.dropped, "the drop describes the slot, both addresses and the reason so the log can name them")
		require.True(t, screen.belowQuorum(), "2 of 3 kept falls short of the quorum of 3")
	})

	t.Run("a stray key with a live grant is kept", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = slices.Clone(ownerSigs)
		dirty.SlotSigs[1] = chain.SettlementSlotSig{SlotID: 1, Signature: straySig}
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier,
			func(context.Context, string, string) (bool, error) { return true, nil })
		require.NoError(t, err)
		require.Len(t, screen.kept, 3)
		require.Empty(t, screen.dropped)
		require.False(t, screen.belowQuorum())
	})

	t.Run("garbage bytes are dropped", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = slices.Clone(ownerSigs)
		dirty.SlotSigs[1] = chain.SettlementSlotSig{SlotID: 1, Signature: []byte("not-a-signature")}
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier, noGrants)
		require.NoError(t, err)
		require.Len(t, screen.kept, 2)
		require.Equal(t, []droppedSig{{Slot: 1, Expected: owners[1], Reason: "signature does not recover"}}, screen.dropped, "an unrecoverable signature has no recovered address to report")
	})

	t.Run("a bad signature for a slot followed by a valid one keeps the valid one", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = []chain.SettlementSlotSig{
			ownerSigs[0],
			{SlotID: 1, Signature: []byte("not-a-signature")},
			ownerSigs[1],
			ownerSigs[2],
		}
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier, noGrants)
		require.NoError(t, err)
		require.Len(t, screen.kept, 3, "the valid signature for slot 1 survives the bad one that preceded it")
		require.Equal(t, []droppedSig{{Slot: 1, Expected: owners[1], Reason: "signature does not recover"}}, screen.dropped, "only the bad signature is dropped, and the slot stays open for the valid one")
		require.False(t, screen.belowQuorum())
	})

	t.Run("two valid signatures for one slot keep only the first", func(t *testing.T) {
		warm := testSigner(t)
		warmSig, err := warm.Sign(settlementSigData(t, base))
		require.NoError(t, err)
		dirty := base
		dirty.SlotSigs = append(slices.Clone(ownerSigs), chain.SettlementSlotSig{SlotID: 1, Signature: warmSig})
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier,
			func(context.Context, string, string) (bool, error) { return true, nil })
		require.NoError(t, err)
		require.Len(t, screen.kept, 3, "only the first valid signature for slot 1 is kept")
		require.Equal(t, []droppedSig{{Slot: 1, Reason: "duplicate slot id"}}, screen.dropped, "the second valid signature is dropped as the duplicate it is, before any recovery: the screen never spends a recover on a slot the chain refuses whole")
		require.False(t, screen.belowQuorum())
	})

	t.Run("a duplicate slot and an out-of-range slot are dropped", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = append(slices.Clone(ownerSigs),
			chain.SettlementSlotSig{SlotID: 0, Signature: ownerSigs[0].Signature},
			chain.SettlementSlotSig{SlotID: 9, Signature: ownerSigs[0].Signature},
		)
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier, noGrants)
		require.NoError(t, err)
		require.Len(t, screen.kept, 3)
		require.Equal(t, []droppedSig{
			{Slot: 0, Reason: "duplicate slot id"},
			{Slot: 9, Reason: "slot id out of range"},
		}, screen.dropped, "drops are reported in input order")
		require.False(t, screen.belowQuorum())
	})

	t.Run("a grant oracle failure fails open", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = slices.Clone(ownerSigs)
		dirty.SlotSigs[1] = chain.SettlementSlotSig{SlotID: 1, Signature: straySig}
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier,
			func(context.Context, string, string) (bool, error) { return false, errors.New("chain unreachable") })
		require.NoError(t, err, "a failed grant query is not the screen's failure: it keeps the signature and lets the chain decide")
		require.Len(t, screen.kept, 3, "the signature with an unreadable grant is kept, not dropped")
		require.Empty(t, screen.dropped)
	})
}
