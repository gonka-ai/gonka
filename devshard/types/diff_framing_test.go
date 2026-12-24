package types

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func TestBareAndDiffTransactionVoteLimits(t *testing.T) {
	votes := make([]*TimeoutVote, MaxGroupSize+1)
	for i := range votes {
		votes[i] = &TimeoutVote{VoterSlot: uint32(i)}
	}
	first, err := proto.Marshal(&DevshardTx{Tx: &DevshardTx_TimeoutInference{
		TimeoutInference: &MsgTimeoutInference{Votes: votes[:MaxGroupSize]},
	}})
	require.NoError(t, err)
	require.NoError(t, CheckDevshardTx(first))
	last, err := proto.Marshal(&DevshardTx{Tx: &DevshardTx_TimeoutInference{
		TimeoutInference: &MsgTimeoutInference{Votes: votes[MaxGroupSize:]},
	}})
	require.NoError(t, err)
	combined := append(bytes.Clone(first), last...)
	require.ErrorIs(t, CheckDevshardTx(combined), ErrDecodeLimit)
	wrapped := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), combined)
	_, err = DecodeDiffTransactions(wrapped)
	require.ErrorIs(t, err, ErrDecodeLimit)
}

func TestDiffTransactionCountBoundary(t *testing.T) {
	record := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), nil)
	atLimit := bytes.Repeat(record, maxDiffTxs)
	require.NoError(t, CheckDiffContentFraming(atLimit))
	require.ErrorIs(t, CheckDiffContentFraming(append(atLimit, record...)), ErrDecodeLimit)
}
func TestCheckDiffContentFraming(t *testing.T) {
	valid, err := proto.Marshal(&DiffContent{Txs: []*DevshardTx{
		{Tx: &DevshardTx_StartInference{StartInference: &MsgStartInference{
			InferenceId: 1,
			Model:       "m",
			PromptHash:  bytes.Repeat([]byte{0xab}, 32),
		}}},
		{Tx: &DevshardTx_TimeoutInference{TimeoutInference: &MsgTimeoutInference{
			InferenceId: 1,
			Votes:       []*TimeoutVote{{VoterSlot: 2, Accept: true, Signature: []byte{1, 2, 3}}},
		}}},
	}})
	require.NoError(t, err)

	// Field 2 (txs) length covers a start_inference whose own length overruns it.
	inner := []byte{0x12, 0x03, 0x0a, 0x05, 0x00}
	// Field 1 (nonce) sent as a length-delimited blob.
	wrongType := []byte{0x0a, 0x01, 0x01}
	// Field 3 (escrow_id) is not UTF-8.
	badUTF8 := []byte{0x1a, 0x02, 0xff, 0xff}

	cases := []struct {
		name string
		in   []byte
	}{
		{name: "empty", in: nil},
		{name: "stored txs", in: valid},
		{name: "truncated", in: valid[:len(valid)-1]},
		{name: "inner overrun", in: inner},
		{name: "wrong wire type", in: wrongType},
		{name: "bad utf-8", in: badUTF8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, decodeErr := DecodeDiffWire(DiffWire{Txs: tc.in})
			frameErr := CheckDiffContentFraming(tc.in)
			if decodeErr == nil {
				require.NoError(t, frameErr)
				return
			}
			require.Error(t, frameErr)
		})
	}
}

