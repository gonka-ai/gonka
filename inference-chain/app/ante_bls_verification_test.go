package app

import (
	"math/big"
	"testing"

	"cosmossdk.io/math"
	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authz "github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	blskeeper "github.com/productscience/inference/x/bls/keeper"
	blstypes "github.com/productscience/inference/x/bls/types"
)

func testG2Commitment(scalar int64) []byte {
	_, _, _, g2Gen := bls12381.Generators()
	var commitment bls12381.G2Affine
	commitment.ScalarMultiplication(&g2Gen, big.NewInt(scalar))
	bz := commitment.Bytes()
	return bz[:]
}

// buildBadProofVerificationMsg returns a verification vector that passes every
// cheap check and fails only at the proof for dealer 1: the proof is a valid G1
// point that is not the verifier's signature. The handler builds the dealer's
// slot keys and runs the pairing check before it rejects the message.
func buildBadProofVerificationMsg(epochID uint64, creator string) *blstypes.MsgSubmitVerificationVector {
	_, _, g1Gen, _ := bls12381.Generators()
	wrongSignature := g1Gen.Bytes()
	return &blstypes.MsgSubmitVerificationVector{
		Creator:        creator,
		EpochId:        epochID,
		DealerValidity: []bool{true, true},
		DealerValidityProofs: []blstypes.DealerValidityProof{
			{DealerIndex: 1, ProofSignature: wrongSignature[:]},
		},
	}
}

func setupVerificationAttemptAnte(t *testing.T) (blskeeper.Keeper, blstypes.MsgServer, sdk.Context, sdk.AccAddress, *mockAuthzGrantKeeper, BlsDealerAttemptDecorator) {
	t.Helper()

	cfg := sdk.GetConfig()
	cfg.SetBech32PrefixForAccount("gonka", "gonkapub")
	cfg.SetBech32PrefixForValidator("gonkavaloper", "gonkavaloperpub")
	cfg.SetBech32PrefixForConsensusNode("gonkavalcons", "gonkavalconspub")

	bk, ctx := keepertest.BlsKeeper(t)
	ctx = ctx.WithChainID("gonka-mainnet-1").WithBlockHeight(10).WithExecMode(sdk.ExecModeFinalize)
	verifier := sdk.AccAddress("verifier_participant1")
	dealer := sdk.AccAddress("dealer_participant_2")

	require.NoError(t, bk.SetEpochBLSData(ctx, blstypes.EpochBLSData{
		EpochId:                     1,
		ITotalSlots:                 2,
		TSlotsDegree:                1,
		DkgPhase:                    blstypes.DKGPhase_DKG_PHASE_VERIFYING,
		VerifyingPhaseDeadlineBlock: 15,
		Participants: []blstypes.BLSParticipantInfo{
			{Address: verifier.String(), PercentageWeight: math.LegacyNewDec(50), SlotStartIndex: 0, SlotEndIndex: 0},
			{Address: dealer.String(), PercentageWeight: math.LegacyNewDec(50), SlotStartIndex: 1, SlotEndIndex: 1},
		},
		DealerParts: []*blstypes.DealerPartStorage{
			{DealerAddress: verifier.String(), Commitments: [][]byte{testG2Commitment(3), testG2Commitment(5)}},
			{DealerAddress: dealer.String(), Commitments: [][]byte{testG2Commitment(7), testG2Commitment(11)}},
		},
		VerificationSubmissions: []*blstypes.VerificationVectorSubmission{{}, {}},
	}))

	ak := &mockAuthzGrantKeeper{}
	dec := NewBlsDealerAttemptDecorator(&bk, testMsgCodec(t), ak)
	return bk, blskeeper.NewMsgServerImpl(bk), ctx, verifier, ak, dec
}

// TestBlsDealerAttemptDecorator_VerificationVectorPersistsAcrossHandlerRollback
// verifies that a verification vector which fails at a proof check, after the
// handler has done the crypto, still uses one attempt, and that the message is
// stopped in ante once max_dealer_attempts_per_epoch is reached.
func TestBlsDealerAttemptDecorator_VerificationVectorPersistsAcrossHandlerRollback(t *testing.T) {
	bk, ms, rootCtx, verifier, _, dec := setupVerificationAttemptAnte(t)
	badMsg := buildBadProofVerificationMsg(1, verifier.String())

	runOneFinalizeTx := func() (handlerRan bool, err error) {
		anteMS := rootCtx.MultiStore().CacheMultiStore()
		anteCtx := rootCtx.WithMultiStore(anteMS)

		_, err = dec.AnteHandle(anteCtx, testFeeTx{msgs: []sdk.Msg{badMsg}, gas: 1_000_000}, false,
			func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
				return ctx, nil
			})
		if err != nil {
			return false, err
		}
		// BaseApp commits ante branch before running message handlers.
		anteMS.Write()

		msgMS := rootCtx.MultiStore().CacheMultiStore()
		msgCtx := rootCtx.WithMultiStore(msgMS)
		_, err = ms.SubmitVerificationVector(msgCtx, badMsg)
		if err == nil {
			msgMS.Write()
		}
		return true, err
	}

	for attempt := uint32(1); attempt <= blstypes.DefaultMaxDealerAttemptsPerEpoch; attempt++ {
		ran, err := runOneFinalizeTx()
		require.True(t, ran)
		require.ErrorContains(t, err, "invalid proof for dealer 1")

		recorded, getErr := bk.GetVerificationAttempts(rootCtx, 1, 0)
		require.NoError(t, getErr)
		require.Equal(t, attempt, recorded)
	}

	// Attempt #4 is rejected in ante before SubmitVerificationVector checks any proof.
	ran, err := runOneFinalizeTx()
	require.False(t, ran, "handler must not execute once attempt ceiling is reached")
	require.ErrorContains(t, err, "max verification vector attempts")

	// Nothing was stored for the verifier, and its dealer part counter is separate.
	submitted, err := bk.HasSubmittedVerificationVector(rootCtx, 1, nil, 0)
	require.NoError(t, err)
	require.False(t, submitted)
	dealerAttempts, err := bk.GetDealerPartAttempts(rootCtx, 1, 0)
	require.NoError(t, err)
	require.Equal(t, uint32(0), dealerAttempts)
}

