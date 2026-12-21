// Package settlementwire maps a settlement message onto the chain's MsgSettleDevshardEscrow and marshals it. See README.md.
package settlementwire

import (
	inferencetypes "github.com/productscience/inference/x/inference/types"

	"devshard/gatewayprotocol/settlement"
)

// Marshal encodes message as the MsgSettleDevshardEscrow that settler signs.
func Marshal(settler string, message settlement.Message) ([]byte, error) {
	return ToProto(settler, message).Marshal()
}

// ToProto maps the same fields for preflight validation and transaction encoding.
func ToProto(settler string, message settlement.Message) *inferencetypes.MsgSettleDevshardEscrow {
	hostStats := make([]*inferencetypes.DevshardSettlementHostStats, 0, len(message.HostStats))
	for _, hostStat := range message.HostStats {
		hostStats = append(hostStats, chainHostStat(hostStat))
	}
	return &inferencetypes.MsgSettleDevshardEscrow{
		Settler:                     settler,
		EscrowId:                    message.EscrowID,
		StateRoot:                   message.StateRoot,
		Nonce:                       message.Nonce,
		RestHash:                    message.RestHash,
		HostStats:                   hostStats,
		Signatures:                  chainSignatures(message.SlotSignatures),
		Fees:                        message.Fees,
		StateRootAndProtocolVersion: message.Version,
	}
}

func chainHostStat(hostStat settlement.HostStat) *inferencetypes.DevshardSettlementHostStats {
	return &inferencetypes.DevshardSettlementHostStats{
		SlotId:               hostStat.SlotID,
		Missed:               hostStat.Missed,
		Invalid:              hostStat.Invalid,
		Cost:                 hostStat.Cost,
		RequiredValidations:  hostStat.RequiredValidations,
		CompletedValidations: hostStat.CompletedValidations,
		Validated:            hostStat.Validated,
		Finished:             hostStat.Finished,
		Assigned:             hostStat.Assigned,
	}
}

func chainSignatures(signatures []settlement.SlotSignature) []*inferencetypes.DevshardSlotSignature {
	chainSlotSignatures := make([]*inferencetypes.DevshardSlotSignature, 0, len(signatures))
	for _, slotSignature := range signatures {
		chainSlotSignatures = append(chainSlotSignatures, &inferencetypes.DevshardSlotSignature{
			SlotId:    slotSignature.SlotID,
			Signature: slotSignature.Signature,
		})
	}
	return chainSlotSignatures
}
