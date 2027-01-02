package state

import (
	"fmt"

	"devshard/signing"
	"devshard/types"
)

// See docs/state-machine.md, "Verifying a settlement".
type SettlementPayload struct {
	EscrowID                    string
	StateRootAndProtocolVersion string
	Nonce                       uint64
	Fees                        uint64
	RestHash                    []byte
	HostStats                   map[uint32]*types.HostStats
	Signatures                  map[uint32][]byte
}

func BuildSettlement(escrowID string, st types.EscrowState, signatures map[uint32][]byte, nonce uint64) (*SettlementPayload, error) {
	acc := sealedAccBytes32(st.SealedAcc)
	restHash, err := ComputeRestHashV2(st.Balance, acc, st.Inferences, st.WarmKeys, types.HeightSyncEscrowCommitFromState(&st))
	if err != nil {
		return nil, err
	}

	return &SettlementPayload{
		EscrowID:                    escrowID,
		StateRootAndProtocolVersion: st.StateRootAndProtocolVersion,
		Nonce:                       nonce,
		Fees:                        st.Fees,
		RestHash:                    restHash,
		HostStats:                   st.HostStats,
		Signatures:                  signatures,
	}, nil
}

func VerifySettlement(
	payload SettlementPayload,
	group []types.SlotAssignment,
	verifier signing.Verifier,
	warmKeys map[uint32]string,
) ([]byte, error) {
	if len(group) == 0 {
		return nil, fmt.Errorf("empty group")
	}

	if payload.StateRootAndProtocolVersion == "" {
		return nil, fmt.Errorf("empty state_root_and_protocol_version")
	}
	hostStatsHash, err := ComputeHostStatsHash(payload.HostStats)
	if err != nil {
		return nil, fmt.Errorf("compute host stats hash: %w", err)
	}
	stateRoot := ComputeStateRootFromRestHash(hostStatsHash, payload.RestHash, payload.Fees, types.PhaseSettlement, payload.StateRootAndProtocolVersion)

	sigContent := &types.StateSignatureContent{
		StateRoot: stateRoot,
		EscrowId:  payload.EscrowID,
		Nonce:     payload.Nonce,
	}
	sigData, err := deterministicMarshal.Marshal(sigContent)
	if err != nil {
		return nil, fmt.Errorf("marshal signature content: %w", err)
	}

	slotToAddr := make(map[uint32]string, len(group))
	addressSlots := make(map[string]uint32, len(group))
	for _, sa := range group {
		slotToAddr[sa.SlotID] = sa.ValidatorAddress
		addressSlots[sa.ValidatorAddress]++
	}

	verified := make(map[string]bool, len(payload.Signatures))
	totalWeight := uint32(0)

	for slotID, sig := range payload.Signatures {
		addr, err := verifier.RecoverAddress(sigData, sig)
		if err != nil {
			return nil, fmt.Errorf("recover address: %w", err)
		}

		coldAddr, ok := slotToAddr[slotID]
		if !ok {
			return nil, fmt.Errorf("slot %d not in group", slotID)
		}

		if !(signing.SlotActors{SlotKeys: slotToAddr, WarmKeys: warmKeys}).Allows(slotID, addr) {
			return nil, fmt.Errorf("signer %s not in group", addr)
		}

		if verified[coldAddr] {
			continue
		}
		verified[coldAddr] = true
		totalWeight += addressSlots[coldAddr]
	}

	required := uint32(2*len(group)/3 + 1)
	if totalWeight < required {
		return nil, fmt.Errorf("insufficient quorum: got %d, need %d", totalWeight, required)
	}

	return stateRoot, nil
}
