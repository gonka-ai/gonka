package keeper_test

import (
	"fmt"
	"testing"

	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/bls/keeper"
	"github.com/productscience/inference/x/bls/types"
)

func dealingEpochWithParticipants(t *testing.T, k keeper.Keeper, ctx sdk.Context, epochID uint64, n int) {
	participants := make([]types.BLSParticipantInfo, n)
	for i := range participants {
		participants[i] = types.BLSParticipantInfo{
			Address:            fmt.Sprintf("gonka1participant%02d", i),
			Secp256K1PublicKey: make([]byte, 33),
			PercentageWeight:   math.LegacyNewDec(1),
			SlotStartIndex:     uint32(i),
			SlotEndIndex:       uint32(i),
		}
	}
	require.NoError(t, k.SetEpochBLSData(ctx, types.EpochBLSData{
		EpochId:                   epochID,
		ITotalSlots:               uint32(n),
		TSlotsDegree:              1,
		DkgPhase:                  types.DKGPhase_DKG_PHASE_DEALING,
		DealingPhaseDeadlineBlock: ctx.BlockHeight() + 100,
		Participants:              participants,
	}))
}

func dealerPartMsg(t *testing.T, ctx sdk.Context, epochID uint64, creator string, n int) *types.MsgSubmitDealerPart {
	commitments, proofs := buildValidTestDealerCommitmentsAndProofs(t, ctx.ChainID(), epochID, creator, []fr.Element{fr.NewElement(7), fr.NewElement(3)})
	shares := make([]types.EncryptedSharesForParticipant, n)
	for i := range shares {
		shares[i] = types.EncryptedSharesForParticipant{EncryptedShares: [][]byte{dummyEncryptedShare(byte(i + 1))}}
	}
	return &types.MsgSubmitDealerPart{Creator: creator, EpochId: epochID, Commitments: commitments, CommitmentProofs: proofs, EncryptedSharesForParticipants: shares}
}

// The handler reuses the base record the ante check read in the same tx and
// still rejects a second part from the same dealer in that tx.
func TestSubmitDealerPart_ReusesAnteBaseRead(t *testing.T) {
	const n = 17
	gasFor := func(cache bool) (uint64, error) {
		k, ms, goCtx := setupMsgServerDealer(t)
		ctx := sdk.UnwrapSDKContext(goCtx)
		dealingEpochWithParticipants(t, k, ctx, 1, n)
		msg := dealerPartMsg(t, ctx, 1, "gonka1participant03", n)
		if cache {
			ctx = types.WithEpochBaseCache(ctx)
		}
		ctx = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
		require.NoError(t, k.CheckAndRecordDealerPartAttempt(ctx, msg, true))
		require.NoError(t, k.CheckAndRecordDealerPartAttempt(ctx, msg, true)) // same dealer twice in one tx
		before := ctx.GasMeter().GasConsumed()
		_, err := ms.SubmitDealerPart(ctx, msg)
		require.NoError(t, err)
		used := ctx.GasMeter().GasConsumed() - before
		_, err = ms.SubmitDealerPart(ctx, msg)
		return used, err
	}

	plain, errPlain := gasFor(false)
	cached, errCached := gasFor(true)
	require.ErrorContains(t, errPlain, "already submitted dealer part")
	require.ErrorContains(t, errCached, "already submitted dealer part")
	t.Logf("SubmitDealerPart handler gas, %d participants: %d without the ante read, %d with it (-%d)", n, plain, cached, plain-cached)
	require.Less(t, cached, plain)
}

// Without the ante-attached cache (or for another epoch) the handler reads and
// rejects exactly as before.
func TestSubmitDealerPart_CacheMissReadsStore(t *testing.T) {
	k, ms, goCtx := setupMsgServerDealer(t)
	ctx := types.WithEpochBaseCache(sdk.UnwrapSDKContext(goCtx))
	dealingEpochWithParticipants(t, k, ctx, 1, 3)
	dealingEpochWithParticipants(t, k, ctx, 2, 3)
	require.NoError(t, k.CheckAndRecordDealerPartAttempt(ctx, dealerPartMsg(t, ctx, 1, "gonka1participant00", 3), true))

	_, err := ms.SubmitDealerPart(ctx, dealerPartMsg(t, ctx, 2, "gonka1participant01", 3))
	require.NoError(t, err)
	_, err = ms.SubmitDealerPart(ctx, dealerPartMsg(t, ctx, 3, "gonka1participant01", 3))
	require.ErrorContains(t, err, "failed to get epoch 3 BLS data")
	_, err = ms.SubmitDealerPart(ctx, dealerPartMsg(t, ctx, 1, "gonka1outsider", 3))
	require.ErrorContains(t, err, "is not a participant")
}

// Two vectors in one tx: the first handler reuses the ante read, the second
// reads the store after the first handler's base write. A repeat is rejected.
func TestSubmitVerificationVector_ReusesAnteBaseRead(t *testing.T) {
	const n = 17
	run := func(cache bool) (uint64, error) {
		k, ms, goCtx := setupMsgServerVerification(t)
		ctx := sdk.UnwrapSDKContext(goCtx)
		require.NoError(t, k.SetEpochBLSData(ctx, createTestEpochBLSDataInVerifyingPhase(1, n)))
		if cache {
			ctx = types.WithEpochBaseCache(ctx)
		}
		ctx = ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
		a := &types.MsgSubmitVerificationVector{Creator: "participant1", EpochId: 1, DealerValidity: make([]bool, n)}
		b := &types.MsgSubmitVerificationVector{Creator: "participant2", EpochId: 1, DealerValidity: make([]bool, n)}
		require.NoError(t, k.CheckAndRecordVerificationVectorAttempt(ctx, a, true))
		require.NoError(t, k.CheckAndRecordVerificationVectorAttempt(ctx, b, true))
		before := ctx.GasMeter().GasConsumed()
		_, err := ms.SubmitVerificationVector(ctx, a)
		require.NoError(t, err)
		used := ctx.GasMeter().GasConsumed() - before
		_, err = ms.SubmitVerificationVector(ctx, b)
		require.NoError(t, err)
		stored, err := k.GetEpochBLSData(ctx, 1)
		require.NoError(t, err)
		require.Len(t, stored.VerificationSubmissions[0].DealerValidity, n)
		require.Len(t, stored.VerificationSubmissions[1].DealerValidity, n)
		_, err = ms.SubmitVerificationVector(ctx, a)
		return used, err
	}

	plain, errPlain := run(false)
	cached, errCached := run(true)
	require.ErrorContains(t, errPlain, "already submitted verification vector")
	require.ErrorContains(t, errCached, "already submitted verification vector")
	t.Logf("SubmitVerificationVector handler gas, %d participants: %d without the ante read, %d with it (-%d)", n, plain, cached, plain-cached)
	require.Less(t, cached, plain)
}
