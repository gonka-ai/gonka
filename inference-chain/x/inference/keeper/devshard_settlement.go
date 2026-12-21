package keeper

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	cosmossecp "github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authztypes "github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/productscience/inference/x/inference/types"
)

const (
	// DevshardSettlementPhase is the phase byte appended to the state root preimage.
	// The chain hardcodes 0x02 (Settlement) so only fully-finalized devshard states
	// can pass verification. States at phase Active (0x00) or Finalizing (0x01)
	// produce a different hash and are rejected by the state_root mismatch check.
	DevshardSettlementPhase = byte(0x02)
)

// validateDevshardSettlementVersionApproved enforces that the settlement
// version tag is in the chain's approved-versions allowlist (when one is
// configured). An empty allowlist is permissive (used in tests / dev).
func validateDevshardSettlementVersionApproved(approved []*types.DevshardApprovedVersion, version string) error {
	if len(approved) == 0 {
		return nil
	}
	for _, v := range approved {
		if v != nil && v.Name == version {
			return nil
		}
	}
	return fmt.Errorf("settlement version %q is not listed in approved devshard versions", version)
}

// DevshardQuorumFor returns the minimum slot votes required for a given group size.
func DevshardQuorumFor(groupSize int) int {
	return 2*groupSize/3 + 1
}

// WarmKeyChecker returns true if grantee has an authz grant from granter.
type WarmKeyChecker func(granter, grantee string) (bool, error)

// VerifyDevshardSettlement verifies settlement proof: state root, signatures, quorum, cost.
// If isWarmKey is non-nil, mismatched signatures are checked against authz grants.
// params must be non-nil (includes MaxNonce). approved is the store allowlist;
// empty is permissive (tests / dev). passCount is the scoring policy from the
// version-policy store; omit it in tests to default via passCountFromApproved
// (DERIVED when the allowlist is empty or the name is missing).
func VerifyDevshardSettlement(escrow types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow, params *types.DevshardEscrowParams, approved []*types.DevshardApprovedVersion, isWarmKey WarmKeyChecker, passCount ...types.DevshardPassCount) error {
	if params == nil {
		return fmt.Errorf("devshard escrow params is required")
	}
	if escrow.Settled {
		return fmt.Errorf("escrow %d already settled", escrow.Id)
	}
	if msg.Settler != escrow.Creator {
		return fmt.Errorf("settler %s is not the escrow creator %s", msg.Settler, escrow.Creator)
	}
	if msg.StateRootAndProtocolVersion == "" {
		return fmt.Errorf("version is required")
	}
	if msg.Nonce > uint64(params.MaxNonce) {
		return fmt.Errorf("nonce %d exceeds maximum %d", msg.Nonce, params.MaxNonce)
	}
	if maxSignatures := 2 * len(escrow.Slots); len(msg.Signatures) > maxSignatures {
		return fmt.Errorf("too many signatures: got %d, maximum %d", len(msg.Signatures), maxSignatures)
	}
	const maxVersionLength = 128
	if len(msg.StateRootAndProtocolVersion) > maxVersionLength {
		return fmt.Errorf("version exceeds maximum length of %d", maxVersionLength)
	}

	if err := validateDevshardSettlementVersionApproved(approved, msg.StateRootAndProtocolVersion); err != nil {
		return err
	}

	// Recompute host_stats_hash
	hostStatsHash, err := ComputeDevshardHostStatsHash(msg.HostStats)
	if err != nil {
		return fmt.Errorf("failed to compute host stats hash: %w", err)
	}

	// Verify state_root = sha256(host_stats_hash || fees_be || rest_hash || version_hash || 0x02)
	feesBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(feesBytes, msg.Fees)
	versionHash := sha256.Sum256([]byte(msg.StateRootAndProtocolVersion))
	rootInput := make([]byte, 0, len(hostStatsHash)+len(feesBytes)+len(msg.RestHash)+len(versionHash)+1)
	rootInput = append(rootInput, hostStatsHash...)
	rootInput = append(rootInput, feesBytes...)
	rootInput = append(rootInput, msg.RestHash...)
	rootInput = append(rootInput, versionHash[:]...)
	rootInput = append(rootInput, DevshardSettlementPhase)
	expectedRoot := sha256.Sum256(rootInput)
	if len(msg.StateRoot) != 32 {
		return fmt.Errorf("state_root must be 32 bytes, got %d", len(msg.StateRoot))
	}
	if !bytes.Equal(expectedRoot[:], msg.StateRoot) {
		return fmt.Errorf("state_root mismatch")
	}

	// Build signature data using deterministic proto marshal
	sigContent := &types.DevshardStateSignatureContent{
		StateRoot: msg.StateRoot,
		EscrowId:  fmt.Sprint(escrow.Id),
		Nonce:     msg.Nonce,
	}
	sigData, err := deterministicMarshal(sigContent)
	if err != nil {
		return fmt.Errorf("failed to marshal sig content: %w", err)
	}
	sigHash := sha256.Sum256(sigData)

	// Verify signatures and count slot votes
	seenSlots := make(map[uint32]bool, len(escrow.Slots))
	for _, sig := range msg.Signatures {
		if uint64(sig.SlotId) >= uint64(len(escrow.Slots)) {
			return fmt.Errorf("slot_id %d out of range", sig.SlotId)
		}
		expectedAddr := escrow.Slots[sig.SlotId]

		recovered, err := recoverCosmosAddress(sigHash[:], sig.Signature)
		if err != nil {
			return fmt.Errorf("failed to recover address for slot %d: %w", sig.SlotId, err)
		}
		signer := recovered.String()
		if signer != expectedAddr {
			if isWarmKey == nil {
				continue
			}
			granted, err := isWarmKey(expectedAddr, signer)
			if err != nil {
				return fmt.Errorf("failed to check warm-key grant for slot %d: %w", sig.SlotId, err)
			}
			if !granted {
				continue
			}
		}

		if seenSlots[sig.SlotId] {
			return fmt.Errorf("duplicate signature for slot %d", sig.SlotId)
		}
		seenSlots[sig.SlotId] = true
	}

	// Check quorum: derived from actual slot count in escrow.
	requiredQuorum := DevshardQuorumFor(len(escrow.Slots))
	slotVotes := len(seenSlots)
	if slotVotes < requiredQuorum {
		return fmt.Errorf("insufficient quorum: %d slot votes, need %d", slotVotes, requiredQuorum)
	}

	if err := types.ValidateDevshardSettlementAccounting(escrow, msg); err != nil {
		return err
	}
	slotCount := uint64(len(escrow.Slots))
	resolvedPassCount := passCountFromApproved(approved, msg.StateRootAndProtocolVersion)
	if len(passCount) > 0 {
		resolvedPassCount = passCount[0]
	}
	passPolicy := DevshardPassPolicyFor(resolvedPassCount, escrow.ValidationRate)
	for _, hs := range msg.HostStats {
		assigned, err := types.DevshardAssignedForSettlement(msg.StateRootAndProtocolVersion, msg.Nonce, slotCount, hs)
		if err != nil {
			return err
		}
		if err := passPolicy.checkSlot(hs, assigned-uint64(hs.Missed), slotCount); err != nil {
			return fmt.Errorf("slot %d: %w", hs.SlotId, err)
		}
	}

	return nil
}

