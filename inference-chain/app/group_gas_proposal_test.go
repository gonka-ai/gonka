package app

import (
	"fmt"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	protov2 "google.golang.org/protobuf/proto"

	keepertest "github.com/productscience/inference/testutil/keeper"
	inferencemodulekeeper "github.com/productscience/inference/x/inference/keeper"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// These tests call omitExcessGroupGas directly with a decoder over labelled
// test transactions. They do not run PrepareProposal: the mempool selection
// that feeds the filter is SDK code and is not exercised here.

// proposalTestTx is a fee transaction that also exposes its signers, which
// is what the proposal filter reads.
type proposalTestTx struct {
	testFeeTx
	signers   [][]byte
	sigErr    error
	unordered bool
}

func (t proposalTestTx) GetSigners() ([][]byte, error) { return t.signers, t.sigErr }
func (t proposalTestTx) GetUnordered() bool            { return t.unordered }
func (proposalTestTx) GetTimeoutTimeStamp() time.Time  { return time.Unix(1_800_000_000, 0) }

// proposalEntry is one transaction of a proposal. Its label is its raw bytes.
type proposalEntry struct {
	label string
	tx    sdk.Tx
}

func proposalTx(label string, gas uint64, msgs []sdk.Msg, signers ...string) proposalEntry {
	ids := make([][]byte, len(signers))
	for i, signer := range signers {
		ids[i] = []byte(signer)
	}
	return proposalEntry{label: label, tx: proposalTestTx{testFeeTx: testFeeTx{msgs: msgs, gas: gas}, signers: ids}}
}

func unorderedProposalTx(label string, gas uint64, msgs []sdk.Msg, signers ...string) proposalEntry {
	entry := proposalTx(label, gas, msgs, signers...)
	tx := entry.tx.(proposalTestTx)
	tx.unordered = true
	entry.tx = tx
	return entry
}

// undecodable is raw bytes the decoder does not know.
func undecodable(label string) proposalEntry { return proposalEntry{label: label} }

func newProposalKeeper(t *testing.T, fp *inferencetypes.FeeParams) (*inferencemodulekeeper.Keeper, sdk.Context) {
	t.Helper()
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))
	return &k, ctx.WithExecMode(sdk.ExecModePrepareProposal)
}

func proposalBytes(entries []proposalEntry) ([][]byte, func([]byte) (sdk.Tx, error)) {
	raw := make([][]byte, len(entries))
	byLabel := make(map[string]sdk.Tx, len(entries))
	for i, entry := range entries {
		raw[i] = []byte(entry.label)
		if entry.tx != nil {
			byLabel[entry.label] = entry.tx
		}
	}
	decode := func(bz []byte) (sdk.Tx, error) {
		tx, ok := byLabel[string(bz)]
		if !ok {
			return nil, fmt.Errorf("cannot decode %q", bz)
		}
		return tx, nil
	}
	return raw, decode
}

// keptLabels runs the filter and returns the labels it kept, in order.
func keptLabels(ctx sdk.Context, k *inferencemodulekeeper.Keeper, entries ...proposalEntry) []string {
	raw, decode := proposalBytes(entries)
	out := omitExcessGroupGas(ctx, k, decode, raw)
	labels := make([]string, len(out))
	for i, bz := range out {
		labels[i] = string(bz)
	}
	return labels
}

// A transaction whose declared gas would pass a group's block budget is left
// out. One that fills the budget exactly stays.
func TestOmitExcessGroupGas_OverBudgetTxIsOmitted(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"a-wasm-6M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		proposalTx("b-wasm-6M", sixMillionGas, wasmMsgs(), "bob"),
	))

	require.Equal(t, []string{"a-ibc-6M"}, keptLabels(ctx, k,
		proposalTx("a-ibc-6M", sixMillionGas, ibcMsgs(), "alice"),
		proposalTx("b-ibc-6M", sixMillionGas, ibcMsgs(), "bob"),
	))

	// 6M + 4M is the budget, not above it.
	require.Equal(t, []string{"a-wasm-6M", "b-wasm-4M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		proposalTx("b-wasm-4M", fourMillionGas, wasmMsgs(), "bob"),
		proposalTx("c-wasm-1", 1, wasmMsgs(), "carol"),
	))
}

// A transaction above the per-transaction ceiling never fits, even in an
// empty block.
func TestOmitExcessGroupGas_TxAboveTheCeilingIsOmitted(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"b-wasm-10M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-over", groupGasCeiling+1, wasmMsgs(), "alice"),
		proposalTx("b-wasm-10M", groupGasCeiling, wasmMsgs(), "bob"),
	))
}

