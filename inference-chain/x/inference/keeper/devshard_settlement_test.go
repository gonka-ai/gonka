package keeper_test

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"slices"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	dcrdsecp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	dcrdecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

const settlementVersion = "dev"

// devshardSettlementRootTagV2 matches devshard's v2 state-root tag
// (devshard v2 state-root tag). Used only
// in tests that exercise ApprovedVersions + version-hash preimage behavior.
const devshardSettlementRootTagV2 = "v2"

func testDevshardEscrowParams() *types.DevshardEscrowParams {
	return &types.DevshardEscrowParams{MaxNonce: types.DefaultDevshardMaxNonce}
}

// cosmosAddressFromDcrdKey derives the Cosmos bech32 address from a dcrd private key.
func cosmosAddressFromDcrdKey(key *dcrdsecp.PrivateKey) sdk.AccAddress {
	cosmosPubKey := &secp256k1.PubKey{Key: key.PubKey().SerializeCompressed()}
	return sdk.AccAddress(cosmosPubKey.Address())
}

// signGoEthFormat signs a hash and returns the go-ethereum format [R(32)||S(32)||V(1)].
// dcrd SignCompact returns [V+27(1)||R(32)||S(32)], so we convert.
func signGoEthFormat(key *dcrdsecp.PrivateKey, hash []byte) ([]byte, error) {
	dcrdSig := dcrdecdsa.SignCompact(key, hash, false)
	if len(dcrdSig) != 65 {
		return nil, fmt.Errorf("unexpected sig len %d", len(dcrdSig))
	}
	// dcrd: [V+27(1) || R(32) || S(32)]
	// go-ethereum: [R(32) || S(32) || V(1)]
	goEthSig := make([]byte, 65)
	copy(goEthSig[0:32], dcrdSig[1:33])   // R
	copy(goEthSig[32:64], dcrdSig[33:65]) // S
	goEthSig[64] = dcrdSig[0] - 27        // V
	return goEthSig, nil
}

func buildSettlementTestData(
	t *testing.T,
	escrow types.DevshardEscrow,
	keys []*dcrdsecp.PrivateKey,
	hostStats []*types.DevshardSettlementHostStats,
	fees uint64,
) *types.MsgSettleDevshardEscrow {
	return buildSettlementTestDataWithNonce(t, escrow, keys, hostStats, fees, 42)
}

func buildSettlementTestDataWithNonce(
	t *testing.T,
	escrow types.DevshardEscrow,
	keys []*dcrdsecp.PrivateKey,
	hostStats []*types.DevshardSettlementHostStats,
	fees uint64,
	nonce uint64,
) *types.MsgSettleDevshardEscrow {
	t.Helper()

	entries := make([]*types.DevshardHostStatsProto, len(hostStats))
	for i, hs := range hostStats {
		entries[i] = &types.DevshardHostStatsProto{
			SlotId: hs.SlotId, Missed: hs.Missed, Invalid: hs.Invalid,
			Cost: hs.Cost, RequiredValidations: hs.RequiredValidations,
			CompletedValidations: hs.CompletedValidations,
			Validated:            hs.Validated,
			Finished:             hs.Finished,
			Cancelled:            hs.Cancelled,
			Failed:               hs.Failed,
			Assigned:             hs.Assigned,
		}
	}
	slices.SortFunc(entries, func(a, b *types.DevshardHostStatsProto) int {
		return cmp.Compare(a.SlotId, b.SlotId)
	})
	mapProto := &types.DevshardHostStatsMapProto{Entries: entries}
	hostStatsData, err := mapProto.XXX_Marshal(nil, true)
	require.NoError(t, err)
	hostStatsHash := sha256.Sum256(hostStatsData)

	restHash := sha256.Sum256([]byte("rest_data"))
	feesBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(feesBytes, fees)
	versionHash := sha256.Sum256([]byte(settlementVersion))

	rootInput := make([]byte, 0, 105)
	rootInput = append(rootInput, hostStatsHash[:]...)
	rootInput = append(rootInput, feesBytes...)
	rootInput = append(rootInput, restHash[:]...)
	rootInput = append(rootInput, versionHash[:]...)
	rootInput = append(rootInput, 0x02)
	stateRoot := sha256.Sum256(rootInput)

	sigContent := &types.DevshardStateSignatureContent{
		StateRoot: stateRoot[:],
		EscrowId:  fmt.Sprint(escrow.Id),
		Nonce:     nonce,
	}
	sigData, err := sigContent.XXX_Marshal(nil, true)
	require.NoError(t, err)
	sigHash := sha256.Sum256(sigData)

	var sigs []*types.DevshardSlotSignature
	for i, key := range keys {
		sig, err := signGoEthFormat(key, sigHash[:])
		require.NoError(t, err)
		sigs = append(sigs, &types.DevshardSlotSignature{
			SlotId:    uint32(i),
			Signature: sig,
		})
	}

	return &types.MsgSettleDevshardEscrow{
		Settler:                     escrow.Creator,
		EscrowId:                    escrow.Id,
		StateRootAndProtocolVersion: settlementVersion,
		StateRoot:                   stateRoot[:],
		Nonce:                       nonce,
		Fees:                        fees,
		RestHash:                    restHash[:],
		HostStats:                   hostStats,
		Signatures:                  sigs,
	}
}

