package keeper

import (
	"fmt"
	"testing"

	"cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/bls/types"
)

const (
	simGasTestPreviousEpoch = uint64(1)
	simGasTestNewEpoch      = uint64(2)
	simGasTestTotalSlots    = uint32(100)
	simGasTestThreshold     = uint32(51)
)

// setupGroupValidationSigners stores a signed previous epoch and a completed
// new epoch for signers with the given slot counts, and returns one valid
// group key validation message per signer, in slot order.
func setupGroupValidationSigners(t *testing.T, slotCounts []uint32) (Keeper, sdk.Context, []*types.MsgSubmitGroupKeyValidationSignature) {
	t.Helper()

	k, ctx := setupTimingKeeper(t)
	ctx = ctx.WithChainID("sim-gas-test-chain")
	commitmentCount := int(simGasTestThreshold)

	participants := make([]types.BLSParticipantInfo, len(slotCounts))
	next := uint32(0)
	for i, count := range slotCounts {
		publicKey := make([]byte, 33)
		publicKey[0] = 2
		publicKey[32] = byte(i + 1)
		participants[i] = types.BLSParticipantInfo{
			Address:            fmt.Sprintf("gonka1%038d", i+1),
			PercentageWeight:   math.LegacyNewDecWithPrec(int64(count), 2),
			Secp256K1PublicKey: publicKey,
			SlotStartIndex:     next,
			SlotEndIndex:       next + count - 1,
		}
		next += count
	}
	require.Equal(t, simGasTestTotalSlots, next, "slot counts must cover every slot")

	_, _, _, g2Gen := bls12381.Generators()
	dealerCoeffs, totalCoeffs := buildDealerCoefficients(len(slotCounts), commitmentCount)
	dealerParts := make([]*types.DealerPartStorage, len(slotCounts))
	validDealers := make([]bool, len(slotCounts))
	for i := range dealerParts {
		commitments := make([][]byte, commitmentCount)
		for j := 0; j < commitmentCount; j++ {
			commitments[j] = g2BytesFromScalar(g2Gen, dealerCoeffs[i][j])
		}
		dealerParts[i] = &types.DealerPartStorage{
			DealerAddress: participants[i].Address,
			Commitments:   commitments,
		}
		validDealers[i] = true
	}

	previousEpoch := types.EpochBLSData{
		EpochId:                     simGasTestPreviousEpoch,
		ITotalSlots:                 simGasTestTotalSlots,
		TSlotsDegree:                simGasTestThreshold - 1,
		Participants:                participants,
		DkgPhase:                    types.DKGPhase_DKG_PHASE_SIGNED,
		GroupPublicKey:              g2BytesFromScalar(g2Gen, totalCoeffs[0]),
		DealerParts:                 dealerParts,
		ValidDealers:                validDealers,
		DealingPhaseDeadlineBlock:   100,
		VerifyingPhaseDeadlineBlock: 103,
		DisputingPhaseDeadlineBlock: 106,
	}
	slotPublicKeys, err := k.PrecomputeSlotPublicKeys(&previousEpoch)
	require.NoError(t, err)
	previousEpoch.SlotPublicKeys = slotPublicKeys

	// The new epoch's record has the size of a real one: the same
	// participants and one public key per slot.
	var newEpochSecret fr.Element
	newEpochSecret.SetUint64(9)
	newEpoch := types.EpochBLSData{
		EpochId:                     simGasTestNewEpoch,
		ITotalSlots:                 simGasTestTotalSlots,
		TSlotsDegree:                simGasTestThreshold - 1,
		Participants:                participants,
		DkgPhase:                    types.DKGPhase_DKG_PHASE_COMPLETED,
		GroupPublicKey:              g2BytesFromScalar(g2Gen, newEpochSecret),
		SlotPublicKeys:              slotPublicKeys,
		DealerParts:                 dealerParts,
		ValidDealers:                validDealers,
		DealingPhaseDeadlineBlock:   200,
		VerifyingPhaseDeadlineBlock: 203,
		DisputingPhaseDeadlineBlock: 206,
	}
	k.SetEpochBLSData(ctx, previousEpoch)
	k.SetEpochBLSData(ctx, newEpoch)

	ms := msgServer{Keeper: k}
	messageHash, err := ms.computeValidationMessageHash(ctx, newEpoch.GroupPublicKey, simGasTestPreviousEpoch, simGasTestNewEpoch)
	require.NoError(t, err)
	messageG1, err := k.hashToG1(messageHash)
	require.NoError(t, err)
	slotScalars := computeSlotScalars(totalCoeffs, simGasTestTotalSlots)

	msgs := make([]*types.MsgSubmitGroupKeyValidationSignature, len(participants))
	for i, participant := range participants {
		var slots []uint32
		var signature []byte
		for slot := participant.SlotStartIndex; slot <= participant.SlotEndIndex; slot++ {
			slots = append(slots, slot)
			signature = append(signature, g1SignatureFromScalar(messageG1, slotScalars[slot])...)
		}
		msgs[i] = &types.MsgSubmitGroupKeyValidationSignature{
			Creator:          participant.Address,
			NewEpochId:       simGasTestNewEpoch,
			SlotIndices:      slots,
			PartialSignature: signature,
		}
	}
	return k, ctx, msgs
}