func TestDiffCompositionBudgetCountsNestedEntries(t *testing.T) {
	tx := &DevshardTx{Tx: &DevshardTx_Heartbeat{Heartbeat: &MsgHeartbeat{
		SyncVector: make([]*SyncVectorEntry, MaxGroupSize),
	}}}
	budget := NewDiffTxBudget(PeerRequestWireLimit)
	for range maxDiffEntries / MaxGroupSize {
		fits, err := budget.TryAdd(tx)
		require.NoError(t, err)
		require.True(t, fits)
	}
	fits, err := budget.TryAdd(tx)
	require.NoError(t, err)
	require.False(t, fits)
	fits, err = budget.TryAdd(&DevshardTx{})
	require.NoError(t, err)
	require.True(t, fits)
}
func TestCheckDiffContentFramingAllocsIgnoreTxCount(t *testing.T) {
	oneTx := []*DevshardTx{{
		Tx: &DevshardTx_StartInference{StartInference: &MsgStartInference{
			PromptHash: bytes.Repeat([]byte{0xab}, 64),
		}},
	}}
	const n = 200
	manyTx := make([]*DevshardTx, n)
	for i := range manyTx {
		manyTx[i] = &DevshardTx{Tx: &DevshardTx_StartInference{StartInference: &MsgStartInference{
			PromptHash: []byte{byte(i)},
		}}}
	}
	one, err := proto.Marshal(&DiffContent{Txs: oneTx})
	require.NoError(t, err)
	many, err := proto.Marshal(&DiffContent{Txs: manyTx})
	require.NoError(t, err)
	require.NoError(t, CheckDiffContentFraming(one))
	require.NoError(t, CheckDiffContentFraming(many))

	oneAllocs := testing.AllocsPerRun(50, func() {
		if err := CheckDiffContentFraming(one); err != nil {
			panic(err)
		}
	})
	manyAllocs := testing.AllocsPerRun(50, func() {
		if err := CheckDiffContentFraming(many); err != nil {
			panic(err)
		}
	})
	require.Zero(t, oneAllocs)
	require.Zero(t, manyAllocs)
}

// Test flow:
//  1. Build challenge transactions with different list sizes.
//  2. Check the diff framing budget.
func TestUsageChallengeDiffListBudgets(t *testing.T) {
	tests := []struct {
		name   string
		makeTx func(int) *DevshardTx
	}{
		{"individual RPC failures", func(entries int) *DevshardTx {
			return &DevshardTx{Tx: &DevshardTx_UsageChallengeVote{UsageChallengeVote: &MsgUsageChallengeVote{
				RpcFailures: make([]*UsageChallengeRPCFailure, entries),
			}}}
		}},
		{"batch RPC failures", func(entries int) *DevshardTx {
			return &DevshardTx{Tx: &DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &MsgUsageChallengeVotes{
				RpcFailures: make([]*UsageChallengeRPCFailure, entries),
			}}}
		}},
		{"batch votes", func(entries int) *DevshardTx {
			return &DevshardTx{Tx: &DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &MsgUsageChallengeVotes{
				Votes: make([]*UsageChallengeVote, entries),
			}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atLimit := tt.makeTx(MaxGroupSize)
			overLimit := tt.makeTx(MaxGroupSize + 1)
			oneMore := tt.makeTx(1)
			t.Run("receive", func(t *testing.T) {
				atLimitWire, err := proto.Marshal(&DiffContent{Txs: []*DevshardTx{atLimit}})
				require.NoError(t, err)
				count := TxCount{Limits: DecodeLimits{Txs: 2, Entries: MaxGroupSize}}
				require.NoError(t, count.AddDiffContent(atLimitWire))
				require.Equal(t, MaxGroupSize, count.Entries)
				oneMoreWire, err := proto.Marshal(&DiffContent{Txs: []*DevshardTx{oneMore}})
				require.NoError(t, err)
				require.ErrorIs(t, count.AddDiffContent(oneMoreWire), ErrDecodeLimit)

				overLimitWire, err := proto.Marshal(&DiffContent{Txs: []*DevshardTx{overLimit}})
				require.NoError(t, err)
				count = TxCount{}
				require.ErrorIs(t, count.AddDiffContent(overLimitWire), ErrDecodeLimit)
				_, err = DecodeDiffTransactions(overLimitWire)
				require.ErrorIs(t, err, ErrDecodeLimit)
			})
			t.Run("compose", func(t *testing.T) {
				budget := NewDiffTxBudget(PeerRequestWireLimit)
				fits, err := budget.TryAdd(overLimit)
				require.ErrorIs(t, err, ErrDecodeLimit)
				require.False(t, fits)
				for range maxDiffEntries / MaxGroupSize {
					fits, err := budget.TryAdd(atLimit)
					require.NoError(t, err)
					require.True(t, fits)
				}
				fits, err = budget.TryAdd(oneMore)
				require.NoError(t, err)
				require.False(t, fits)
			})
		})
	}
}
