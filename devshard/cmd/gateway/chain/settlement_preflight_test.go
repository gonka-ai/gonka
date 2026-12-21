package chain

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	gproto "google.golang.org/protobuf/proto"

	"devshard/gatewayprotocol/settlement"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

func accountingSettlement(t *testing.T) (EscrowInfo, settlement.Message) {
	t.Helper()
	host := fixedSigner(t).Address()
	return EscrowInfo{
		EscrowID: "123", Balance: 1_000_000, Slots: []string{host, host, host, host}, CreateDevshardFee: 10, FeePerNonce: 7,
	}, settlement.Message{
		EscrowID: 123, Version: "v7", Nonce: 20, Fees: 24, RestHash: make([]byte, 32),
		HostStats: []settlement.HostStat{{SlotID: 0}, {SlotID: 1, Assigned: 2, Missed: 1, Cost: 100}, {SlotID: 2}, {SlotID: 3}},
	}
}

func signAccountingSettlement(t *testing.T, escrow EscrowInfo, input *settlement.Message) {
	t.Helper()
	host := fixedSigner(t)
	payload := state.SettlementPayload{
		EscrowID: escrow.EscrowID, StateRootAndProtocolVersion: input.Version, Nonce: input.Nonce,
		Fees: input.Fees, RestHash: input.RestHash, HostStats: make(map[uint32]*types.HostStats), Signatures: make(map[uint32][]byte),
	}
	for _, hs := range input.HostStats {
		payload.HostStats[hs.SlotID] = &types.HostStats{
			Assigned: hs.Assigned, Missed: hs.Missed, Invalid: hs.Invalid, Cost: hs.Cost,
			RequiredValidations: hs.RequiredValidations, CompletedValidations: hs.CompletedValidations, Validated: hs.Validated, Finished: hs.Finished,
		}
	}
	root, err := settlement.Root(payload)
	require.NoError(t, err)
	data, err := gproto.MarshalOptions{Deterministic: true}.Marshal(&types.StateSignatureContent{StateRoot: root, EscrowId: escrow.EscrowID, Nonce: input.Nonce})
	require.NoError(t, err)
	sig, err := host.Sign(data)
	require.NoError(t, err)
	group := make([]types.SlotAssignment, len(escrow.Slots))
	input.StateRoot, input.SlotSignatures = root, nil
	for slotID, address := range escrow.Slots {
		group[slotID] = types.SlotAssignment{SlotID: uint32(slotID), ValidatorAddress: address}
		payload.Signatures[uint32(slotID)] = sig
		input.SlotSignatures = append(input.SlotSignatures, settlement.SlotSignature{SlotID: uint32(slotID), Signature: sig})
	}
	_, err = state.VerifySettlement(payload, group, signing.NewSecp256k1Verifier(), nil)
	require.NoError(t, err)
}

func commitEveryBroadcast(transport *fakeTransport) {
	transport.onTx = func(int) {
		for _, sent := range transport.broadcasts() {
			transport.setTx(txHashFromBytes(sent), TxResult{})
		}
	}
}

// Test flow:
//  1. Build settlements with incorrect fees or slot statistics and valid root and quorum proofs.
//  2. Submit each settlement through the gateway transaction client.
//  3. Verify accounting validation returns the expected error before preparation or broadcast.
func TestSettleEscrowRejectsInvalidAccountingBeforeBroadcast(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*settlement.Message)
		want   string
	}{
		{name: "wrong fee", mutate: func(input *settlement.Message) { input.Fees++ }, want: "fees do not match"},
		{name: "missing slot", mutate: func(input *settlement.Message) { input.HostStats = input.HostStats[:3] }, want: "every slot"},
		{name: "routing bound", mutate: func(input *settlement.Message) {
			input.HostStats[1].Assigned, input.Fees = 6, 52
		}, want: "routing upper bound"},
		{name: "out of range slot", mutate: func(input *settlement.Message) { input.HostStats[3].SlotID = 4 }, want: "out of range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			escrow, input := accountingSettlement(t)
			tc.mutate(&input)
			signAccountingSettlement(t, escrow, &input)
			transport := newFakeTransport()
			transport.escrow, transport.escrowRaw = escrow, true
			commitEveryBroadcast(transport)
			prepared := false
			_, err := newFakeTxClient(t, transport).SettleEscrow(t.Context(), fixedSigner(t), input, nil, func(string) error { prepared = true; return nil })
			require.ErrorContains(t, err, tc.want)
			require.False(t, prepared)
			require.Empty(t, transport.broadcasts())
		})
	}
}