func TestBlsDealerAttemptDecorator_BundledVerificationVectorsRejectedBeforeHandler(t *testing.T) {
	bk, _, rootCtx, verifier, _, dec := setupVerificationAttemptAnte(t)
	badMsg := buildBadProofVerificationMsg(1, verifier.String())

	// Four vectors in one tx trip the cap on the fourth in ante. Aborting ante
	// discards the ante cache, so no handler runs and no attempt is kept.
	anteMS := rootCtx.MultiStore().CacheMultiStore()
	anteCtx := rootCtx.WithMultiStore(anteMS)
	nextCalled := false
	_, err := dec.AnteHandle(
		anteCtx,
		testFeeTx{msgs: []sdk.Msg{badMsg, badMsg, badMsg, badMsg}, gas: 2_000_000},
		false,
		func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
			nextCalled = true
			return ctx, nil
		},
	)
	require.ErrorContains(t, err, "max verification vector attempts")
	require.False(t, nextCalled)

	recorded, getErr := bk.GetVerificationAttempts(rootCtx, 1, 0)
	require.NoError(t, getErr)
	require.Equal(t, uint32(0), recorded)
}

func TestBlsDealerAttemptDecorator_UnauthorizedMsgExecCannotBurnVerificationQuota(t *testing.T) {
	bk, _, rootCtx, verifier, ak, dec := setupVerificationAttemptAnte(t)
	attacker := sdk.AccAddress("attacker_account_001")
	warmKey := sdk.AccAddress("warm_key_account_001")
	badMsg := buildBadProofVerificationMsg(1, verifier.String())
	passThrough := func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		return ctx, nil
	}

	// A grantee without a grant cannot use the verifier's attempts.
	unauthExec := wrapExec(t, attacker.String(), badMsg)
	nextCalled := false
	_, err := dec.AnteHandle(rootCtx, testFeeTx{msgs: []sdk.Msg{unauthExec}, gas: 500_000}, false,
		func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
			nextCalled = true
			return ctx, nil
		})
	require.ErrorIs(t, err, authz.ErrNoAuthorizationFound)
	require.False(t, nextCalled)

	recorded, getErr := bk.GetVerificationAttempts(rootCtx, 1, 0)
	require.NoError(t, getErr)
	require.Equal(t, uint32(0), recorded)

	// A grant for another message type does not cover the verification vector.
	ak.save(warmKey, verifier, authz.NewGenericAuthorization(sdk.MsgTypeURL(&blstypes.MsgSubmitDealerPart{})))
	wrongGrantExec := wrapExec(t, warmKey.String(), badMsg)
	_, err = dec.AnteHandle(rootCtx, testFeeTx{msgs: []sdk.Msg{wrongGrantExec}, gas: 500_000}, false, passThrough)
	require.ErrorIs(t, err, authz.ErrNoAuthorizationFound)

	// Nested MsgExec carrying a verification vector is rejected.
	ak.save(warmKey, verifier, authz.NewGenericAuthorization(sdk.MsgTypeURL(badMsg)))
	nestedExec := wrapExec(t, warmKey.String(), wrapExec(t, warmKey.String(), badMsg))
	_, err = dec.AnteHandle(rootCtx, testFeeTx{msgs: []sdk.Msg{nestedExec}, gas: 500_000}, false, passThrough)
	require.ErrorIs(t, err, errNestedMsgExec)

	recorded, getErr = bk.GetVerificationAttempts(rootCtx, 1, 0)
	require.NoError(t, getErr)
	require.Equal(t, uint32(0), recorded)

	// The authorized warm key is counted up to the cap and then stopped.
	authExec := wrapExec(t, warmKey.String(), badMsg)
	for i := uint32(1); i <= blstypes.DefaultMaxDealerAttemptsPerEpoch; i++ {
		_, err = dec.AnteHandle(rootCtx, testFeeTx{msgs: []sdk.Msg{authExec}, gas: 500_000}, false, passThrough)
		require.NoError(t, err)
	}
	_, err = dec.AnteHandle(rootCtx, testFeeTx{msgs: []sdk.Msg{authExec}, gas: 500_000}, false, passThrough)
	require.ErrorContains(t, err, "max verification vector attempts")
}
