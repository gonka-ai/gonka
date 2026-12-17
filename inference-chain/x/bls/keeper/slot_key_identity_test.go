package keeper

import (
	"bytes"
	"testing"

	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/bls/types"
)

// The owner of a slot receives every dealer's share for that slot. After the
// other dealer parts are on chain it can choose its own polynomial so that
// the aggregated share of its slot is zero. Its own share for the slot is not
// zero, so its dealer part passes the per-dealer checks and every verifier
// votes it valid.
//
// The DKG must still complete. The aggregated key of that one slot is the
// identity, a signature for it is rejected, and every other slot signs.
func TestCompleteDKG_IdentitySlotKeyDisablesOnlyThatSlot(t *testing.T) {
	k, ctx := setupTimingKeeper(t)

	const (
		epochID         = uint64(60)
		totalSlots      = uint32(4)
		numParticipants = 4
		commitmentCount = 3
		attacker        = 3 // owns slot 3
	)
	participants := buildTimingParticipants(totalSlots, numParticipants)
	dealerCoeffs, _ := buildDealerCoefficients(numParticipants, commitmentCount)

	var attackerX fr.Element
	attackerX.SetUint64(uint64(attacker + 1))

	// What the attacker learns from the shares the other dealers sent it.
	var sumOthers fr.Element
	for dealer := 0; dealer < numParticipants; dealer++ {
		if dealer == attacker {
			continue
		}
		share := evalPolynomial(dealerCoeffs[dealer], attackerX)
		sumOthers.Add(&sumOthers, &share)
	}
	// It keeps its higher coefficients and solves the constant term so that
	// its own share at its slot is minus that sum.
	dealerCoeffs[attacker][0].SetZero()
	rest := evalPolynomial(dealerCoeffs[attacker], attackerX)
	var constant fr.Element
	constant.Add(&sumOthers, &rest)
	constant.Neg(&constant)
	dealerCoeffs[attacker][0] = constant

	// The attacker's part is not rejected on its own: none of its shares is zero.
	for slot := uint32(0); slot < totalSlots; slot++ {
		var x fr.Element
		x.SetUint64(uint64(slot + 1))
		share := evalPolynomial(dealerCoeffs[attacker], x)
		require.False(t, share.IsZero(), "attacker share at slot %d", slot)
	}

	_, _, _, g2Gen := bls12381.Generators()
	totalCoeffs := make([]fr.Element, commitmentCount)
	dealerParts := make([]*types.DealerPartStorage, numParticipants)
	submissions := make([]*types.VerificationVectorSubmission, numParticipants)
	allValid := make([]bool, numParticipants)
	for i := range allValid {
		allValid[i] = true
	}
	for dealer := 0; dealer < numParticipants; dealer++ {
		commitments := make([][]byte, commitmentCount)
		for j := 0; j < commitmentCount; j++ {
			commitments[j] = g2BytesFromScalar(g2Gen, dealerCoeffs[dealer][j])
			totalCoeffs[j].Add(&totalCoeffs[j], &dealerCoeffs[dealer][j])
		}
		dealerParts[dealer] = &types.DealerPartStorage{
			DealerAddress: participants[dealer].Address,
			Commitments:   commitments,
		}
		submissions[dealer] = &types.VerificationVectorSubmission{DealerValidity: allValid}
	}

	epoch := types.EpochBLSData{
		EpochId:                 epochID,
		ITotalSlots:             totalSlots,
		TSlotsDegree:            uint32(commitmentCount - 1),
		Participants:            participants,
		DkgPhase:                types.DKGPhase_DKG_PHASE_DISPUTING,
		DealerParts:             dealerParts,
		VerificationSubmissions: submissions,
	}
	require.NoError(t, k.SetEpochBLSData(ctx, epoch))

	require.NoError(t, k.CompleteDKG(ctx, &epoch))
	require.Equal(t, types.DKGPhase_DKG_PHASE_COMPLETED, epoch.DkgPhase)
	require.Equal(t, allValid, epoch.ValidDealers)
	require.Len(t, epoch.SlotPublicKeys, int(totalSlots))

	messageHash := bytes.Repeat([]byte{5}, 32)
	messageG1, err := k.hashToG1(messageHash)
	require.NoError(t, err)
	slotScalars := computeSlotScalars(totalCoeffs, totalSlots)
	require.True(t, slotScalars[attacker].IsZero(), "the aggregated share of the attacker's slot is zero")

	for slot := uint32(0); slot < totalSlots; slot++ {
		signature := g1SignatureFromScalar(messageG1, slotScalars[slot])
		verified := k.verifyBLSPartialSignatureBlst(signature, messageHash, &epoch, []uint32{slot})
		if slot == attacker {
			require.False(t, verified, "the zeroed slot must not sign")
			continue
		}
		require.True(t, verified, "slot %d must still sign", slot)
	}
	// A valid signature from another slot does not pass for the zeroed slot either.
	borrowed := g1SignatureFromScalar(messageG1, slotScalars[0])
	require.False(t, k.verifyBLSPartialSignatureBlst(borrowed, messageHash, &epoch, []uint32{attacker}))
}