// Once a transaction is left out, every later transaction from any of its
// signers is left out too, so account sequences stay contiguous. That holds
// for a later transaction that would fit, for one in an uncapped group, and
// for the co-signers of a later transaction that is dropped this way.
func TestOmitExcessGroupGas_LaterTxsOfOmittedSignersAreOmitted(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"a-wasm-6M", "e-bank"}, keptLabels(ctx, k,
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		// Over budget: bob is blocked from here on.
		proposalTx("b-wasm-6M", sixMillionGas, wasmMsgs(), "bob"),
		// Would fit the budget (6M+1M), but bob's sequence has a gap.
		proposalTx("b-wasm-1M", 1_000_000, wasmMsgs(), "bob"),
		// No capped group at all, same signer.
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
		// Co-signed by bob: dropped, and carol is blocked with it.
		proposalTx("bc-bank", 200_000, bankMsgs(), "carol", "bob"),
		proposalTx("c-bank", 200_000, bankMsgs(), "carol"),
		// Co-signed by carol: dropped, and dave is blocked in turn.
		proposalTx("cd-bank", 200_000, bankMsgs(), "carol", "dave"),
		proposalTx("d-bank", 200_000, bankMsgs(), "dave"),
		// Erin signed nothing that was dropped.
		proposalTx("e-bank", 200_000, bankMsgs(), "erin"),
	))
}

// A multi-signer transaction that is over budget blocks each of its signers.
func TestOmitExcessGroupGas_OverBudgetTxBlocksAllItsSigners(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"a-wasm-6M", "d-bank"}, keptLabels(ctx, k,
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		proposalTx("bc-wasm-6M", sixMillionGas, wasmMsgs(), "bob", "carol"),
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
		proposalTx("c-bank", 200_000, bankMsgs(), "carol"),
		proposalTx("d-bank", 200_000, bankMsgs(), "dave"),
	))
}

// Leaving one signer's transaction out does not affect other signers: their
// smaller capped transactions still fit what is left of the budget, and
// uncapped transactions are never counted. An earlier transaction of the
// omitted signer, already in the proposal, stays.
func TestOmitExcessGroupGas_OtherSignersStillFit(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"b-bank-early", "a-wasm-6M", "c-wasm-4M", "d-bank-50M", "e-ibc-10M"}, keptLabels(ctx, k,
		proposalTx("b-bank-early", 200_000, bankMsgs(), "bob"),
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		proposalTx("b-wasm-6M", sixMillionGas, wasmMsgs(), "bob"),
		proposalTx("c-wasm-4M", fourMillionGas, wasmMsgs(), "carol"),
		// The cosmos group has no ceiling and no block budget.
		proposalTx("d-bank-50M", 5*groupGasCeiling, bankMsgs(), "dave"),
		// The IBC budget is untouched by the WASM transactions.
		proposalTx("e-ibc-10M", groupGasCeiling, ibcMsgs(), "erin"),
		// WASM is now full.
		proposalTx("f-wasm-1", 1, wasmMsgs(), "frank"),
	))
}

// An unordered transaction has no account sequence, so a signer that was held
// back does not hold it back. It is still judged on its own gas: one that
// fits is kept, one that does not is left out. A sequenced transaction of the
// same signer stays held back, also when it comes after a kept unordered one.
func TestOmitExcessGroupGas_UnorderedTxIsNotHeldBackBySigner(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"a-wasm-6M", "b-bank-unordered", "b-wasm-1M-unordered", "bc-bank-unordered", "c-bank"}, keptLabels(ctx, k,
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		// Over budget: bob is held back from here on.
		proposalTx("b-wasm-6M", sixMillionGas, wasmMsgs(), "bob"),
		// No sequence, no capped group: kept.
		unorderedProposalTx("b-bank-unordered", 200_000, bankMsgs(), "bob"),
		// Sequenced: bob's sequence has a gap.
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
		// No sequence and fits the budget (6M+1M): kept and counted.
		unorderedProposalTx("b-wasm-1M-unordered", 1_000_000, wasmMsgs(), "bob"),
		// No sequence, but 7M+4M is over the budget.
		unorderedProposalTx("b-wasm-4M-unordered", fourMillionGas, wasmMsgs(), "bob"),
		// Co-signed with bob and unordered: kept, and carol is not held back.
		unorderedProposalTx("bc-bank-unordered", 200_000, bankMsgs(), "bob", "carol"),
		proposalTx("c-bank", 200_000, bankMsgs(), "carol"),
	))
}

