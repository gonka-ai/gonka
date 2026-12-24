package keeper

import (
	"bytes"
	"testing"

	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/bls/types"
)

// Gas-regression tests for the four sync-loop Set* functions. Each test
// seeds realistic N=16 sub-key state, then calls Set* with split fields
// nulled and asserts gas stays bounded (< 500k). A companion case calls
// the same Set* with fields populated and asserts the cost is notably
// higher, so a future refactor that removes the sync loop entirely
// doesn't silently make these tests pass trivially.

const (
	gasRegressionN                         = 16
	gasRegressionPayloadBytesPerDealerPart = 2048
	gasRegressionSignaturesPerParticipant  = 20
	gasRegressionBoundedCeiling            = storetypes.Gas(500_000)
	gasRegressionPopulatedFloor            = storetypes.Gas(750_000)
)

func makeDealerPart(address string) *types.DealerPartStorage {
	payload := make([]byte, gasRegressionPayloadBytesPerDealerPart/2)
	for i := range payload {
		payload[i] = byte(i % 256)
	}
	commitments := make([][]byte, 8)
	for i := range commitments {
		commitments[i] = payload[:96]
	}
	participantShares := make([]*types.EncryptedSharesForParticipant, gasRegressionN)
	for i := range participantShares {
		shares := make([][]byte, 4)
		for j := range shares {
			shares[j] = payload[:64]
		}
		participantShares[i] = &types.EncryptedSharesForParticipant{EncryptedShares: shares}
	}
	return &types.DealerPartStorage{
		DealerAddress:     address,
		Commitments:       commitments,
		ParticipantShares: participantShares,
	}
}

func makeVerificationSubmission() *types.VerificationVectorSubmission {
	validity := make([]bool, gasRegressionN)
	for i := range validity {
		validity[i] = true
	}
	return &types.VerificationVectorSubmission{DealerValidity: validity}
}

func TestRequestThresholdSignature_SkipsDealerPartReads(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	const epochID = uint64(9)
	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{Address: string(rune('a' + i))}
	}
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:        epochID,
		DkgPhase:       types.DKGPhase_DKG_PHASE_SIGNED,
		GroupPublicKey: []byte{1, 2, 3},
		Participants:   participants,
	}))
	for i := 0; i < gasRegressionN; i++ {
		require.NoError(t, k.SetDealerPart(ctx, epochID, uint32(i), makeDealerPart(participants[i].Address)))
	}

	fullCtx := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	fullStart := fullCtx.GasMeter().GasConsumed()
	_, err := k.GetEpochBLSData(fullCtx, epochID)
	require.NoError(t, err)
	fullUsed := fullCtx.GasMeter().GasConsumed() - fullStart

	signCtx := ctx.WithBlockHeight(10).WithGasMeter(storetypes.NewInfiniteGasMeter())
	signStart := signCtx.GasMeter().GasConsumed()
	err = k.RequestThresholdSignature(signCtx, types.SigningData{
		CurrentEpochId: epochID,
		ChainId:        bytes.Repeat([]byte{1}, 32),
		RequestId:      bytes.Repeat([]byte{2}, 32),
		Data:           [][]byte{bytes.Repeat([]byte{3}, 32)},
	})
	require.NoError(t, err)
	signUsed := signCtx.GasMeter().GasConsumed() - signStart

	require.Less(t, signUsed, fullUsed/2,
		"signing request %d must stay under half of the full epoch load %d", signUsed, fullUsed)
}

func TestSubmitDealerPart_GasIndependentOfEarlierDealers(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	ctx = ctx.WithBlockHeight(10)
	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{
			Address:        string(rune('a' + i)),
			SlotStartIndex: uint32(i),
			SlotEndIndex:   uint32(i),
		}
	}

	const emptyEpoch = uint64(20)
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:                   emptyEpoch,
		DkgPhase:                  types.DKGPhase_DKG_PHASE_DEALING,
		DealingPhaseDeadlineBlock: ctx.BlockHeight() + 100,
		TSlotsDegree:              1,
		Participants:              participants,
	}))
	emptyUsed := submitDealerGas(t, k, ctx, dealerPartMsg(t, ctx.ChainID(), participants[0].Address, emptyEpoch, len(participants)))

	const seededEpoch = uint64(21)
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:                   seededEpoch,
		DkgPhase:                  types.DKGPhase_DKG_PHASE_DEALING,
		DealingPhaseDeadlineBlock: ctx.BlockHeight() + 100,
		TSlotsDegree:              1,
		Participants:              participants,
	}))
	for i := 0; i < gasRegressionN-1; i++ {
		require.NoError(t, k.SetDealerPart(ctx, seededEpoch, uint32(i), makeDealerPart(participants[i].Address)))
	}

	fullCtx := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	fullStart := fullCtx.GasMeter().GasConsumed()
	_, err := k.GetEpochBLSData(fullCtx, seededEpoch)
	require.NoError(t, err)
	fullUsed := fullCtx.GasMeter().GasConsumed() - fullStart

	seededUsed := submitDealerGas(t, k, ctx, dealerPartMsg(t, ctx.ChainID(), participants[gasRegressionN-1].Address, seededEpoch, len(participants)))

	require.Less(t, seededUsed, emptyUsed*2,
		"submit with %d earlier parts used %d, empty epoch used %d", gasRegressionN-1, seededUsed, emptyUsed)
	require.Less(t, seededUsed, fullUsed/2,
		"submit %d must stay under half of the full epoch load %d", seededUsed, fullUsed)
}