// buildSettlementTestDataWithVersion constructs a settlement message tagged
// with the supplied version (e.g. "v1", "v2"). The chain treats rest_hash as
// opaque for every version. The version tag is folded into the state-root
// preimage, and v7 and later also use exact Assigned accounting.
func buildSettlementTestDataWithVersion(
	t *testing.T,
	escrow types.DevshardEscrow,
	keys []*dcrdsecp.PrivateKey,
	hostStats []*types.DevshardSettlementHostStats,
	fees uint64,
	nonce uint64,
	version string,
) *types.MsgSettleDevshardEscrow {
	t.Helper()

	entries := make([]*types.DevshardHostStatsProto, len(hostStats))
	for i, hs := range hostStats {
		entries[i] = &types.DevshardHostStatsProto{
			SlotId: hs.SlotId, Missed: hs.Missed, Invalid: hs.Invalid,
			Cost: hs.Cost, RequiredValidations: hs.RequiredValidations,
			CompletedValidations: hs.CompletedValidations,
			Validated:            hs.Validated,
			Finished:             hs.Finished,
			Cancelled:            hs.Cancelled,
			Failed:               hs.Failed,
			Assigned:             hs.Assigned,
		}
	}
	slices.SortFunc(entries, func(a, b *types.DevshardHostStatsProto) int {
		return cmp.Compare(a.SlotId, b.SlotId)
	})
	mapProto := &types.DevshardHostStatsMapProto{Entries: entries}
	hostStatsData, err := mapProto.XXX_Marshal(nil, true)
	require.NoError(t, err)
	hostStatsHash := sha256.Sum256(hostStatsData)

	restHash := sha256.Sum256([]byte("rest_data"))
	feesBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(feesBytes, fees)
	versionHash := sha256.Sum256([]byte(version))

	rootInput := make([]byte, 0, len(hostStatsHash)+8+len(restHash)+len(versionHash)+1)
	rootInput = append(rootInput, hostStatsHash[:]...)
	rootInput = append(rootInput, feesBytes...)
	rootInput = append(rootInput, restHash[:]...)
	rootInput = append(rootInput, versionHash[:]...)
	rootInput = append(rootInput, keeper.DevshardSettlementPhase)
	stateRoot := sha256.Sum256(rootInput)

	sigContent := &types.DevshardStateSignatureContent{
		StateRoot: stateRoot[:],
		EscrowId:  fmt.Sprint(escrow.Id),
		Nonce:     nonce,
	}
	sigData, err := sigContent.XXX_Marshal(nil, true)
	require.NoError(t, err)
	sigHash := sha256.Sum256(sigData)

	var sigs []*types.DevshardSlotSignature
	for i, key := range keys {
		sig, err := signGoEthFormat(key, sigHash[:])
		require.NoError(t, err)
		sigs = append(sigs, &types.DevshardSlotSignature{
			SlotId:    uint32(i),
			Signature: sig,
		})
	}

	return &types.MsgSettleDevshardEscrow{
		Settler:                     escrow.Creator,
		EscrowId:                    escrow.Id,
		StateRootAndProtocolVersion: version,
		StateRoot:                   stateRoot[:],
		Nonce:                       nonce,
		Fees:                        fees,
		RestHash:                    restHash[:],
		HostStats:                   hostStats,
		Signatures:                  sigs,
	}
}

func generateDevshardKeys(t *testing.T, n int) ([]*dcrdsecp.PrivateKey, []string) {
	t.Helper()
	keys := make([]*dcrdsecp.PrivateKey, n)
	slots := make([]string, n)
	for i := 0; i < n; i++ {
		key, err := dcrdsecp.GeneratePrivateKey()
		require.NoError(t, err)
		keys[i] = key
		slots[i] = cosmosAddressFromDcrdKey(key).String()
	}
	return keys, slots
}

func makeHostStats(n int, costPerSlot uint64) []*types.DevshardSettlementHostStats {
	stats := make([]*types.DevshardSettlementHostStats, n)
	for i := 0; i < n; i++ {
		stats[i] = &types.DevshardSettlementHostStats{
			SlotId:               uint32(i),
			Cost:                 costPerSlot,
			RequiredValidations:  10,
			CompletedValidations: 9,
		}
	}
	return stats
}

func TestVerifyDevshardSettlement_HappyPath(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)
}

func TestVerifyDevshardSettlement_AlreadySettled(t *testing.T) {
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Settled: true}
	msg := &types.MsgSettleDevshardEscrow{Settler: "gonka1creator", EscrowId: 1}
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already settled")
}