// Leaving an unordered transaction out creates no sequence gap, so its
// signers' later transactions are not held back, and the walk does not stop
// when its signers cannot be read.
func TestOmitExcessGroupGas_OmittedUnorderedTxDoesNotHoldBackItsSigners(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"a-wasm-6M", "b-bank", "c-wasm-4M", "d-bank"}, keptLabels(ctx, k,
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		// Over budget and unordered: left out, bob and carol are not held back.
		unorderedProposalTx("bc-wasm-6M-unordered", sixMillionGas, wasmMsgs(), "bob", "carol"),
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
		proposalTx("c-wasm-4M", fourMillionGas, wasmMsgs(), "carol"),
		// Over budget, unordered, and without readable signers: left out,
		// and the transactions after it are still considered.
		proposalEntry{label: "nosig-wasm-6M-unordered", tx: proposalTestTx{
			testFeeTx: testFeeTx{msgs: wasmMsgs(), gas: sixMillionGas},
			sigErr:    fmt.Errorf("no signers"),
			unordered: true,
		}},
		proposalTx("d-bank", 200_000, bankMsgs(), "dave"),
	))
}

// A transaction with a WASM and an IBC message has its whole declared gas
// counted against each group.
func TestOmitExcessGroupGas_TxInBothGroupsCountsAgainstEach(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"a-both-6M", "d-wasm-4M", "e-ibc-4M"}, keptLabels(ctx, k,
		proposalTx("a-both-6M", sixMillionGas, wasmAndIbcMsgs(), "alice"),
		// 6M is already counted in each group, so 5M more fits neither.
		proposalTx("b-wasm-5M", 5_000_000, wasmMsgs(), "bob"),
		proposalTx("c-ibc-5M", 5_000_000, ibcMsgs(), "carol"),
		proposalTx("d-wasm-4M", fourMillionGas, wasmMsgs(), "dave"),
		proposalTx("e-ibc-4M", fourMillionGas, ibcMsgs(), "erin"),
		// Both groups are now at 10M.
		proposalTx("f-both-1", 1, wasmAndIbcMsgs(), "frank"),
	))

	// It must fit both groups to be kept. Here IBC has room and WASM does not.
	require.Equal(t, []string{"a-wasm-6M", "c-ibc-5M", "d-ibc-5M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		proposalTx("b-both-5M", 5_000_000, wasmAndIbcMsgs(), "bob"),
		// The omitted transaction counted against neither group: the second
		// 5M of IBC would not fit if it had.
		proposalTx("c-ibc-5M", 5_000_000, ibcMsgs(), "carol"),
		proposalTx("d-ibc-5M", 5_000_000, ibcMsgs(), "dave"),
		proposalTx("e-ibc-1", 1, ibcMsgs(), "erin"),
	))
}

// The running totals are local to one call. Nothing is written to the block
// counter, and a second call starts from zero.
func TestOmitExcessGroupGas_WritesNoState(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))
	entries := []proposalEntry{
		proposalTx("a-both-6M", sixMillionGas, wasmAndIbcMsgs(), "alice"),
		proposalTx("b-wasm-6M", sixMillionGas, wasmMsgs(), "bob"),
		proposalTx("c-wasm-4M", fourMillionGas, wasmMsgs(), "carol"),
	}
	want := []string{"a-both-6M", "c-wasm-4M"}

	require.Equal(t, want, keptLabels(ctx, k, entries...))
	require.Zero(t, groupGasUsed(t, ctx, k, inferencetypes.FeeGroupWasm))
	require.Zero(t, groupGasUsed(t, ctx, k, inferencetypes.FeeGroupIBC))
	require.Equal(t, want, keptLabels(ctx, k, entries...))
}

// The filter starts every proposal from an empty budget. It does not read
// the block counter.
func TestOmitExcessGroupGas_IgnoresTheStoredCounter(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))
	require.NoError(t, k.SetBlockFeeGroupGasUsed(ctx, inferencetypes.FeeGroupWasm, groupGasCeiling))

	require.Equal(t, []string{"a-wasm-10M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-10M", groupGasCeiling, wasmMsgs(), "alice"),
	))
}