// dealerPartMsg builds a dealer part for a degree-1 polynomial, with the proof
// of knowledge the handler requires for each commitment.
func dealerPartMsg(t *testing.T, chainID, creator string, epochID uint64, participants int) *types.MsgSubmitDealerPart {
	t.Helper()
	cipher := make([]byte, types.MinEncryptedShareCiphertextLen)
	shares := make([]types.EncryptedSharesForParticipant, participants)
	for i := range shares {
		shares[i] = types.EncryptedSharesForParticipant{EncryptedShares: [][]byte{cipher}}
	}
	coefficients := []fr.Element{fr.NewElement(7), fr.NewElement(3)}
	commitments := make([][]byte, len(coefficients))
	proofs := make([]types.CommitmentKnowledgeProof, len(coefficients))
	for i := range coefficients {
		commitment, proof, err := types.BuildCommitmentKnowledgeProof(chainID, epochID, creator, uint32(i), &coefficients[i])
		require.NoError(t, err)
		commitments[i] = commitment
		proofs[i] = proof
	}
	return &types.MsgSubmitDealerPart{
		Creator:                        creator,
		EpochId:                        epochID,
		Commitments:                    commitments,
		CommitmentProofs:               proofs,
		EncryptedSharesForParticipants: shares,
	}
}

func submitDealerGas(t *testing.T, k Keeper, ctx sdk.Context, msg *types.MsgSubmitDealerPart) storetypes.Gas {
	t.Helper()
	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	start := metered.GasMeter().GasConsumed()
	_, err := NewMsgServerImpl(k).SubmitDealerPart(metered, msg)
	require.NoError(t, err)
	return metered.GasMeter().GasConsumed() - start
}

