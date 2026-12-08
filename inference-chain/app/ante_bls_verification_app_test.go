package app_test

import (
	"math/big"
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	bls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	blstypes "github.com/productscience/inference/x/bls/types"
)

// TestBlsVerificationAttemptCap_RealAppCheckTxAndFinalizeBlock sends the same
// failing verification vector four times through the real ante chain and
// handler. The first three reach the handler and fail at the proof check; the
// fourth is refused in ante, and so is a later CheckTx.
func TestBlsVerificationAttemptCap_RealAppCheckTxAndFinalizeBlock(t *testing.T) {
	f := setupMsgExecCheckTx(t, true)

	g2Commitment := func(scalar int64) []byte {
		_, _, _, g2Gen := bls12381.Generators()
		var commitment bls12381.G2Affine
		commitment.ScalarMultiplication(&g2Gen, big.NewInt(scalar))
		bz := commitment.Bytes()
		return bz[:]
	}

	const epochID = uint64(43)
	dealer := sdk.AccAddress("dealer_participant_2")
	writeCtx := f.testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  f.testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})
	require.NoError(t, f.testApp.BlsKeeper.SetEpochBLSData(writeCtx, blstypes.EpochBLSData{
		EpochId:                     epochID,
		ITotalSlots:                 2,
		TSlotsDegree:                1,
		DkgPhase:                    blstypes.DKGPhase_DKG_PHASE_VERIFYING,
		VerifyingPhaseDeadlineBlock: f.testApp.LastBlockHeight() + 10,
		Participants: []blstypes.BLSParticipantInfo{
			{Address: f.granter.String(), PercentageWeight: math.LegacyNewDec(50), SlotStartIndex: 0, SlotEndIndex: 0},
			{Address: dealer.String(), PercentageWeight: math.LegacyNewDec(50), SlotStartIndex: 1, SlotEndIndex: 1},
		},
		DealerParts: []*blstypes.DealerPartStorage{
			{DealerAddress: f.granter.String(), Commitments: [][]byte{g2Commitment(3), g2Commitment(5)}},
			{DealerAddress: dealer.String(), Commitments: [][]byte{g2Commitment(7), g2Commitment(11)}},
		},
		VerificationSubmissions: []*blstypes.VerificationVectorSubmission{{}, {}},
	}))
	_, err := f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = f.testApp.Commit()
	require.NoError(t, err)

	// The proof for dealer 1 is a valid G1 point that is not the verifier's
	// signature, so the handler builds the slot keys and runs the pairing
	// check before it rejects the message.
	_, _, g1Gen, _ := bls12381.Generators()
	wrongSignature := g1Gen.Bytes()
	badMsg := &blstypes.MsgSubmitVerificationVector{
		Creator:        f.granter.String(),
		EpochId:        epochID,
		DealerValidity: []bool{true, true},
		DealerValidityProofs: []blstypes.DealerValidityProof{
			{DealerIndex: 1, ProofSignature: wrongSignature[:]},
		},
	}

	signWithSeq := func(seq uint64) []byte {
		acc := f.testApp.AccountKeeper.GetAccount(f.testApp.NewContext(true), f.granter)
		require.NotNil(t, acc)
		tx, genErr := simtestutil.GenSignedMockTx(
			rand.New(rand.NewSource(int64(seq+1))),
			f.testApp.TxConfig(),
			[]sdk.Msg{badMsg},
			sdk.NewCoins(),
			2_000_000,
			TallyTestChainID,
			[]uint64{acc.GetAccountNumber()},
			[]uint64{seq},
			f.granterKey,
		)
		require.NoError(t, genErr)
		bz, encErr := f.testApp.TxConfig().TxEncoder()(tx)
		require.NoError(t, encErr)
		return bz
	}

	baseSeq := f.testApp.AccountKeeper.GetAccount(f.testApp.NewContext(true), f.granter).GetSequence()
	txs := [][]byte{
		signWithSeq(baseSeq),
		signWithSeq(baseSeq + 1),
		signWithSeq(baseSeq + 2),
		signWithSeq(baseSeq + 3),
	}

	finResp, err := f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
		Txs:    txs,
	})
	require.NoError(t, err)
	require.Len(t, finResp.TxResults, 4)
	for i := 0; i < 3; i++ {
		require.NotEqual(t, uint32(0), finResp.TxResults[i].Code)
		require.Contains(t, finResp.TxResults[i].Log, "invalid proof for dealer 1")
	}
	require.NotEqual(t, uint32(0), finResp.TxResults[3].Code)
	require.Contains(t, finResp.TxResults[3].Log, "max verification vector attempts")

	_, err = f.testApp.Commit()
	require.NoError(t, err)

	// A later CheckTx is refused before mempool admission.
	_, checkResp := signCheckTx(t, f, []sdk.Msg{badMsg}, f.granter, f.granterKey)
	require.NotEqual(t, uint32(0), checkResp.Code)
	require.Contains(t, checkResp.Log, "max verification vector attempts")
}
