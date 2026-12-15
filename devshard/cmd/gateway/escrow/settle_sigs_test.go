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
//  2. Configure a fake chain that rejects, exactly as the real chain does, any payload carrying a signature that recovers to an address other than its slot's owner, and commits an otherwise valid payload.
//  3. Call settle, then call it again as the next tick would.
//  4. Assert the first tick broadcast once, carrying the three owner-signed signatures and not the wrong-key one, and that the chain committed it.
//  5. Assert the second tick broadcast nothing more: the escrow reconciled against the committed tx instead of spending another fee.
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
		warmKeyGranteesFn: func(_ context.Context, granter string) ([]string, error) {
			grantQueries = append(grantQueries, granter)
			return nil, nil // the wrong key's warm grant is revoked: nothing is delegated.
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

	m := &Manager{
		narrator:         silentNarrator{},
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
	if want := []string{owners[3]}; !slices.Equal(grantQueries, want) {
		t.Fatalf("warm key grant queries = %v, want exactly one for the dropped slot's owner %s", grantQueries, owners[3])
	}
}

// Test flow:
//  1. Build a three-slot escrow whose settlement carries one owner-signed signature, one signature from an unrelated key with no live grant, and one of unrecoverable garbage bytes, so what verifies falls short of the chain's quorum.
//  2. Configure the fake chain's settle to fail the test if it is ever called: the payload can never reach the chain.
//  3. Call settle on two successive ticks with a recording narrator.
//  4. Assert both calls return an error wrapping ErrSettlementUnsignable and nothing was broadcast.
//  5. Assert the escrow was narrated unsignable exactly once: the same payload is not re-narrated on every tick.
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
		warmKeyGranteesFn: func(context.Context, string) ([]string, error) { return nil, nil },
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
			warmKeyGranteesFn: func(context.Context, string) ([]string, error) {
				if !granted {
					return nil, nil
				}
				return []string{warm.Address()}, nil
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
			warmKeyGranteesFn: func(context.Context, string) ([]string, error) { return nil, nil },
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
//  1. Build a seven-slot escrow whose slots 3 and 4 belong to the same validator; every slot but 3 and 4 signs with its owner key, and slots 3 and 4 carry signatures from that validator's warm key whose grant is revoked on chain.
//  2. The five remaining signatures meet the chain's quorum for seven slots (2*7/3+1 = 5), so the settlement should still broadcast.
//  3. Call settle once.
//  4. Assert the broadcast carries exactly the five owner-signed signatures and none of the warm-key ones.
//  5. Assert the grant oracle was consulted exactly once, for the validator that owns both bad slots: the lookup is memoized per owner within one screen.
func TestRevokedWarmKeyDropsEverySlotOfThatValidator(t *testing.T) {
	slotSigners := newSlotSigners(t, 6)
	warm := testSigner(t)
	owners := []string{
		slotSigners[0].Address(), slotSigners[1].Address(), slotSigners[2].Address(),
		slotSigners[3].Address(), slotSigners[3].Address(), // slots 3 and 4: one validator, two slots.
		slotSigners[4].Address(), slotSigners[5].Address(),
	}

	input := chain.SettlementInput{EscrowID: 46, StateRoot: []byte("state-root"), Nonce: 15}
	input.SlotSigs = signSlotSigs(t, input, slotSigners[0], slotSigners[1], slotSigners[2], warm, warm, slotSigners[4], slotSigners[5])

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "46")
	settlementSource := &fakeSettlementSource{buildInput: input}
	var (
		broadcasts   []chain.SettlementInput
		grantQueries []string
	)
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "46", Slots: owners}, true, nil
		},
		warmKeyGranteesFn: func(_ context.Context, granter string) ([]string, error) {
			grantQueries = append(grantQueries, granter)
			return nil, nil // the validator's warm grant is revoked.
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
		t.Fatalf("settle() = %v, want nil (five valid signatures meet the quorum for seven slots)", err)
	}
	if len(broadcasts) != 1 {
		t.Fatalf("broadcast %d payloads, want exactly 1", len(broadcasts))
	}
	sent := broadcasts[0]
	gotSlots := make([]uint64, len(sent.SlotSigs))
	for i, sig := range sent.SlotSigs {
		gotSlots[i] = sig.SlotID
	}
	if want := []uint64{0, 1, 2, 5, 6}; !slices.Equal(gotSlots, want) {
		t.Fatalf("broadcast slot ids = %v, want %v (both slots of the revoked validator dropped)", gotSlots, want)
	}
	if want := []string{owners[3]}; !slices.Equal(grantQueries, want) {
		t.Fatalf("warm key grant queries = %v, want exactly one for the revoked validator %s (memoized across its two slots)", grantQueries, owners[3])
	}
}