// The four other BLS duty messages pay no fee and any account can send them.
// A sender the handler rejects must not pay for the dealer parts,
// submissions, and complaints of the epoch it names. Every epoch here holds a
// dealer part and a verification submission for each participant.
func TestBLSDutyMessages_RejectedSenderSkipsSubKeyScans(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	ctx = ctx.WithBlockHeight(10)
	ms := NewMsgServerImpl(k)

	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{
			Address:        string(rune('a' + i)),
			SlotStartIndex: uint32(i),
			SlotEndIndex:   uint32(i),
		}
	}
	const stranger = "stranger"

	// seed stores the epoch with its sub-keys and returns the gas of one full read.
	seed := func(epoch types.EpochBLSData) storetypes.Gas {
		epoch.Participants = participants
		require.NoError(t, k.SetEpochBLSData(ctx, epoch))
		for i := 0; i < gasRegressionN; i++ {
			require.NoError(t, k.SetDealerPart(ctx, epoch.EpochId, uint32(i), makeDealerPart(participants[i].Address)))
			require.NoError(t, k.SetVerificationSubmission(ctx, epoch.EpochId, uint32(i), makeVerificationSubmission()))
		}
		metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
		start := metered.GasMeter().GasConsumed()
		_, err := k.GetEpochBLSData(metered, epoch.EpochId)
		require.NoError(t, err)
		return metered.GasMeter().GasConsumed() - start
	}

	const (
		verifyingEpoch = uint64(30)
		finishedEpoch  = uint64(31)
		disputingEpoch = uint64(32)
		previousEpoch  = uint64(33)
		newEpoch       = uint64(34)
		signingEpoch   = uint64(35)
	)
	verifyingLoad := seed(types.EpochBLSData{
		EpochId:                     verifyingEpoch,
		DkgPhase:                    types.DKGPhase_DKG_PHASE_VERIFYING,
		VerifyingPhaseDeadlineBlock: ctx.BlockHeight() + 100,
	})
	finishedLoad := seed(types.EpochBLSData{
		EpochId:  finishedEpoch,
		DkgPhase: types.DKGPhase_DKG_PHASE_SIGNED,
	})
	disputingLoad := seed(types.EpochBLSData{
		EpochId:                     disputingEpoch,
		DkgPhase:                    types.DKGPhase_DKG_PHASE_DISPUTING,
		DisputingPhaseDeadlineBlock: ctx.BlockHeight() + 100,
	})
	previousLoad := seed(types.EpochBLSData{
		EpochId:        previousEpoch,
		DkgPhase:       types.DKGPhase_DKG_PHASE_SIGNED,
		GroupPublicKey: []byte{1, 2, 3},
	})
	newLoad := seed(types.EpochBLSData{
		EpochId:        newEpoch,
		DkgPhase:       types.DKGPhase_DKG_PHASE_COMPLETED,
		GroupPublicKey: []byte{4, 5, 6},
	})
	signingLoad := seed(types.EpochBLSData{
		EpochId:        signingEpoch,
		DkgPhase:       types.DKGPhase_DKG_PHASE_SIGNED,
		GroupPublicKey: []byte{1, 2, 3},
	})

	requestID := bytes.Repeat([]byte{7}, 32)
	require.NoError(t, k.RequestThresholdSignature(ctx, types.SigningData{
		CurrentEpochId: signingEpoch,
		ChainId:        bytes.Repeat([]byte{1}, 32),
		RequestId:      requestID,
		Data:           [][]byte{bytes.Repeat([]byte{3}, 32)},
	}))

	allFalse := make([]bool, gasRegressionN)
	cases := []struct {
		name     string
		fullLoad storetypes.Gas
		wantErr  string
		send     func(ctx sdk.Context) error
	}{
		{
			name:     "verification vector from an account outside the epoch",
			fullLoad: verifyingLoad,
			wantErr:  "is not a participant",
			send: func(ctx sdk.Context) error {
				_, err := ms.SubmitVerificationVector(ctx, &types.MsgSubmitVerificationVector{
					Creator: stranger, EpochId: verifyingEpoch, DealerValidity: allFalse,
				})
				return err
			},
		},
		{
			name:     "verification vector for a finished epoch",
			fullLoad: finishedLoad,
			wantErr:  "expected VERIFYING",
			send: func(ctx sdk.Context) error {
				_, err := ms.SubmitVerificationVector(ctx, &types.MsgSubmitVerificationVector{
					Creator: participants[0].Address, EpochId: finishedEpoch, DealerValidity: allFalse,
				})
				return err
			},
		},
		{
			name:     "second verification vector from the same participant",
			fullLoad: verifyingLoad,
			wantErr:  "has already submitted",
			send: func(ctx sdk.Context) error {
				_, err := ms.SubmitVerificationVector(ctx, &types.MsgSubmitVerificationVector{
					Creator: participants[0].Address, EpochId: verifyingEpoch, DealerValidity: allFalse,
				})
				return err
			},
		},
		{
			name:     "complaint response from an account that is not the dealer",
			fullLoad: disputingLoad,
			wantErr:  "is not dealer index",
			send: func(ctx sdk.Context) error {
				_, err := ms.RespondDealerComplaints(ctx, &types.MsgRespondDealerComplaints{
					Creator: stranger, EpochId: disputingEpoch, DealerIndex: 0,
					Responses: []types.DealerComplaintResponse{{ComplainerIndex: 1}},
				})
				return err
			},
		},
		{
			name:     "group key validation from an account outside the previous epoch",
			fullLoad: previousLoad + newLoad,
			wantErr:  "not found in previous epoch",
			send: func(ctx sdk.Context) error {
				_, err := ms.SubmitGroupKeyValidationSignature(ctx, &types.MsgSubmitGroupKeyValidationSignature{
					Creator: stranger, NewEpochId: newEpoch, SlotIndices: []uint32{0}, PartialSignature: make([]byte, 48),
				})
				return err
			},
		},
		{
			name:     "partial signature from an account outside the epoch",
			fullLoad: signingLoad,
			wantErr:  "slot ownership validation failed",
			send: func(ctx sdk.Context) error {
				_, err := ms.SubmitPartialSignature(ctx, &types.MsgSubmitPartialSignature{
					Creator: stranger, RequestId: requestID, SlotIndices: []uint32{0}, PartialSignature: make([]byte, 48),
				})
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
			start := metered.GasMeter().GasConsumed()
			err := tc.send(metered)
			used := metered.GasMeter().GasConsumed() - start

			require.ErrorContains(t, err, tc.wantErr)
			require.Less(t, used, tc.fullLoad/2,
				"rejected message used %d, one full epoch read is %d", used, tc.fullLoad)
		})
	}
}