func TestVerifyDevshardSettlement_WrongSettler(t *testing.T) {
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator"}
	msg := &types.MsgSettleDevshardEscrow{Settler: "gonka1wrong", EscrowId: 1}
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not the escrow creator")
}

func TestVerifyDevshardSettlement_VersionTooLong(t *testing.T) {
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator"}
	msg := &types.MsgSettleDevshardEscrow{Settler: "gonka1creator", EscrowId: 1, StateRootAndProtocolVersion: string(make([]byte, 129))}
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "version exceeds maximum length")
}

func TestVerifyDevshardSettlement_InsufficientQuorum(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)
	msg.Signatures = msg.Signatures[:10] // below quorum of 11

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient quorum")
}

func TestVerifyDevshardSettlement_CostExceedsAmount(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 1_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 1_000_000_000) // 16 GNK total > 1 GNK
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds escrow amount")
}

func TestVerifyDevshardSettlement_FeesExceedAmount(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 1_000_000_000, Slots: slots,
	}
	// cost + fees = 1_000_000_001
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 50_000_000) // total 800M
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 200_000_001)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds escrow amount")
}

func TestVerifyDevshardSettlement_NonceExceedsLimit(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestDataWithNonce(t, escrow, keys, hostStats, 0, uint64(types.DefaultDevshardMaxNonce)+1)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds maximum")
}

func TestVerifyDevshardSettlement_MissedExceedsAssignedPerSlot(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	hostStats[0].Missed = 3
	msg := buildSettlementTestDataWithNonce(t, escrow, keys, hostStats, 0, 32)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "missed count")
}

func TestVerifyDevshardSettlement_InvalidExceedsCompletedPerSlot(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	hostStats[0].Missed = 1
	hostStats[0].Invalid = 2
	msg := buildSettlementTestDataWithNonce(t, escrow, keys, hostStats, 0, 32)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid count")
}

func TestVerifyDevshardSettlement_RemainderSlotMissedAllowed(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	hostStats[1].Missed = 2 // nonce 19 => slot 1 is one of the remainder slots
	msg := buildSettlementTestDataWithNonce(t, escrow, keys, hostStats, 0, 19)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)
}

func TestVerifyDevshardSettlement_NonRemainderSlotMissedRejected(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	hostStats[0].Missed = 2 // nonce 19 => slot 0 only gets nonce 16
	msg := buildSettlementTestDataWithNonce(t, escrow, keys, hostStats, 0, 19)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "missed count")
}

func TestVerifyDevshardSettlement_InvalidSignature(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))

	// Replace slot 0's address with a different key
	wrongKey, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	slots[0] = cosmosAddressFromDcrdKey(wrongKey).String()

	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)

	msg.Signatures = msg.Signatures[:keeper.DevshardQuorumFor(len(slots))]
	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient quorum")
}

func TestVerifyDevshardSettlement_WarmKeyAccepted(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	// Generate keys for signing (these are the "warm keys")
	warmKeys, _ := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))

	// Generate different keys for the slot addresses (cold keys)
	coldKeys, coldSlots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	_ = coldKeys // cold keys are not used for signing, only for slot addresses

	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: coldSlots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)

	// Build settlement with warm keys signing
	msg := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)

	// Without warm key checker, should fail
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient quorum")

	// With warm key checker that accepts all pairings, should pass
	acceptAllWarmKeys := func(granter, grantee string) (bool, error) {
		// Accept if grantee is one of the warm key addresses
		for _, wk := range warmKeys {
			if cosmosAddressFromDcrdKey(wk).String() == grantee {
				return true, nil
			}
		}
		return false, nil
	}
	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, acceptAllWarmKeys, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)
}

func TestVerifyDevshardSettlement_WarmKeyRejected(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	warmKeys, _ := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	_, coldSlots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))

	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: coldSlots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)

	// Warm key checker that rejects all
	rejectAll := func(granter, grantee string) (bool, error) {
		return false, nil
	}
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, rejectAll, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient quorum")
}

func revokedWarmKeyChecker(warmKeys []*dcrdsecp.PrivateKey, coldSlots []string, revokedSlot int) keeper.WarmKeyChecker {
	return func(granter, grantee string) (bool, error) {
		for i, wk := range warmKeys {
			if cosmosAddressFromDcrdKey(wk).String() == grantee && coldSlots[i] == granter {
				return i != revokedSlot, nil
			}
		}
		return false, nil
	}
}

func TestVerifyDevshardSettlement_RevokedWarmKeySkipped(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	warmKeys, _ := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	_, coldSlots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: coldSlots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, revokedWarmKeyChecker(warmKeys, coldSlots, 1), types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)
}