// Test flow:
//  1. Build a three-slot escrow whose settlement carries three valid owner signatures, so the gateway's screen lets it through.
//  2. Configure the chain to commit with the deterministic signature failure: the grant expired between the gateway's read and the chain's execution, the one divergence the screen cannot see.
//  3. Call settle on two ticks.
//  4. Assert the first tick returns the chain's *chain.TxFailureError, and the second refuses to re-broadcast with ErrSettlementUnsignable: SettleEscrow was called exactly once across both ticks.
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
	if !errors.Is(err, ErrSettlementUnsignable) {
		t.Fatalf("settle() on the second tick = %v, want ErrSettlementUnsignable (the refused payload must not be re-broadcast)", err)
	}
	if settleCalls != 1 {
		t.Fatalf("SettleEscrow was called %d times, want 1: the deterministically refused payload was re-broadcast", settleCalls)
	}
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
//  1. Build a two-slot escrow whose slot 1 is signed by the owner's warm key, with the grant oracle unreachable.
//  2. Call settle: the screen cannot know which signatures the chain would accept, so nothing is broadcast and the failure is transient.
//  3. Restore the grant oracle and call settle again.
//  4. Assert the first call returns the oracle's failure wrapped, broadcasts nothing and narrates nothing unsignable, and the second broadcasts exactly once with both signatures.
func TestGrantLookupFailureIsTransientAndBroadcastsNothing(t *testing.T) {
	ownerSigners := newSlotSigners(t, 2)
	owners := signerAddresses(ownerSigners)
	warm := testSigner(t)

	input := chain.SettlementInput{EscrowID: 49, StateRoot: []byte("state-root"), Nonce: 13}
	input.SlotSigs = signSlotSigs(t, input, ownerSigners[0], warm)

	testStore := newFakeStore()
	record := newSettleRecord(t, testStore, "49")
	settlementSource := &fakeSettlementSource{buildInput: input}
	oracleErr := errors.New("chain unreachable")
	oracleDown := true
	var broadcasts []chain.SettlementInput
	narrator := &recordingLifecycleNarrator{}
	txClient := &fakeTxClient{
		settleTxHash: "SETTLE-TX",
		getEscrowFn: func(context.Context, string) (chain.EscrowInfo, bool, error) {
			return chain.EscrowInfo{EscrowID: "49", Slots: owners}, true, nil
		},
		warmKeyGranteesFn: func(context.Context, string) ([]string, error) {
			if oracleDown {
				return nil, oracleErr
			}
			return []string{warm.Address()}, nil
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

	_, err := m.settle(context.Background(), record, false)
	if !errors.Is(err, oracleErr) {
		t.Fatalf("settle() with the grant oracle down = %v, want the wrapped oracle failure", err)
	}
	if len(broadcasts) != 0 {
		t.Fatalf("broadcast %d payloads with the grant oracle down, want 0", len(broadcasts))
	}
	for _, line := range narrator.recorded() {
		require.NotContains(t, line, "unsignable", "a grant lookup failure is transient, not an unsignable settlement")
	}

	oracleDown = false
	if _, err := m.settle(context.Background(), record, false); err != nil {
		t.Fatalf("settle() with the grant oracle restored = %v, want nil", err)
	}
	if len(broadcasts) != 1 {
		t.Fatalf("broadcast %d payloads after the oracle was restored, want exactly 1", len(broadcasts))
	}
	require.Len(t, broadcasts[0].SlotSigs, 2, "the warm-key signature verifies once the live grant is readable again")
}

// Test flow:
//  1. Evaluate chainQuorum against the chain's DevshardQuorumFor rule, 2*groupSize/3 + 1 in integer arithmetic.
//  2. Assert the quorum for every group size in the table, including the degenerate zero-slot case.
func TestChainQuorumMatchesTheChainRule(t *testing.T) {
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
//  1. Feed isDeterministicSignatureRejection the chain's real signature and quorum refusals, including the mainnet's "signature for slot" wording and the duplicate-slot variant.
//  2. Feed it transient refusals: empty, out of gas, sequence mismatch, mempool full, timeout.
//  3. Assert the deterministic refusals match and the transient ones do not, and note the out-of-range refusal the screen already drops before broadcast.
func TestIsDeterministicSignatureRejection(t *testing.T) {
	deterministic := []string{
		"signature for slot 14 recovered gonka1pxj8n6te4zjy92p07rskg2vmlmyq6uxjmwc065, expected gonka1vdmxnx8efq55un7tsqegjnmc6rh7rt7u4904vl",
		"duplicate signature for slot 1",
		"insufficient quorum: 2 slot votes, need 3",
		"tx 73DBB74D failed code=5 codespace=sdk raw_log=insufficient quorum: 0 slot votes, need 3",
	}
	for _, rawLog := range deterministic {
		require.Truef(t, isDeterministicSignatureRejection(rawLog), "raw log %q should be a deterministic signature refusal", rawLog)
	}

	transient := []string{
		"",
		"out of gas",
		"account gonka1abc sequence mismatch: got 12, want 13",
		"mempool is full",
		"context deadline exceeded",
	}
	for _, rawLog := range transient {
		require.Falsef(t, isDeterministicSignatureRejection(rawLog), "raw log %q should keep the current retry", rawLog)
	}

	// The out-of-range slot refusal is deterministic on chain too, but the screen drops out-of-range slots before broadcast, so the backstop never sees it; the matcher keeps the design's two phrases.
	require.False(t, isDeterministicSignatureRejection("slot_id 9 out of range"))
}

// Test flow:
//  1. Use a zero-value fingerprintMemo: match before anything is recorded, mark a first fingerprint, re-mark the same and a different one, and remember across escrow ids.
//  2. Hammer the same zero-constructed memo from several goroutines at once so the race detector sees concurrent marks, matches and remembers.
//  3. Assert the answers stay consistent with "last fingerprint per escrow" throughout.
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
			}
		}(worker)
	}
	wg.Wait()
}