// An accepted partial signature needs the participants, the slot public keys,
// and the threshold. All three are on the base record. This runs a signing
// request to completion with real keys while the dealer parts of the epoch
// stay in their sub-keys.
func TestSubmitPartialSignature_CompletesOnBaseRecord(t *testing.T) {
	k, ctx := setupTimingKeeper(t)
	ctx = ctx.WithBlockHeight(10)
	ms := NewMsgServerImpl(k)

	const (
		epochID         = uint64(50)
		totalSlots      = uint32(4)
		numParticipants = 4
		commitmentCount = 3
	)
	participants := buildTimingParticipants(totalSlots, numParticipants)
	dealerCoeffs, totalCoeffs := buildDealerCoefficients(numParticipants, commitmentCount)
	_, _, _, g2Gen := bls12381.Generators()
	dealerParts := make([]*types.DealerPartStorage, numParticipants)
	validDealers := make([]bool, numParticipants)
	for i := range dealerParts {
		commitments := make([][]byte, commitmentCount)
		for j := range commitments {
			commitments[j] = g2BytesFromScalar(g2Gen, dealerCoeffs[i][j])
		}
		dealerParts[i] = &types.DealerPartStorage{DealerAddress: participants[i].Address, Commitments: commitments}
		validDealers[i] = true
	}
	epoch := types.EpochBLSData{
		EpochId:        epochID,
		ITotalSlots:    totalSlots,
		TSlotsDegree:   uint32(commitmentCount - 1),
		Participants:   participants,
		DkgPhase:       types.DKGPhase_DKG_PHASE_SIGNED,
		GroupPublicKey: g2BytesFromScalar(g2Gen, totalCoeffs[0]),
		DealerParts:    dealerParts,
		ValidDealers:   validDealers,
	}
	slotPublicKeys, err := k.PrecomputeSlotPublicKeys(&epoch)
	require.NoError(t, err)
	epoch.SlotPublicKeys = slotPublicKeys
	require.NoError(t, k.SetEpochBLSData(ctx, epoch))

	requestID := bytes.Repeat([]byte{9}, 32)
	require.NoError(t, k.RequestThresholdSignature(ctx, types.SigningData{
		CurrentEpochId: epochID,
		ChainId:        bytes.Repeat([]byte{1}, 32),
		RequestId:      requestID,
		Data:           [][]byte{bytes.Repeat([]byte{3}, 32)},
	}))
	request, err := k.GetSigningStatus(ctx, requestID)
	require.NoError(t, err)
	messageG1, err := k.hashToG1(request.MessageHash)
	require.NoError(t, err)
	slotScalars := computeSlotScalars(totalCoeffs, totalSlots)

	// One slot per participant; the threshold is the degree plus one.
	for i := 0; i < commitmentCount; i++ {
		slot := participants[i].SlotStartIndex
		_, err := ms.SubmitPartialSignature(ctx, &types.MsgSubmitPartialSignature{
			Creator:          participants[i].Address,
			RequestId:        requestID,
			SlotIndices:      []uint32{slot},
			PartialSignature: g1SignatureFromScalar(messageG1, slotScalars[slot]),
		})
		require.NoError(t, err)
	}

	request, err = k.GetSigningStatus(ctx, requestID)
	require.NoError(t, err)
	require.Equal(t, types.ThresholdSigningStatus_THRESHOLD_SIGNING_STATUS_COMPLETED, request.Status)
	require.True(t, k.verifyFinalSignatureBlst(request.FinalSignature, request.MessageHash, epoch.GroupPublicKey))
}

func TestSetEpochBLSData_GasBoundedWhenSplitFieldsNulled(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	const epochID = uint64(42)

	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{Address: string(rune('a' + i))}
	}
	base := types.EpochBLSData{
		EpochId:      epochID,
		Participants: participants,
		DkgPhase:     types.DKGPhase_DKG_PHASE_VERIFYING,
	}
	require.NoError(t, k.SetEpochBLSData(ctx, base))
	for i := 0; i < gasRegressionN; i++ {
		require.NoError(t, k.SetDealerPart(ctx, epochID, uint32(i), makeDealerPart(participants[i].Address)))
		require.NoError(t, k.SetVerificationSubmission(ctx, epochID, uint32(i), makeVerificationSubmission()))
	}

	rehydrated, err := k.GetEpochBLSData(ctx, epochID)
	require.NoError(t, err)
	rehydrated.DkgPhase = types.DKGPhase_DKG_PHASE_SIGNED
	rehydrated.DealerParts = nil
	rehydrated.VerificationSubmissions = nil
	rehydrated.DealerComplaints = nil

	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	start := metered.GasMeter().GasConsumed()
	require.NoError(t, k.SetEpochBLSData(metered, rehydrated))
	used := metered.GasMeter().GasConsumed() - start

	require.Less(t, used, gasRegressionBoundedCeiling,
		"nulled-fields call must write only the base struct; got %d, ceiling %d", used, gasRegressionBoundedCeiling)

	// Sanity: populated-fields path must cost notably more, else the sync
	// loop has been removed and this test is silently trivial.
	rehydrated2, err := k.GetEpochBLSData(ctx, epochID)
	require.NoError(t, err)
	rehydrated2.DkgPhase = types.DKGPhase_DKG_PHASE_SIGNED
	metered2 := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	start2 := metered2.GasMeter().GasConsumed()
	require.NoError(t, k.SetEpochBLSData(metered2, rehydrated2))
	usedPopulated := metered2.GasMeter().GasConsumed() - start2

	require.Greater(t, usedPopulated, gasRegressionPopulatedFloor,
		"populated-fields call must exercise the sync loop; got %d, expected > %d", usedPopulated, gasRegressionPopulatedFloor)
	require.Greater(t, usedPopulated, used*10,
		"populated (%d) must cost >=10x nulled (%d) so the invariant remains visible", usedPopulated, used)
}

