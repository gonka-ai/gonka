package escrow

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/store"
	"devshard/gatewayprotocol/settlement"
	"devshard/signing"
)

// spareCollectingSource is a settlement source that can also ask missing hosts for spare signatures.
type spareCollectingSource struct {
	*fakeSettlementSource
	spareCalls int
	spareErr   error
}

func (f *spareCollectingSource) CollectSpareSignatures(ctx context.Context, escrowID string) error {
	if f.calls != nil {
		f.calls.record("CollectSpareSignatures")
	}
	f.spareCalls++
	return f.spareErr
}

func settleWithFailure(t *testing.T, settleErr, spareErr error) (*spareCollectingSource, *fakeStore, []string, error) {
	t.Helper()
	testStore := newFakeStore()
	record := store.DevshardRecord{EscrowID: "7", PrivateKeyEnv: "MODEL_A_KEY", Model: "model-a", Active: true}
	testStore.devshards[record.EscrowID] = record
	log := &callLog{}
	testStore.calls = log
	source := &spareCollectingSource{
		fakeSettlementSource: &fakeSettlementSource{calls: log, buildInput: settlement.Message{EscrowID: 7}},
		spareErr:             spareErr,
	}
	txClient := &fakeTxClient{
		calls:        log,
		settleTxHash: "SETTLE-TX",
		settleEscrowFn: func(ctx context.Context, signer *signing.Secp256k1Signer, input settlement.Message) (chain.SettleEscrowResult, error) {
			return chain.SettleEscrowResult{}, settleErr
		},
	}
	m := &Manager{
		narrator:         silentNarrator{},
		tx:               txClient,
		store:            testStore,
		signer:           &fakeSignerSource{signer: testSigner(t)},
		settlementSource: source,
	}
	_, err := m.settle(context.Background(), record, false)
	return source, testStore, log.snapshot(), err
}

// Test flow:
//  1. Make the chain fail the committed settle with ErrSettleInsufficientQuorum.
//  2. Call `settle` with a settlement source that can collect spare signatures.
//  3. Assert the error still wraps the chain failure, spare signatures are asked for once right after the failed settle,
//     and the row keeps its hash and SettlementPending, so the next tick reconciles the failed tx and builds a new bundle.
func TestSettleInsufficientQuorumCollectsSpareSignatures(t *testing.T) {
	quorumErr := fmt.Errorf("awaiting settlement commit for tx SETTLE-TX: %w", chain.ErrSettleInsufficientQuorum)

	source, testStore, calls, err := settleWithFailure(t, quorumErr, nil)

	if !errors.Is(err, chain.ErrSettleInsufficientQuorum) {
		t.Fatalf("settle() = %v, want ErrSettleInsufficientQuorum", err)
	}
	if source.spareCalls != 1 {
		t.Fatalf("CollectSpareSignatures calls = %d, want 1", source.spareCalls)
	}
	want := []string{
		"ParkForSettlement", "Retire", "IsBusy", "GetEscrow",
		"Finalize", "BuildSettlement", "SettleEscrow", `SetDevshardSettleTxHash("SETTLE-TX")`,
		"CollectSpareSignatures",
	}
	if !stringsEqual(calls, want) {
		t.Fatalf("call log = %v, want %v", calls, want)
	}
	got := testStore.devshards["7"]
	if !got.SettlementPending {
		t.Fatal("devshard.SettlementPending = false, want true (the escrow is still unsettled)")
	}
	if got.SettleTxHash != "SETTLE-TX" {
		t.Fatalf("devshard.SettleTxHash = %q, want SETTLE-TX kept for alreadySettled", got.SettleTxHash)
	}
}

// Test flow:
//  1. Make the chain fail the settle with ErrSettleInsufficientQuorum and the spare collection fail too.
//  2. Assert `settle` reports both errors.
func TestSettleInsufficientQuorumReportsSpareCollectionFailure(t *testing.T) {
	quorumErr := fmt.Errorf("awaiting settlement commit: %w", chain.ErrSettleInsufficientQuorum)
	spareErr := errors.New("no serving session")

	_, _, _, err := settleWithFailure(t, quorumErr, spareErr)

	if !errors.Is(err, chain.ErrSettleInsufficientQuorum) || !errors.Is(err, spareErr) {
		t.Fatalf("settle() = %v, want both ErrSettleInsufficientQuorum and %v", err, spareErr)
	}
}

// Test flow:
//  1. Make the settle fail for another reason (a broadcast error, a CheckTx rejection).
//  2. Assert no spare signatures are asked for.
func TestSettleOtherFailuresCollectNoSpareSignatures(t *testing.T) {
	for name, settleErr := range map[string]error{
		"broadcast": errors.New("broadcast failed"),
		"rejected":  fmt.Errorf("%w: code 13", chain.ErrTxRejected),
	} {
		t.Run(name, func(t *testing.T) {
			source, _, _, err := settleWithFailure(t, settleErr, nil)
			if !errors.Is(err, settleErr) {
				t.Fatalf("settle() = %v, want %v", err, settleErr)
			}
			if source.spareCalls != 0 {
				t.Fatalf("CollectSpareSignatures calls = %d, want 0", source.spareCalls)
			}
		})
	}
}