// deterministicMarshal uses gogoproto's XXX_Marshal with deterministic=true.
// This produces the same bytes as google.golang.org/protobuf's deterministic marshal
// for proto3 messages (fields serialized in field number order).
func deterministicMarshal(msg interface {
	XXX_Marshal(b []byte, deterministic bool) ([]byte, error)
}) ([]byte, error) {
	return msg.XXX_Marshal(nil, true)
}

// ComputeDevshardHostStatsHash recomputes the host stats hash from settlement host stats.
// Uses the same proto deterministic marshal as the devshard module.
func ComputeDevshardHostStatsHash(hostStats []*types.DevshardSettlementHostStats) ([]byte, error) {
	entries := make([]*types.DevshardHostStatsProto, len(hostStats))
	for i, hs := range hostStats {
		if hs == nil {
			return nil, fmt.Errorf("nil host stats at index %d", i)
		}
		entries[i] = &types.DevshardHostStatsProto{
			SlotId:               hs.SlotId,
			Missed:               hs.Missed,
			Invalid:              hs.Invalid,
			Cost:                 hs.Cost,
			RequiredValidations:  hs.RequiredValidations,
			CompletedValidations: hs.CompletedValidations,
			Validated:            hs.Validated,
			Finished:             hs.Finished,
			Cancelled:            hs.Cancelled,
			Failed:               hs.Failed,
			Assigned:             hs.Assigned,
		}
	}
	slices.SortStableFunc(entries, func(a, b *types.DevshardHostStatsProto) int {
		return cmp.Compare(a.SlotId, b.SlotId)
	})
	mapProto := &types.DevshardHostStatsMapProto{Entries: entries}
	data, err := deterministicMarshal(mapProto)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(data)
	return hash[:], nil
}

func passCountFromApproved(approved []*types.DevshardApprovedVersion, version string) types.DevshardPassCount {
	for _, v := range approved {
		if v != nil && v.Name == version {
			return v.PassCount
		}
	}
	return types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED
}

// recoverCosmosAddress recovers a Cosmos bech32 address from a secp256k1 signature.
// The signature is in go-ethereum format: [R(32) || S(32) || V(1)].
// dcrd expects [V+27(1) || R(32) || S(32)].
func recoverCosmosAddress(hash []byte, sig []byte) (sdk.AccAddress, error) {
	if len(sig) != 65 {
		return nil, fmt.Errorf("signature must be 65 bytes, got %d", len(sig))
	}

	v := sig[64]
	dcrdSig := make([]byte, 65)
	dcrdSig[0] = v + 27
	copy(dcrdSig[1:33], sig[0:32])
	copy(dcrdSig[33:65], sig[32:64])

	pubKey, _, err := ecdsa.RecoverCompact(dcrdSig, hash)
	if err != nil {
		return nil, fmt.Errorf("ecrecover failed: %w", err)
	}

	cosmosPubKey := &cosmossecp.PubKey{Key: pubKey.SerializeCompressed()}
	return sdk.AccAddress(cosmosPubKey.Address()), nil
}

func (k Keeper) HasWarmKeyGrant(ctx context.Context, granter, grantee string) (bool, error) {
	resp, err := k.AuthzKeeper.Grants(ctx, &authztypes.QueryGrantsRequest{
		Granter:    granter,
		Grantee:    grantee,
		MsgTypeUrl: types.WarmKeyGrantMarkerTypeURL,
	})
	if errors.Is(err, authztypes.ErrNoAuthorizationFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if resp == nil {
		return false, fmt.Errorf("authz grant query returned no response")
	}

	blockTime := sdk.UnwrapSDKContext(ctx).BlockTime()
	for _, grant := range resp.Grants {
		if grant.Expiration == nil || !grant.Expiration.Before(blockTime) {
			return true, nil
		}
	}
	return false, nil
}