func TestSetGroupKeyValidationState_GasBoundedWhenPartialSignaturesNulled(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)

	const previousEpochID = uint64(1)
	const newEpochID = uint64(2)

	// Previous epoch needs participants so syncInlinePartialsToSubKeys can
	// resolve addr→index if it fires (it shouldn't on the nulled path).
	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{Address: string(rune('A' + i))}
	}
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:      previousEpochID,
		Participants: participants,
	}))

	sig := make([]byte, 48*gasRegressionSignaturesPerParticipant)
	for i := range sig {
		sig[i] = byte(i % 256)
	}
	slots := make([]uint32, gasRegressionSignaturesPerParticipant)
	for i := range slots {
		slots[i] = uint32(i)
	}
	for i := 0; i < gasRegressionN; i++ {
		require.NoError(t, k.SetGroupValidationPartialSignature(ctx, newEpochID, uint32(i), &types.PartialSignature{
			ParticipantAddress: participants[i].Address,
			SlotIndices:        slots,
			Signature:          sig,
		}))
	}

	base := &types.GroupKeyValidationState{
		NewEpochId:      newEpochID,
		PreviousEpochId: previousEpochID,
		Status:          types.GroupKeyValidationStatus_GROUP_KEY_VALIDATION_STATUS_COLLECTING_SIGNATURES,
		SlotsCovered:    uint32(gasRegressionN * gasRegressionSignaturesPerParticipant),
	}
	require.NoError(t, k.SetGroupKeyValidationState(ctx, base))

	rehydrated, _, err := k.GetGroupKeyValidationState(ctx, newEpochID)
	require.NoError(t, err)
	rehydrated.SlotsCovered++
	rehydrated.PartialSignatures = nil

	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	start := metered.GasMeter().GasConsumed()
	require.NoError(t, k.SetGroupKeyValidationState(metered, rehydrated))
	used := metered.GasMeter().GasConsumed() - start

	require.Less(t, used, gasRegressionBoundedCeiling,
		"nulled-partials call must write only the base struct; got %d, ceiling %d", used, gasRegressionBoundedCeiling)

	rehydrated2, _, err := k.GetGroupKeyValidationState(ctx, newEpochID)
	require.NoError(t, err)
	rehydrated2.SlotsCovered++
	metered2 := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	start2 := metered2.GasMeter().GasConsumed()
	require.NoError(t, k.SetGroupKeyValidationState(metered2, rehydrated2))
	usedPopulated := metered2.GasMeter().GasConsumed() - start2

	require.Greater(t, usedPopulated, used*5,
		"populated (%d) must cost notably more than nulled (%d)", usedPopulated, used)
}

func TestStoreThresholdSigningRequest_GasBoundedWhenPartialSignaturesNulled(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)

	requestID := []byte("gas-regression-request")

	sigPayload := make([]byte, 48*gasRegressionSignaturesPerParticipant)
	for i := 0; i < gasRegressionN; i++ {
		addr := "submitter-" + string(rune('A'+i))
		require.NoError(t, k.SetThresholdPartialSignature(ctx, requestID, &types.PartialSignature{
			ParticipantAddress: addr,
			Signature:          sigPayload,
		}))
	}

	base := &types.ThresholdSigningRequest{
		RequestId: requestID,
		Status:    types.ThresholdSigningStatus_THRESHOLD_SIGNING_STATUS_COLLECTING_SIGNATURES,
	}
	require.NoError(t, k.storeThresholdSigningRequest(ctx, base))

	rehydrated, err := k.GetSigningStatus(ctx, requestID)
	require.NoError(t, err)
	rehydrated.Status = types.ThresholdSigningStatus_THRESHOLD_SIGNING_STATUS_COMPLETED
	rehydrated.PartialSignatures = nil

	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	start := metered.GasMeter().GasConsumed()
	require.NoError(t, k.storeThresholdSigningRequest(metered, rehydrated))
	used := metered.GasMeter().GasConsumed() - start

	require.Less(t, used, gasRegressionBoundedCeiling,
		"nulled-partials call must write only the base struct; got %d, ceiling %d", used, gasRegressionBoundedCeiling)

	rehydrated2, err := k.GetSigningStatus(ctx, requestID)
	require.NoError(t, err)
	rehydrated2.Status = types.ThresholdSigningStatus_THRESHOLD_SIGNING_STATUS_COMPLETED
	metered2 := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	start2 := metered2.GasMeter().GasConsumed()
	require.NoError(t, k.storeThresholdSigningRequest(metered2, rehydrated2))
	usedPopulated := metered2.GasMeter().GasConsumed() - start2

	require.Greater(t, usedPopulated, used*3,
		"populated (%d) must cost notably more than nulled (%d)", usedPopulated, used)
}

