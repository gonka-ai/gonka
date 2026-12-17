package accounting

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

type inferenceFeeEscrowFixture struct {
	id           string
	participants []string
	assigned     uint64
	feePerStart  uint64
}

func observeInferenceFeeEscrow(t *testing.T, book *Book, fixture inferenceFeeEscrowFixture) {
	t.Helper()
	slots := make([]types.SlotAssignment, len(fixture.participants))
	for slotID, participant := range fixture.participants {
		slots[slotID] = types.SlotAssignment{SlotID: uint32(slotID), ValidatorAddress: participant}
	}
	require.NoError(t, book.OpenEscrow(EscrowMetadata{
		EscrowID: fixture.id, Model: testModel, CreationEpoch: testEpoch, Slots: slots,
	}))
	require.NoError(t, book.ObserveLatestNonce(fixture.id, fixture.assigned*uint64(len(slots))))
	require.NoError(t, book.ObserveCharging(fixture.id, fixture.feePerStart, 0))
	for slotID := range slots {
		require.NoError(t, book.ObserveHostStats(fixture.id, uint32(slotID), types.HostStats{Assigned: fixture.assigned}))
	}
}

func requireInferenceFeeReport(t *testing.T, report any, fee uint64, overflow bool) {
	t.Helper()
	encoded, err := json.Marshal(report)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))
	if overflow {
		_, reported := fields["inference_fee_overflow"]
		require.True(t, reported, "overflow must be explicit in the JSON report")
		require.JSONEq(t, "true", string(fields["inference_fee_overflow"]))
		_, numericFeeReported := fields["inference_fee"]
		require.False(t, numericFeeReported, "an unavailable or zero fee must not have a numeric JSON value")
		return
	}
	_, overflowReported := fields["inference_fee_overflow"]
	require.False(t, overflowReported, "a representable fee must not have an overflow flag")
	if fee == 0 {
		_, numericFeeReported := fields["inference_fee"]
		require.False(t, numericFeeReported, "an unavailable or zero fee must not have a numeric JSON value")
		return
	}
	var actual uint64
	require.NoError(t, json.Unmarshal(fields["inference_fee"], &actual))
	require.Equal(t, fee, actual)
}

// Test flow:
//  1. Observe signed Start counts and fees covering product overflow, the uint64 boundary and zero Starts.
//  2. Query slot, participant and epoch reports.
//  3. Verify exact representable fees and an explicit overflow flag without an invalid numeric fee.
func TestInferenceFeeCheckedProduct(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		assigned, fee uint64
		wantFee       uint64
		wantOverflow  bool
	}{
		{name: "product overflow", assigned: 2, fee: uint64(1) << 63, wantOverflow: true},
		{name: "last representable fee", assigned: 1, fee: math.MaxUint64, wantFee: math.MaxUint64},
		{name: "zero Starts", fee: math.MaxUint64},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			book := NewBook(func() time.Time { return time.Unix(0, 0).UTC() })
			observeInferenceFeeEscrow(t, book, inferenceFeeEscrowFixture{
				id: "escrow", participants: []string{"host"}, assigned: testCase.assigned, feePerStart: testCase.fee,
			})
			records := book.Query(QueryFilter{})
			require.Len(t, records, 1)
			require.Len(t, records[0].Slots, 1)
			requireInferenceFeeReport(t, records[0].Slots[0], testCase.wantFee, testCase.wantOverflow)
			requireInferenceFeeReport(t, records[0], testCase.wantFee, testCase.wantOverflow)
			epochs := book.Epochs(QueryFilter{})
			require.Len(t, epochs, 1)
			requireInferenceFeeReport(t, epochs[0], testCase.wantFee, testCase.wantOverflow)
		})
	}
}

