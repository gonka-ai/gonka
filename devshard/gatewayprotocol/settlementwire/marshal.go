// Package settlementwire maps a settlement message onto the chain's MsgSettleDevshardEscrow and marshals it. See README.md.
package settlementwire

import (
	inferencetypes "github.com/productscience/inference/x/inference/types"

	"devshard/gatewayprotocol/settlement"
)

// See devshard/docs/gateway-protocol-library.md, "Settle message on the wire".
func Marshal(settler string, message settlement.Message) ([]byte, error) {
	hostStats := make([]*inferencetypes.DevshardSettlementHostStats, 0, len(message.HostStats))
	for _, hostStat := range message.HostStats {
		hostStats = append(hostStats, chainHostStat(hostStat))
	}
	return (&inferencetypes.MsgSettleDevshardEscrow{
		Settler:                     settler,
		EscrowId:                    message.EscrowID,
		StateRoot:                   message.StateRoot,
		Nonce:                       message.Nonce,
		RestHash:                    message.RestHash,
		HostStats:                   hostStats,
		Signatures:                  chainSignatures(message.SlotSignatures),
		Fees:                        message.Fees,
		StateRootAndProtocolVersion: message.Version,
	}).Marshal()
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