// The threshold-signing path reads only base-record fields (participants,
// slot public keys, group key, phase), so its epoch lookup must not pay for
// rehydrating every dealer part. With N=16 dealer parts of ~5 KB each the
// full rehydration alone is ~265k gas; a mainnet dealer part is ~34 KB at
// i_total_slots=100, so the read grows by ~100k gas per BLS participant.
func TestThresholdSigning_EpochReadSkipsDealerParts(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	const epochID = uint64(43)

	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{
			Address:        string(rune('a' + i)),
			SlotStartIndex: uint32(i),
			SlotEndIndex:   uint32(i),
		}
	}
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:        epochID,
		Participants:   participants,
		DkgPhase:       types.DKGPhase_DKG_PHASE_SIGNED,
		GroupPublicKey: []byte{1},
		TSlotsDegree:   8,
	}))
	for i := 0; i < gasRegressionN; i++ {
		require.NoError(t, k.SetDealerPart(ctx, epochID, uint32(i), makeDealerPart(participants[i].Address)))
		require.NoError(t, k.SetVerificationSubmission(ctx, epochID, uint32(i), makeVerificationSubmission()))
	}

	gasOf := func(f func(sdk.Context)) storetypes.Gas {
		metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
		f(metered)
		return metered.GasMeter().GasConsumed()
	}
	fullRead := gasOf(func(c sdk.Context) {
		full, err := k.GetEpochBLSData(c, epochID)
		require.NoError(t, err)
		require.Len(t, full.DealerParts, gasRegressionN)
	})

	signingData := types.SigningData{
		CurrentEpochId: epochID,
		ChainId:        bytes.Repeat([]byte{7}, 32),
		RequestId:      bytes.Repeat([]byte{8}, 32),
		Data:           [][]byte{bytes.Repeat([]byte{9}, 32)},
	}
	request := gasOf(func(c sdk.Context) { require.NoError(t, k.RequestThresholdSignature(c, signingData)) })
	require.Less(t, request, fullRead,
		"RequestThresholdSignature (%d gas) must not rehydrate dealer parts (full read alone %d)", request, fullRead)

	// A submitter outside the participant set fails right after the epoch
	// read, so the gas up to that point is the read plus request lookup.
	partial := gasOf(func(c sdk.Context) {
		err := k.AddPartialSignature(c, signingData.RequestId, []uint32{0}, make([]byte, 48), "outsider")
		require.ErrorContains(t, err, "not found in epoch")
	})
	require.Less(t, partial, fullRead,
		"AddPartialSignature (%d gas) must not rehydrate dealer parts (full read alone %d)", partial, fullRead)
	t.Logf("gas: full epoch read %d, RequestThresholdSignature %d, AddPartialSignature up to ownership check %d",
		fullRead, request, partial)
}

func TestGetEpochBLSDataBase_SkipsSplitFields(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	const epochID = uint64(44)

	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{Address: string(rune('a' + i)), SlotStartIndex: uint32(i), SlotEndIndex: uint32(i)}
	}
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:        epochID,
		Participants:   participants,
		DkgPhase:       types.DKGPhase_DKG_PHASE_SIGNED,
		GroupPublicKey: []byte{1},
		SlotPublicKeys: [][]byte{{2}, {3}},
		TSlotsDegree:   8,
	}))
	for i := 0; i < gasRegressionN; i++ {
		require.NoError(t, k.SetDealerPart(ctx, epochID, uint32(i), makeDealerPart(participants[i].Address)))
		require.NoError(t, k.SetVerificationSubmission(ctx, epochID, uint32(i), makeVerificationSubmission()))
	}

	full, err := k.GetEpochBLSData(ctx, epochID)
	require.NoError(t, err)
	base, err := k.GetEpochBLSDataBase(ctx, epochID)
	require.NoError(t, err)
	require.Empty(t, base.DealerParts)
	require.Empty(t, base.VerificationSubmissions)
	full.DealerParts, full.VerificationSubmissions, full.DealerComplaints = nil, nil, nil
	require.Equal(t, full, base)

	_, err = k.GetEpochBLSDataBase(ctx, epochID+1)
	require.ErrorIs(t, err, types.ErrEpochBLSDataNotFound)

	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err = k.GetEpochBLSDataBase(metered, epochID)
	require.NoError(t, err)
	baseRead := metered.GasMeter().GasConsumed()
	require.Less(t, baseRead, storetypes.Gas(50_000), "base read must not scale with dealer parts")
}