// A WASM or IBC transaction is left out when the stored tree has no ceiling
// for its group, as FinalizeBlock would refuse it. Other transactions stay.
func TestOmitExcessGroupGas_OmitsCappedTxWithoutACeiling(t *testing.T) {
	k, ctx := newProposalKeeper(t, withoutCappedGroups(t))

	require.Equal(t, []string{"a-bank", "d-bank"}, keptLabels(ctx, k,
		proposalTx("a-bank", 200_000, bankMsgs(), "alice"),
		proposalTx("b-wasm-1", 1, wasmMsgs(), "bob"),
		proposalTx("c-ibc-1", 1, ibcMsgs(), "carol"),
		proposalTx("d-bank", 200_000, bankMsgs(), "dave"),
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
	))
}

// The proposal is returned unchanged when the filter has nothing to work
// with: no keeper, no decoder, or no fee tree.
func TestOmitExcessGroupGas_PassesThroughWithoutKeeperDecoderOrTree(t *testing.T) {
	entries := []proposalEntry{
		proposalTx("a-wasm-6M", sixMillionGas, wasmMsgs(), "alice"),
		proposalTx("b-wasm-6M", sixMillionGas, wasmMsgs(), "bob"),
	}
	raw, decode := proposalBytes(entries)

	k, ctx := newProposalKeeper(t, cappedFeeParams(t))
	require.Equal(t, raw, omitExcessGroupGas(ctx, nil, decode, raw))
	require.Equal(t, raw, omitExcessGroupGas(ctx, k, nil, raw))

	noTree, noTreeCtx := newProposalKeeper(t, nil)
	require.Equal(t, raw, omitExcessGroupGas(noTreeCtx, noTree, decode, raw))

	require.Empty(t, omitExcessGroupGas(ctx, k, decode, nil))
}

// The walk stops at a transaction it cannot decode: that one and everything
// after it are left out, including transactions that would fit.
func TestOmitExcessGroupGas_StopsAtAnUndecodableTx(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"a-wasm-4M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-4M", fourMillionGas, wasmMsgs(), "alice"),
		undecodable("garbage"),
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
		proposalTx("c-wasm-4M", fourMillionGas, wasmMsgs(), "carol"),
	))
}

// An over-budget transaction whose signers cannot be read also stops the
// walk, because its signers cannot be blocked. One that fits is kept.
func TestOmitExcessGroupGas_StopsAtAnOverBudgetTxWithoutSigners(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	noSigners := func(label string, gas uint64) proposalEntry {
		return proposalEntry{label: label, tx: proposalTestTx{testFeeTx: testFeeTx{msgs: wasmMsgs(), gas: gas}}}
	}
	signerErr := func(label string, gas uint64) proposalEntry {
		return proposalEntry{label: label, tx: proposalTestTx{
			testFeeTx: testFeeTx{msgs: wasmMsgs(), gas: gas},
			sigErr:    fmt.Errorf("no signers"),
		}}
	}

	require.Equal(t, []string{"a-wasm-4M", "nosig-wasm-4M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-4M", fourMillionGas, wasmMsgs(), "alice"),
		noSigners("nosig-wasm-4M", fourMillionGas),
		noSigners("nosig-wasm-6M", sixMillionGas),
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
	))

	require.Equal(t, []string{"a-wasm-4M", "sigerr-wasm-4M"}, keptLabels(ctx, k,
		proposalTx("a-wasm-4M", fourMillionGas, wasmMsgs(), "alice"),
		signerErr("sigerr-wasm-4M", fourMillionGas),
		signerErr("sigerr-wasm-6M", sixMillionGas),
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
	))
}

// A transaction that does not expose its declared gas cannot be counted and
// is left out.
func TestOmitExcessGroupGas_OmitsTxThatIsNotAFeeTx(t *testing.T) {
	k, ctx := newProposalKeeper(t, cappedFeeParams(t))

	require.Equal(t, []string{"b-bank"}, keptLabels(ctx, k,
		proposalEntry{label: "not-a-fee-tx", tx: notFeeProposalTx{signers: [][]byte{[]byte("alice")}}},
		proposalTx("a-bank", 200_000, bankMsgs(), "alice"),
		proposalTx("b-bank", 200_000, bankMsgs(), "bob"),
	))
}

// notFeeProposalTx has signers but no fee or gas.
type notFeeProposalTx struct {
	signers [][]byte
}

func (notFeeProposalTx) GetMsgs() []sdk.Msg                    { return nil }
func (notFeeProposalTx) GetMsgsV2() ([]protov2.Message, error) { return nil, nil }
func (t notFeeProposalTx) GetSigners() ([][]byte, error)       { return t.signers, nil }