// deliverGroupValidationSignature runs the handler as block execution does,
// under the given gas limit. It reports running out of gas as an error.
func deliverGroupValidationSignature(k Keeper, ctx sdk.Context, msg *types.MsgSubmitGroupKeyValidationSignature, gasLimit storetypes.Gas) (gasUsed storetypes.Gas, err error) {
	deliverCtx := ctx.WithExecMode(sdk.ExecModeFinalize).WithGasMeter(storetypes.NewGasMeter(gasLimit))
	defer func() {
		gasUsed = deliverCtx.GasMeter().GasConsumed()
		if r := recover(); r != nil {
			outOfGas, ok := r.(storetypes.ErrorOutOfGas)
			if !ok {
				panic(r)
			}
			err = fmt.Errorf("out of gas in %s: limit %d", outOfGas.Descriptor, gasLimit)
		}
	}()
	_, err = (msgServer{Keeper: k}).SubmitGroupKeyValidationSignature(sdk.WrapSDKContext(deliverCtx), msg)
	return gasUsed, err
}

// Every signer acts on the same event, so every signer simulates on the state
// before any partial signature and all of them land in one block. The signer
// that crosses the threshold also aggregates and rewrites the epoch record.
// Its simulated gas has to cover that, wherever it lands in the block.
func TestSubmitGroupKeyValidationSignature_SimulatedGasCoversThresholdCrossing(t *testing.T) {
	singleSlotSigners := make([]uint32, simGasTestTotalSlots)
	for i := range singleSlotSigners {
		singleSlotSigners[i] = 1
	}
	shapes := []struct {
		name       string
		slotCounts []uint32
	}{
		{"three signers of similar weight", []uint32{33, 33, 34}},
		{"thirteen signers, mainnet epoch 478 slots", []uint32{18, 17, 12, 8, 8, 8, 8, 7, 4, 4, 3, 2, 1}},
		{"one hundred single-slot signers", singleSlotSigners},
	}
	// The API node pads simulated gas by 1.5 by default. 1.2 is the lowest
	// override its configuration documents.
	paddings := []struct {
		name        string
		numerator   uint64
		denominator uint64
	}{
		{"padding 1.5", 3, 2},
		{"padding 1.2", 6, 5},
	}

	for _, shape := range shapes {
		for _, padding := range paddings {
			t.Run(shape.name+", "+padding.name, func(t *testing.T) {
				k, ctx, msgs := setupGroupValidationSigners(t, shape.slotCounts)
				ms := msgServer{Keeper: k}

				gasLimits := make([]storetypes.Gas, len(msgs))
				for i, msg := range msgs {
					simCtx, _ := ctx.CacheContext()
					simCtx = simCtx.WithExecMode(sdk.ExecModeSimulate).WithGasMeter(storetypes.NewInfiniteGasMeter())
					_, err := ms.SubmitGroupKeyValidationSignature(sdk.WrapSDKContext(simCtx), msg)
					require.NoError(t, err)
					gasLimits[i] = simCtx.GasMeter().GasConsumed() * padding.numerator / padding.denominator
				}

				// The simulations ran on discarded state.
				_, found, err := k.GetGroupKeyValidationState(ctx, simGasTestNewEpoch)
				require.NoError(t, err)
				require.False(t, found)

				covered := uint32(0)
				crossed := false
				for i, msg := range msgs {
					gasUsed, err := deliverGroupValidationSignature(k, ctx, msg, gasLimits[i])
					require.NoError(t, err, "signer %d with %d slots, %d slots covered before it", i, len(msg.SlotIndices), covered)
					require.LessOrEqual(t, gasUsed, gasLimits[i])
					covered += uint32(len(msg.SlotIndices))

					epochData, err := k.GetEpochBLSDataBase(ctx, simGasTestNewEpoch)
					require.NoError(t, err)
					if covered < simGasTestThreshold {
						// Block execution below the threshold writes no
						// signature and leaves the phase alone.
						require.Equal(t, types.DKGPhase_DKG_PHASE_COMPLETED, epochData.DkgPhase)
						require.Empty(t, epochData.ValidationSignature)
						continue
					}
					if !crossed {
						crossed = true
						require.Equal(t, types.DKGPhase_DKG_PHASE_SIGNED, epochData.DkgPhase)
						require.Len(t, epochData.ValidationSignature, aggregatedSignatureLen)
						require.NotEqual(t, make([]byte, aggregatedSignatureLen), epochData.ValidationSignature)
					}
				}
				require.True(t, crossed)

				epochData, err := k.GetEpochBLSDataBase(ctx, simGasTestNewEpoch)
				require.NoError(t, err)
				require.Equal(t, types.DKGPhase_DKG_PHASE_SIGNED, epochData.DkgPhase)
			})
		}
	}
}