// seedEpochWithDealerParts stores an epoch whose first `parts` participants
// have submitted dealer parts, so a full GetEpochBLSData pays for all of them.
func seedEpochWithDealerParts(t *testing.T, k Keeper, ctx sdk.Context, epochID uint64, phase types.DKGPhase, parts int) []types.BLSParticipantInfo {
	t.Helper()
	participants := make([]types.BLSParticipantInfo, gasRegressionN)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{
			Address:        string(rune('a' + i)),
			SlotStartIndex: uint32(i),
			SlotEndIndex:   uint32(i),
		}
	}
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:                   epochID,
		ITotalSlots:               gasRegressionN,
		TSlotsDegree:              1,
		Participants:              participants,
		DkgPhase:                  phase,
		DealingPhaseDeadlineBlock: ctx.BlockHeight() + 100,
		GroupPublicKey:            []byte{1},
	}))
	for i := 0; i < parts; i++ {
		require.NoError(t, k.SetDealerPart(ctx, epochID, uint32(i), makeDealerPart(participants[i].Address)))
	}
	return participants
}

// Group key validation reads two epochs but only their base fields
// (participants, slot keys, group key, phase).
func TestSubmitGroupKeyValidationSignature_EpochReadsSkipDealerParts(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	ms := NewMsgServerImpl(k)
	const prevEpochID, newEpochID = uint64(46), uint64(47)
	seedEpochWithDealerParts(t, k, ctx, prevEpochID, types.DKGPhase_DKG_PHASE_SIGNED, gasRegressionN)
	seedEpochWithDealerParts(t, k, ctx, newEpochID, types.DKGPhase_DKG_PHASE_COMPLETED, gasRegressionN)

	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err := k.GetEpochBLSData(metered, prevEpochID)
	require.NoError(t, err)
	fullRead := metered.GasMeter().GasConsumed()

	// An outsider fails right after both epoch reads.
	metered = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err = ms.SubmitGroupKeyValidationSignature(metered, &types.MsgSubmitGroupKeyValidationSignature{
		Creator:          "outsider",
		NewEpochId:       newEpochID,
		SlotIndices:      []uint32{0},
		PartialSignature: make([]byte, 48),
	})
	require.ErrorContains(t, err, "not found in previous epoch")
	validation := metered.GasMeter().GasConsumed()
	require.Less(t, validation, fullRead,
		"two epoch reads (%d gas) must cost less than one full read (%d)", validation, fullRead)
	t.Logf("gas: full epoch read %d, SubmitGroupKeyValidationSignature up to participant check %d", fullRead, validation)
}

// EndBlock reads the active DKG epoch every block; only a deadline block
// needs the dealer parts, so earlier blocks must read just the base record.
func TestProcessDKGPhaseTransition_SkipsDealerPartsBeforeDeadline(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	const epochID = uint64(48)
	seedEpochWithDealerParts(t, k, ctx, epochID, types.DKGPhase_DKG_PHASE_DEALING, gasRegressionN)

	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err := k.GetEpochBLSData(metered, epochID)
	require.NoError(t, err)
	fullRead := metered.GasMeter().GasConsumed()

	metered = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	require.NoError(t, k.ProcessDKGPhaseTransitionForEpoch(metered, epochID))
	idle := metered.GasMeter().GasConsumed()
	require.Less(t, idle, fullRead/4,
		"a block before the deadline (%d gas) must not rehydrate dealer parts (full read %d)", idle, fullRead)

	base, err := k.GetEpochBLSDataBase(ctx, epochID)
	require.NoError(t, err)
	require.Equal(t, types.DKGPhase_DKG_PHASE_DEALING, base.DkgPhase)

	// The deadline block still sees every dealer part and moves the phase on.
	require.NoError(t, k.ProcessDKGPhaseTransitionForEpoch(ctx.WithBlockHeight(base.DealingPhaseDeadlineBlock), epochID))
	base, err = k.GetEpochBLSDataBase(ctx, epochID)
	require.NoError(t, err)
	require.Equal(t, types.DKGPhase_DKG_PHASE_VERIFYING, base.DkgPhase)
	t.Logf("gas: full epoch read %d, EndBlock before deadline %d", fullRead, idle)
}