// Test flow:
//  1. Screen a three-slot settlement of real owner signatures, then variants carrying one bad signature each: a stray key with no grant, a stray key with a live grant, garbage bytes, and a payload mixing a duplicate slot id with an out-of-range one.
//  2. Assert the kept signatures, the dropped count and the quorum verdict in each case.
//  3. Screen with a grant oracle that fails and assert the failure comes back wrapped with nothing kept.
func TestScreenSlotSigsDropsWhatTheChainWouldRefuse(t *testing.T) {
	ownerSigners := newSlotSigners(t, 3)
	owners := signerAddresses(ownerSigners)
	stray := testSigner(t)

	base := chain.SettlementInput{EscrowID: 70, StateRoot: []byte("state-root"), Nonce: 2}
	base.SlotSigs = signSlotSigs(t, base, ownerSigners[0], ownerSigners[1], ownerSigners[2])
	ownerSigs := slices.Clone(base.SlotSigs)
	straySig, err := stray.Sign(settlementSigData(t, base))
	require.NoError(t, err)
	noGrants := func(context.Context, string) ([]string, error) { return nil, nil }

	t.Run("owner signatures are all kept", func(t *testing.T) {
		screen, err := screenSlotSigs(context.Background(), base, owners, settlementSigVerifier, noGrants)
		require.NoError(t, err)
		require.Len(t, screen.kept, 3)
		require.Zero(t, screen.dropped)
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
		require.Equal(t, 1, screen.dropped)
		require.True(t, screen.belowQuorum(), "2 of 3 kept falls short of the quorum of 3")
	})

	t.Run("a stray key with a live grant is kept", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = slices.Clone(ownerSigs)
		dirty.SlotSigs[1] = chain.SettlementSlotSig{SlotID: 1, Signature: straySig}
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier,
			func(context.Context, string) ([]string, error) { return []string{stray.Address()}, nil })
		require.NoError(t, err)
		require.Len(t, screen.kept, 3)
		require.Zero(t, screen.dropped)
		require.False(t, screen.belowQuorum())
	})

	t.Run("garbage bytes are dropped", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = slices.Clone(ownerSigs)
		dirty.SlotSigs[1] = chain.SettlementSlotSig{SlotID: 1, Signature: []byte("not-a-signature")}
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier, noGrants)
		require.NoError(t, err)
		require.Len(t, screen.kept, 2)
		require.Equal(t, 1, screen.dropped)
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
		require.Equal(t, 2, screen.dropped)
		require.False(t, screen.belowQuorum())
	})

	t.Run("a grant oracle failure is transient", func(t *testing.T) {
		dirty := base
		dirty.SlotSigs = slices.Clone(ownerSigs)
		dirty.SlotSigs[1] = chain.SettlementSlotSig{SlotID: 1, Signature: straySig}
		oracleErr := errors.New("chain unreachable")
		screen, err := screenSlotSigs(context.Background(), dirty, owners, settlementSigVerifier,
			func(context.Context, string) ([]string, error) { return nil, oracleErr })
		require.ErrorIs(t, err, oracleErr)
		require.Empty(t, screen.kept, "nothing is kept when the chain's grant answer is unreadable")
	})
}