// Test flow:
//  1. Observe individually representable slot fees across slots, escrows and participants.
//  2. Aggregate them into participant and epoch reports at and beyond the uint64 boundary.
//  3. Verify overflow propagates and a later valid fee never turns an invalid total into a partial sum.
func TestInferenceFeeCheckedAggregation(t *testing.T) {
	const halfRange = uint64(1) << 63
	for _, testCase := range []struct {
		name                string
		escrows             []inferenceFeeEscrowFixture
		participants        int
		participantFee      uint64
		participantOverflow bool
		epochFee            uint64
		epochOverflow       bool
	}{
		{
			name: "slots of one participant", participants: 1, participantOverflow: true, epochOverflow: true,
			escrows: []inferenceFeeEscrowFixture{{id: "one", participants: []string{"host", "host"}, assigned: 1, feePerStart: halfRange}},
		},
		{
			name: "escrows of one participant", participants: 1, participantOverflow: true, epochOverflow: true,
			escrows: []inferenceFeeEscrowFixture{
				{id: "one", participants: []string{"host"}, assigned: 1, feePerStart: halfRange},
				{id: "two", participants: []string{"host"}, assigned: 1, feePerStart: halfRange},
			},
		},
		{
			name: "participants of one epoch", participants: 2, participantFee: halfRange, epochOverflow: true,
			escrows: []inferenceFeeEscrowFixture{
				{id: "one", participants: []string{"first"}, assigned: 1, feePerStart: halfRange},
				{id: "two", participants: []string{"second"}, assigned: 1, feePerStart: halfRange},
			},
		},
		{
			name: "last representable total", participants: 1, participantFee: math.MaxUint64, epochFee: math.MaxUint64,
			escrows: []inferenceFeeEscrowFixture{
				{id: "one", participants: []string{"host"}, assigned: 1, feePerStart: halfRange - 1},
				{id: "two", participants: []string{"host"}, assigned: 1, feePerStart: halfRange},
			},
		},
		{
			name: "valid fee after overflow", participants: 1, participantOverflow: true, epochOverflow: true,
			escrows: []inferenceFeeEscrowFixture{
				{id: "first", participants: []string{"host"}, assigned: 1, feePerStart: halfRange},
				{id: "second", participants: []string{"host"}, assigned: 1, feePerStart: halfRange},
				{id: "third", participants: []string{"host"}, assigned: 1, feePerStart: 7},
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			book := NewBook(func() time.Time { return time.Unix(0, 0).UTC() })
			slotFees := make(map[string]uint64, len(testCase.escrows))
			for _, escrow := range testCase.escrows {
				observeInferenceFeeEscrow(t, book, escrow)
				slotFees[escrow.id] = escrow.feePerStart
			}
			records := book.Query(QueryFilter{})
			require.Len(t, records, testCase.participants)
			for _, record := range records {
				requireInferenceFeeReport(t, record, testCase.participantFee, testCase.participantOverflow)
				for _, slot := range record.Slots {
					fee, found := slotFees[slot.EscrowID]
					require.True(t, found)
					requireInferenceFeeReport(t, slot, fee, false)
				}
			}
			epochs := book.Epochs(QueryFilter{})
			require.Len(t, epochs, 1)
			requireInferenceFeeReport(t, epochs[0], testCase.epochFee, testCase.epochOverflow)
		})
	}
}

// Test flow:
//  1. Persist counts and fees that individually fit SQLite but whose product exceeds uint64.
//  2. Restore the ledger and verify the report still marks the fee unavailable.
//  3. Correct the observed count and verify a fresh report returns the exact fee without an overflow flag.
func TestInferenceFeeOverflowAfterRestartAndCorrection(t *testing.T) {
	const factor = uint64(1) << 32
	book := NewBook(func() time.Time { return time.Unix(0, 0).UTC() })
	observeInferenceFeeEscrow(t, book, inferenceFeeEscrowFixture{
		id: "escrow", participants: []string{"host"}, assigned: factor, feePerStart: factor,
	})
	restored := saveAndReload(t, book, openTestStore(t))
	records := restored.Query(QueryFilter{})
	require.Len(t, records, 1)
	requireInferenceFeeReport(t, records[0], 0, true)
	require.NoError(t, restored.ObserveHostStats("escrow", 0, types.HostStats{Assigned: 1}))
	records = restored.Query(QueryFilter{})
	require.Len(t, records, 1)
	requireInferenceFeeReport(t, records[0], factor, false)
}