// Test flow:
//  1. Build signed settlements using legacy and current numeric protocol accounting rules.
//  2. Return the matching frozen escrow terms and accept every broadcast in the fake transport.
//  3. Verify each valid settlement broadcasts exactly once.
func TestSettleEscrowAcceptsVersionedAccounting(t *testing.T) {
	for _, version := range []string{"v6", "v7", "v7.0.1", "v8"} {
		t.Run(version, func(t *testing.T) {
			escrow, input := accountingSettlement(t)
			input.Version = version
			if version == "v6" {
				input.HostStats[1].Assigned, input.Fees = 0, 73
			}
			signAccountingSettlement(t, escrow, &input)
			transport := newFakeTransport()
			transport.escrow, transport.escrowRaw = escrow, true
			commitEveryBroadcast(transport)
			_, err := newFakeTxClient(t, transport).SettleEscrow(t.Context(), fixedSigner(t), input, nil, nil)
			require.NoError(t, err)
			require.Len(t, transport.broadcasts(), 1)
		})
	}
}

// Test flow:
//  1. Return either a missing escrow or a failed escrow read for a signed settlement.
//  2. Attempt to settle through the gateway transaction client.
//  3. Verify the attempt stops before preparation and broadcast and preserves the read error when present.
func TestSettleEscrowRequiresTheEscrowReadBeforeBroadcast(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
	}{{name: "missing"}, {name: "read failed", failure: errTransportRefused}} {
		t.Run(tc.name, func(t *testing.T) {
			_, input := accountingSettlement(t)
			transport := newFakeTransport()
			transport.escrowErr = tc.failure
			commitEveryBroadcast(transport)
			prepared := false
			_, err := newFakeTxClient(t, transport).SettleEscrow(t.Context(), fixedSigner(t), input, nil, func(string) error { prepared = true; return nil })
			require.Error(t, err)
			if tc.failure != nil {
				require.True(t, errors.Is(err, tc.failure))
			}
			require.False(t, prepared)
			require.Empty(t, transport.broadcasts())
		})
	}
}

// Test flow:
//  1. Supply previously read escrow terms and make any additional escrow query fail.
//  2. Settle valid, invalid-fee and mismatched-escrow payloads through the transaction client.
//  3. Verify preflight uses the supplied terms and only a valid payload reaches preparation and broadcast.
func TestSettleEscrowReusesPreviouslyReadTerms(t *testing.T) {
	for _, testCase := range []struct {
		name                   string
		wrongFees, wrongEscrow bool
		want                   string
	}{
		{name: "valid"},
		{name: "fee mismatch", wrongFees: true, want: "fees do not match"},
		{name: "different escrow", wrongEscrow: true, want: "does not match settlement escrow"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			escrow, input := accountingSettlement(t)
			if testCase.wrongFees {
				input.Fees++
			}
			if testCase.wrongEscrow {
				escrow.EscrowID = "456"
			}
			transport := newFakeTransport()
			transport.escrowErr = errTransportRefused
			commitEveryBroadcast(transport)
			prepared := false
			_, err := newFakeTxClient(t, transport).SettleEscrow(t.Context(), fixedSigner(t), input, &escrow, func(string) error { prepared = true; return nil })
			if testCase.want != "" {
				require.ErrorContains(t, err, testCase.want)
				require.False(t, prepared)
				require.Empty(t, transport.broadcasts())
			} else {
				require.NoError(t, err)
				require.True(t, prepared)
				require.Len(t, transport.broadcasts(), 1)
			}
			require.Zero(t, transport.escrowReads)
		})
	}
}