// A dealer answering a complaint needs the base record and its own
// complaint, not every dealer part of the epoch.
func TestRespondDealerComplaints_GasSkipsDealerParts(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	ms := NewMsgServerImpl(k)
	const epochID = uint64(49)
	participants := seedEpochWithDealerParts(t, k, ctx, epochID, types.DKGPhase_DKG_PHASE_DISPUTING, gasRegressionN)
	base, err := k.GetEpochBLSDataBase(ctx, epochID)
	require.NoError(t, err)
	base.DisputingPhaseDeadlineBlock = ctx.BlockHeight() + 100
	require.NoError(t, k.SetEpochBLSDataBaseOnly(ctx, base))
	require.NoError(t, k.SetDealerComplaint(ctx, epochID, &types.DealerComplaint{DealerIndex: 1, ComplainerIndex: 0}))

	metered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err = k.GetEpochBLSData(metered, epochID)
	require.NoError(t, err)
	fullRead := metered.GasMeter().GasConsumed()

	msg := &types.MsgRespondDealerComplaints{
		Creator:     participants[1].Address,
		EpochId:     epochID,
		DealerIndex: 1,
		Responses: []types.DealerComplaintResponse{{
			ComplainerIndex:         0,
			ResponseShareBytes:      bytes.Repeat([]byte{1}, dkgShareBytesLen),
			ResponseOpeningMaterial: bytes.Repeat([]byte{2}, dkgOpeningSeedLen),
		}},
	}
	metered = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err = ms.RespondDealerComplaints(metered, msg)
	require.NoError(t, err)
	respond := metered.GasMeter().GasConsumed()
	require.Less(t, respond, fullRead/4,
		"RespondDealerComplaints (%d gas) must not rehydrate dealer parts (full read %d)", respond, fullRead)

	stored, err := k.GetDealerComplaint(ctx, epochID, 1, 0)
	require.NoError(t, err)
	require.True(t, stored.ResponseSubmitted)
	require.Equal(t, msg.Responses[0].ResponseShareBytes, stored.ResponseShareBytes)

	_, err = ms.RespondDealerComplaints(ctx, msg)
	require.ErrorContains(t, err, "already submitted")

	msg.Responses[0].ComplainerIndex = 2
	_, err = ms.RespondDealerComplaints(ctx, msg)
	require.ErrorContains(t, err, "complaint not found")
	t.Logf("gas: full epoch read %d, RespondDealerComplaints %d", fullRead, respond)
}

// A complaint still inline in a pre-split base record can be answered once.
func TestRespondDealerComplaints_LegacyInlineComplaint(t *testing.T) {
	k, ctx := setupBlsKeeperForRetryTests(t)
	ms := NewMsgServerImpl(k)
	const epochID = uint64(50)
	legacy := &types.EpochBLSData{
		EpochId:                     epochID,
		Participants:                []types.BLSParticipantInfo{{Address: "addr-0"}, {Address: "addr-1"}},
		DkgPhase:                    types.DKGPhase_DKG_PHASE_DISPUTING,
		DisputingPhaseDeadlineBlock: ctx.BlockHeight() + 100,
		DealerComplaints:            []types.DealerComplaint{{DealerIndex: 1, ComplainerIndex: 0, DisputedSlotIndex: 7}},
	}
	bz, err := k.cdc.Marshal(legacy)
	require.NoError(t, err)
	require.NoError(t, k.storeService.OpenKVStore(ctx).Set(types.EpochBLSDataKey(epochID), bz))

	msg := &types.MsgRespondDealerComplaints{
		Creator:     "addr-1",
		EpochId:     epochID,
		DealerIndex: 1,
		Responses: []types.DealerComplaintResponse{{
			ComplainerIndex:         0,
			ResponseShareBytes:      bytes.Repeat([]byte{1}, dkgShareBytesLen),
			ResponseOpeningMaterial: bytes.Repeat([]byte{2}, dkgOpeningSeedLen),
		}},
	}
	_, err = ms.RespondDealerComplaints(ctx, msg)
	require.NoError(t, err)

	got, err := k.GetEpochBLSData(ctx, epochID)
	require.NoError(t, err)
	require.Len(t, got.DealerComplaints, 1)
	require.True(t, got.DealerComplaints[0].ResponseSubmitted)
	require.Equal(t, uint32(7), got.DealerComplaints[0].DisputedSlotIndex)

	_, err = ms.RespondDealerComplaints(ctx, msg)
	require.ErrorContains(t, err, "already submitted")
}