func TestVerifyDevshardSettlement_RevokedWarmKeyBelowQuorum(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	warmKeys, _ := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	_, coldSlots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: coldSlots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)
	msg.Signatures = msg.Signatures[:keeper.DevshardQuorumFor(len(coldSlots))]

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, revokedWarmKeyChecker(warmKeys, coldSlots, 1), types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient quorum")
}

func TestVerifyDevshardSettlement_SkippedSignatureKeepsHardErrors(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	warmKeys, _ := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	_, coldSlots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: coldSlots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	checker := revokedWarmKeyChecker(warmKeys, coldSlots, 1)

	dup := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)
	dup.Signatures = append(dup.Signatures, dup.Signatures[1])
	err := keeper.VerifyDevshardSettlement(escrow, dup, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)

	dup.Signatures = append(dup.Signatures, dup.Signatures[0])
	err = keeper.VerifyDevshardSettlement(escrow, dup, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.ErrorContains(t, err, "duplicate signature for slot 0")

	bad := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)
	badSignature := bad.Signatures[1]
	last := len(bad.Signatures) - 1
	bad.Signatures[1], bad.Signatures[last] = bad.Signatures[last], badSignature
	badSignature.Signature = badSignature.Signature[:64]
	err = keeper.VerifyDevshardSettlement(escrow, bad, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.ErrorContains(t, err, "failed to recover address for slot 1")

	badSignature.Signature = make([]byte, 65)
	err = keeper.VerifyDevshardSettlement(escrow, bad, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.ErrorContains(t, err, "ecrecover failed")

	badSignature.SlotId = uint32(len(escrow.Slots))
	err = keeper.VerifyDevshardSettlement(escrow, bad, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.ErrorContains(t, err, "out of range")
}

func TestVerifyDevshardSettlement_RevokedWarmKeyReplacement(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	warmKeys, _ := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	coldKeys, coldSlots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: coldSlots}
	hostStats := makeHostStats(len(coldSlots), 100_000_000)
	msg := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)
	cold := buildSettlementTestData(t, escrow, coldKeys, hostStats, 0)
	checker := revokedWarmKeyChecker(warmKeys, coldSlots, 1)

	msg.Signatures = msg.Signatures[:keeper.DevshardQuorumFor(len(coldSlots))]
	msg.Signatures = append(msg.Signatures, cold.Signatures[1])
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED))

	last := len(msg.Signatures) - 1
	msg.Signatures[1], msg.Signatures[last] = msg.Signatures[last], msg.Signatures[1]
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED))
}

func TestVerifyDevshardSettlement_SignatureLimit(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	coldKeys, coldSlots := generateDevshardKeys(t, 3)
	warmKeys, _ := generateDevshardKeys(t, len(coldSlots))
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: coldSlots}
	hostStats := makeHostStats(len(coldSlots), 100_000_000)
	msg := buildSettlementTestData(t, escrow, coldKeys, hostStats, 0)
	stale := buildSettlementTestData(t, escrow, warmKeys, hostStats, 0)

	msg.Signatures = append(msg.Signatures, stale.Signatures...)
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED))

	msg.Signatures = append(msg.Signatures, stale.Signatures[0])
	msg.Signatures[0].Signature = nil
	require.ErrorContains(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED),
		"too many signatures: got 7, maximum 6")
}

// Mainnet hosts hold several slots and sign every one with the same warm key.
func TestVerifyDevshardSettlement_WarmKeyGrantCheckedOncePerHost(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	const hosts, groupSize = 4, int(types.DefaultDevshardGroupSize)
	warm, _ := generateDevshardKeys(t, hosts)
	_, cold := generateDevshardKeys(t, hosts)
	slots := make([]string, groupSize)
	keys := make([]*dcrdsecp.PrivateKey, groupSize)
	for i := range slots {
		slots[i], keys[i] = cold[i%hosts], warm[i%hosts]
	}
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots}
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(groupSize, 100_000_000), 0)

	granted := map[[2]string]bool{}
	for i := 0; i < hosts; i++ {
		granted[[2]string{cold[i], cosmosAddressFromDcrdKey(warm[i]).String()}] = true
	}
	calls := 0
	checker := func(granter, grantee string) (bool, error) {
		calls++
		return granted[[2]string{granter, grantee}], nil
	}
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED))
	require.Equal(t, hosts, calls)

	// The grant is per host: host 1 signing with host 0's warm key gets no votes, checked once too.
	for i := 1; i < groupSize; i += hosts {
		keys[i] = warm[0]
	}
	msg = buildSettlementTestData(t, escrow, keys, makeHostStats(groupSize, 100_000_000), 0)
	msg.Signatures = msg.Signatures[1 : groupSize-1]
	calls = 0
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, checker, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.ErrorContains(t, err, "insufficient quorum: 10 slot votes, need 11")
	require.Equal(t, hosts, calls)
}