// Outside simulation a signature below the threshold must not write the
// placeholder the simulation uses to meter the crossing case.
func TestSubmitGroupKeyValidationSignature_PlaceholderIsWrittenOnlyInSimulation(t *testing.T) {
	modes := []struct {
		name        string
		mode        sdk.ExecMode
		placeholder bool
	}{
		{"check", sdk.ExecModeCheck, false},
		{"recheck", sdk.ExecModeReCheck, false},
		{"prepare proposal", sdk.ExecModePrepareProposal, false},
		{"process proposal", sdk.ExecModeProcessProposal, false},
		{"finalize", sdk.ExecModeFinalize, false},
		{"simulate", sdk.ExecModeSimulate, true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			k, ctx, msgs := setupGroupValidationSigners(t, []uint32{33, 33, 34})
			modeCtx := ctx.WithExecMode(mode.mode)

			_, err := (msgServer{Keeper: k}).SubmitGroupKeyValidationSignature(sdk.WrapSDKContext(modeCtx), msgs[0])
			require.NoError(t, err)

			epochData, err := k.GetEpochBLSDataBase(ctx, simGasTestNewEpoch)
			require.NoError(t, err)
			state, found, err := k.GetGroupKeyValidationState(ctx, simGasTestNewEpoch)
			require.NoError(t, err)
			require.True(t, found)

			if mode.placeholder {
				// This write is why the caller must discard simulated state,
				// as BaseApp does.
				require.Equal(t, types.DKGPhase_DKG_PHASE_SIGNED, epochData.DkgPhase)
				require.Equal(t, make([]byte, aggregatedSignatureLen), epochData.ValidationSignature)
				return
			}
			require.Equal(t, types.DKGPhase_DKG_PHASE_COMPLETED, epochData.DkgPhase)
			require.Empty(t, epochData.ValidationSignature)
			require.Empty(t, state.FinalSignature)
			require.Equal(t, types.GroupKeyValidationStatus_GROUP_KEY_VALIDATION_STATUS_COLLECTING_SIGNATURES, state.Status)
		})
	}
}