func TestVerifyDevshardSettlement_DuplicateSignerMultiSlot(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	// One validator owns all 16 slots
	key, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	addr := cosmosAddressFromDcrdKey(key).String()

	slots := make([]string, int(types.DefaultDevshardGroupSize))
	for i := range slots {
		slots[i] = addr
	}

	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)

	// Sign all 16 slots with the same key -- each signature counts as 1 slot vote
	keys := make([]*dcrdsecp.PrivateKey, int(types.DefaultDevshardGroupSize))
	for i := range keys {
		keys[i] = key
	}
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err) // 16 slot votes >= 11 quorum
}

func TestComputeDevshardHostStatsHash_Deterministic(t *testing.T) {
	stats := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Missed: 1, Invalid: 0, Cost: 100, RequiredValidations: 10, CompletedValidations: 9},
		{SlotId: 1, Missed: 0, Invalid: 1, Cost: 200, RequiredValidations: 10, CompletedValidations: 8},
	}

	entries := make([]*types.DevshardHostStatsProto, len(stats))
	for i, hs := range stats {
		entries[i] = &types.DevshardHostStatsProto{
			SlotId: hs.SlotId, Missed: hs.Missed, Invalid: hs.Invalid,
			Cost: hs.Cost, RequiredValidations: hs.RequiredValidations,
			CompletedValidations: hs.CompletedValidations,
			Validated:            hs.Validated,
			Finished:             hs.Finished,
			Cancelled:            hs.Cancelled,
			Failed:               hs.Failed,
			Assigned:             hs.Assigned,
		}
	}
	mapProto := &types.DevshardHostStatsMapProto{Entries: entries}
	data1, err := mapProto.XXX_Marshal(nil, true)
	require.NoError(t, err)
	hash1 := sha256.Sum256(data1)

	data2, err := mapProto.XXX_Marshal(nil, true)
	require.NoError(t, err)
	hash2 := sha256.Sum256(data2)

	require.Equal(t, hash1, hash2)
}

func TestVerifyDevshardSettlement_DuplicateHostStatsSlotId(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	// Duplicate slot_id 0 by appending a copy.
	hostStats = append(hostStats, &types.DevshardSettlementHostStats{
		SlotId: 0, Cost: 100_000_000, RequiredValidations: 10, CompletedValidations: 9,
	})
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate host_stats slot_id")
}

func TestVerifyDevshardSettlement_DuplicateSlotId(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	// Replace all 11 signatures with copies of slot 0's signature
	slot0Sig := msg.Signatures[0]
	dupSigs := make([]*types.DevshardSlotSignature, keeper.DevshardQuorumFor(int(types.DefaultDevshardGroupSize)))
	for i := range dupSigs {
		dupSigs[i] = &types.DevshardSlotSignature{
			SlotId:    slot0Sig.SlotId,
			Signature: slot0Sig.Signature,
		}
	}
	msg.Signatures = dupSigs

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate signature for slot")
}

func TestVerifyDevshardSettlement_UnsortedHostStats(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}

	// Create host stats in reverse order
	hostStats := make([]*types.DevshardSettlementHostStats, int(types.DefaultDevshardGroupSize))
	for i := 0; i < int(types.DefaultDevshardGroupSize); i++ {
		hostStats[i] = &types.DevshardSettlementHostStats{
			SlotId:               uint32(int(types.DefaultDevshardGroupSize) - 1 - i),
			Cost:                 100_000_000,
			RequiredValidations:  10,
			CompletedValidations: 9,
		}
	}

	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.ErrorContains(t, err, "strictly increasing")
}

// TestVerifyDevshardSettlement_AutoFinishedHostCosts exercises chain verification
// with host_stats shaped like settlement-drain auto-finish (reserved-cost credit
// on a censored Started inference, zero on refunded Pending slots).
func TestVerifyDevshardSettlement_AutoFinishedHostCosts(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	const escrowAmount = uint64(10_000)
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: escrowAmount, Slots: slots,
	}

	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 0)
	hostStats[1].Cost = 150 // auto-finished Started inference at reserved cost
	hostStats[2].Cost = 120 // normally finished inference

	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)
}

func TestVerifyDevshardSettlement_ZeroCost(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 0) // zero cost

	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)
}

func TestComputeDevshardHostStatsHash_GoldenValue(t *testing.T) {
	stats := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Missed: 1, Invalid: 0, Cost: 100, RequiredValidations: 10, CompletedValidations: 9},
		{SlotId: 1, Missed: 0, Invalid: 1, Cost: 200, RequiredValidations: 10, CompletedValidations: 8},
	}

	hash, err := keeper.ComputeDevshardHostStatsHash(stats)
	require.NoError(t, err)

	// Fixed golden value -- if this changes, proto marshaling has drifted between
	// the chain-side gogoproto and the devshard-side google-protobuf.
	actual := hex.EncodeToString(hash)
	require.Equal(t, "a3231da94dd50999b9f609263ab7b666431576806437944779c10f8124579fd1", actual, "golden hash mismatch: proto marshaling may have drifted")
}

func TestVerifyDevshardSettlement_WrongPhaseRejected(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)

	// Build a valid message first
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	// Recompute state root with wrong phase byte (Active=0x00 instead of Settlement=0x02).
	// This simulates an attacker trying to settle a non-finalized session.
	hostStatsHash, err := keeper.ComputeDevshardHostStatsHash(hostStats)
	require.NoError(t, err)
	feesBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(feesBytes, msg.Fees)
	versionHash := sha256.Sum256([]byte(msg.StateRootAndProtocolVersion))

	rootInput := make([]byte, 0, 105)
	rootInput = append(rootInput, hostStatsHash...)
	rootInput = append(rootInput, feesBytes...)
	rootInput = append(rootInput, msg.RestHash...)
	rootInput = append(rootInput, versionHash[:]...)
	rootInput = append(rootInput, 0x00) // Active phase, not Settlement
	wrongRoot := sha256.Sum256(rootInput)

	// Re-sign with the wrong state root
	sigContent := &types.DevshardStateSignatureContent{
		StateRoot: wrongRoot[:],
		EscrowId:  fmt.Sprint(escrow.Id),
		Nonce:     msg.Nonce,
	}
	sigData, err := sigContent.XXX_Marshal(nil, true)
	require.NoError(t, err)
	sigHash := sha256.Sum256(sigData)

	var sigs []*types.DevshardSlotSignature
	for i, key := range keys {
		sig, err := signGoEthFormat(key, sigHash[:])
		require.NoError(t, err)
		sigs = append(sigs, &types.DevshardSlotSignature{
			SlotId:    uint32(i),
			Signature: sig,
		})
	}
	msg.StateRoot = wrongRoot[:]
	msg.Signatures = sigs

	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "state_root mismatch")
}

func TestVerifyDevshardSettlement_NilParams(t *testing.T) {
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator"}
	msg := &types.MsgSettleDevshardEscrow{Settler: "gonka1creator", EscrowId: 1, StateRootAndProtocolVersion: settlementVersion}
	err := keeper.VerifyDevshardSettlement(escrow, msg, nil, nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "params is required")
}

func TestVerifyDevshardSettlement_NilHostStatsElement(t *testing.T) {
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator"}
	msg := &types.MsgSettleDevshardEscrow{
		Settler:                     "gonka1creator",
		EscrowId:                    1,
		StateRootAndProtocolVersion: settlementVersion,
		HostStats:                   []*types.DevshardSettlementHostStats{nil},
	}
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
}

func TestVerifyDevshardSettlement_ApprovedVersionsRejectUnknown(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	params := types.DefaultDevshardEscrowParams()
	require.NoError(t, params.Validate())
	approved := []*types.DevshardApprovedVersion{{
		Name:   "v1only",
		Binary: "devshardd",
		Sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}}

	err := keeper.VerifyDevshardSettlement(escrow, msg, params, approved, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not listed in approved devshard versions")
}

// TestVerifyDevshardSettlement_V2_HappyPath asserts that v2-tagged settlements
// flow through the same opaque-rest_hash verification as v1: the chain folds
// the version tag into the state_root preimage but does not re-derive
// rest_hash from any v2-specific inputs (those fields are reserved on the
// wire; see tx.proto's MsgSettleDevshardEscrow `reserved 10, 11, 12, 13`).
func TestVerifyDevshardSettlement_V2_HappyPath(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestDataWithVersion(t, escrow, keys, hostStats, 0, 42, devshardSettlementRootTagV2)

	params := types.DefaultDevshardEscrowParams()
	require.NoError(t, params.Validate())
	approved := []*types.DevshardApprovedVersion{{
		Name:   devshardSettlementRootTagV2,
		Binary: "devshardd",
		Sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}}

	err := keeper.VerifyDevshardSettlement(escrow, msg, params, approved, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err)
}

// TestVerifyDevshardSettlement_VersionTagBoundByStateRoot is the regression
// guard for the version-hash byte block. Re-tagging an otherwise-valid
// v1 message as "v2" (without re-signing) must fail the state_root check,
// because the version_hash byte block participates in the preimage.
func TestVerifyDevshardSettlement_VersionTagBoundByStateRoot(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)
	msg.StateRootAndProtocolVersion = devshardSettlementRootTagV2

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "state_root mismatch")
}

func TestDevshardQuorumFor(t *testing.T) {
	tests := []struct {
		groupSize int
		want      int
	}{
		{1, 1},
		{3, 3},
		{8, 6},
		{16, 11},
		{32, 22},
	}
	for _, tc := range tests {
		got := keeper.DevshardQuorumFor(tc.groupSize)
		require.Equal(t, tc.want, got, "DevshardQuorumFor(%d)", tc.groupSize)
	}
}

func TestDevshardSettlementDeadQuorumConstsRemoved(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "devshard_settlement.go", nil, 0)
	require.NoError(t, err)

	dead := map[string]struct{}{
		"DevshardGroupSize":   {},
		"DevshardQuorumSlots": {},
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range vs.Names {
				if _, found := dead[name.Name]; found {
					t.Errorf("production still exposes dead %s; settlement quorum must come from DevshardQuorumFor", name.Name)
				}
			}
		}
	}

	groupSize := int(types.DefaultDevshardGroupSize)
	require.Equal(t, 2*groupSize/3+1, keeper.DevshardQuorumFor(groupSize))
}

func TestVerifyDevshardSettlement_DefaultGroupUsesDevshardQuorumFor(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	groupSize := int(types.DefaultDevshardGroupSize)
	keys, slots := generateDevshardKeys(t, groupSize)
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots,
	}
	hostStats := makeHostStats(groupSize, 100_000_000)
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	quorum := keeper.DevshardQuorumFor(groupSize)
	require.Equal(t, quorum, keeper.DevshardQuorumFor(len(slots)))

	msg.Signatures = msg.Signatures[:quorum-1]
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient quorum")
	require.Contains(t, err.Error(), fmt.Sprintf("need %d", quorum))

	msg = buildSettlementTestData(t, escrow, keys, hostStats, 0)
	msg.Signatures = msg.Signatures[:quorum]
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED))
}

// Verify signature format conversion roundtrip (go-ethereum <-> dcrd)
func TestSignatureFormatConversion(t *testing.T) {
	key, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)

	hash := sha256.Sum256([]byte("test"))

	// Sign in dcrd format
	dcrdSig := dcrdecdsa.SignCompact(key, hash[:], false)
	require.Len(t, dcrdSig, 65)

	// Convert to go-ethereum format
	goEthSig := make([]byte, 65)
	copy(goEthSig[0:32], dcrdSig[1:33])
	copy(goEthSig[32:64], dcrdSig[33:65])
	goEthSig[64] = dcrdSig[0] - 27

	// Convert back to dcrd format
	roundtrip := make([]byte, 65)
	roundtrip[0] = goEthSig[64] + 27
	copy(roundtrip[1:33], goEthSig[0:32])
	copy(roundtrip[33:65], goEthSig[32:64])

	require.Equal(t, dcrdSig, roundtrip)

	// Verify recovery works with roundtripped sig
	recovered, _, err := dcrdecdsa.RecoverCompact(roundtrip, hash[:])
	require.NoError(t, err)

	// Recovered key should match original
	originalPub := key.PubKey()
	require.True(t, recovered.IsEqual(originalPub))

	// Verify R and S are valid scalars
	r := new(big.Int).SetBytes(goEthSig[0:32])
	s := new(big.Int).SetBytes(goEthSig[32:64])
	require.True(t, r.Sign() > 0)
	require.True(t, s.Sign() > 0)
}

func TestComputeDevshardHostStatsHash_ValidatedFinishedChangeHash(t *testing.T) {
	base := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Missed: 1, Invalid: 0, Cost: 100, RequiredValidations: 10, CompletedValidations: 9},
	}
	withCounts := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Missed: 1, Invalid: 0, Cost: 100, RequiredValidations: 10, CompletedValidations: 9, Validated: 4, Finished: 5},
	}
	zeroHash, err := keeper.ComputeDevshardHostStatsHash(base)
	require.NoError(t, err)
	countedHash, err := keeper.ComputeDevshardHostStatsHash(withCounts)
	require.NoError(t, err)
	require.NotEqual(t, hex.EncodeToString(zeroHash), hex.EncodeToString(countedHash))
}

func TestComputeDevshardHostStatsHash_CancelledFailedChangeHash(t *testing.T) {
	base := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Missed: 1, Invalid: 0, Cost: 100, RequiredValidations: 10, CompletedValidations: 9, Validated: 7, Finished: 40},
	}
	withStrike := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Missed: 1, Invalid: 0, Cost: 100, RequiredValidations: 10, CompletedValidations: 9, Validated: 7, Finished: 40, Cancelled: 2, Failed: 1},
	}
	baseHash, err := keeper.ComputeDevshardHostStatsHash(base)
	require.NoError(t, err)
	strikeHash, err := keeper.ComputeDevshardHostStatsHash(withStrike)
	require.NoError(t, err)
	require.NotEqual(t, hex.EncodeToString(baseHash), hex.EncodeToString(strikeHash))
}

func TestVerifyDevshardSettlement_SampledAcceptsLegacyInvalidWithoutFinished(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots, ValidationRate: 1000,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	hostStats[0].Invalid = 1
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	approved := []*types.DevshardApprovedVersion{{
		Name:      settlementVersion,
		Binary:    "https://example.com/dev.zip",
		Sha256:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PassCount: types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED,
	}}
	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), approved, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED)
	require.NoError(t, err, "older SAMPLED payloads omit finished and must still settle")

	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err, "DERIVED still accepts omitted finished")

	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED)
	require.NoError(t, err)

	unspecified := []*types.DevshardApprovedVersion{{
		Name:   settlementVersion,
		Binary: "https://example.com/dev.zip",
		Sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}}
	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), unspecified, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err, "DERIVED accepts omitted finished")
}

func TestVerifyDevshardSettlement_SampledChecksValidated(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots, ValidationRate: 1000,
	}
	hostStats := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	// nonce 42, 16 slots: slot 0 assigned = 2, so validated may not exceed 2*16.
	hostStats[0].Validated = 33
	msg := buildSettlementTestData(t, escrow, keys, hostStats, 0)

	err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED)
	require.ErrorContains(t, err, "validated count", "SAMPLED extra-checks validated")

	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED)
	require.NoError(t, err, "UNSPECIFIED is the old derived path")

	err = keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
	require.NoError(t, err, "DERIVED does not extra-check validated")
}

func TestVerifyDevshardSettlement_FinishedBoundedByCompleted(t *testing.T) {
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keys, slots := generateDevshardKeys(t, int(types.DefaultDevshardGroupSize))
	escrow := types.DevshardEscrow{
		Id: 1, Creator: "gonka1creator", Amount: 7_000_000_000, Slots: slots, ValidationRate: 1000,
	}
	// nonce 42, 16 slots: slot 0 assigned = 2. missed = 0, so completed = 2.
	atBound := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	atBound[0].Finished = 2
	msg := buildSettlementTestData(t, escrow, keys, atBound, 0)
	for _, passCount := range []types.DevshardPassCount{
		types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED,
		types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED,
	} {
		err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, passCount)
		require.NoError(t, err, "finished equal to completed settles for %s", passCount)
	}

	over := makeHostStats(int(types.DefaultDevshardGroupSize), 100_000_000)
	over[0].Finished = 3
	msg = buildSettlementTestData(t, escrow, keys, over, 0)
	for _, passCount := range []types.DevshardPassCount{
		types.DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED,
		types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED,
	} {
		err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, passCount)
		require.ErrorContains(t, err, "finished count", "finished above completed is rejected for %s", passCount)
	}
}

// Sign every case, including invalid accounting, to exercise bounds separately
// from root/signature verification. Service nonces must not inflate v7 work.
func TestVerifyDevshardSettlement_Assigned(t *testing.T) {
	keys, slots := generateDevshardKeys(t, 3)
	escrow := types.DevshardEscrow{Id: 1, Creator: slots[0], Amount: 10000, Slots: slots, CreateDevshardFee: 10, FeePerNonce: 7}
	for _, tc := range []struct {
		name, version             string
		assigned                  uint64
		missed, invalid, finished uint32
		wantErr                   string
	}{
		{"sparse v7", "v7", 2, 1, 1, 1, ""},
		{"zero work v7", "v7", 0, 0, 0, 0, ""},
		{"no fallback for zero", "v7", 0, 1, 0, 0, "missed count"},
		{"misses exceed real starts", "v7", 2, 3, 0, 0, "missed count"},
		{"invalid exceeds real completions", "v7", 2, 1, 2, 0, "invalid count"},
		{"finished without assigned", "v7", 0, 0, 0, 1, "finished count"},
		{"finished exceeds non-missed assignments", "v7", 2, 1, 0, 2, "finished count"},
		{"exceeds routing bound", "v7", 5, 0, 0, 0, "routing upper bound"},
		{"legacy nonce semantics", "v6", 0, 3, 0, 1, ""},
		{"legacy rejects new counter", "v6", 1, 0, 0, 0, "requires devshard v7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := []*types.DevshardSettlementHostStats{
				{SlotId: 0},
				{SlotId: 1, Assigned: tc.assigned, Missed: tc.missed, Invalid: tc.invalid, Finished: tc.finished},
				{SlotId: 2},
			}
			fees := uint64(0)
			if tc.version == "v7" {
				fees = escrow.CreateDevshardFee + tc.assigned*escrow.FeePerNonce
			}
			msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, fees, 10, tc.version)
			err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
	stats := []*types.DevshardSettlementHostStats{
		{SlotId: 0},
		{SlotId: 1, Assigned: 3, Finished: 1, Cancelled: 1, Failed: 1},
		{SlotId: 2},
	}
	msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, escrow.CreateDevshardFee+3*escrow.FeePerNonce, 10, "v7")
	wire, err := msg.Marshal()
	require.NoError(t, err)
	var decoded types.MsgSettleDevshardEscrow
	require.NoError(t, decoded.Unmarshal(wire))
	require.Equal(t, stats, decoded.HostStats)
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, &decoded, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED))
	decoded.HostStats[1].Assigned++
	require.ErrorContains(t, keeper.VerifyDevshardSettlement(escrow, &decoded, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED), "state_root mismatch")
}
