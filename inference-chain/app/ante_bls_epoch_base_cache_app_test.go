package app_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authz "github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"

	blstypes "github.com/productscience/inference/x/bls/types"
)

// verifyingEpochWithGranter stores a VERIFYING base record of n participants
// with the fixture's granter at index 0, as on mainnet epoch 480 (17).
func verifyingEpochWithGranter(t *testing.T, f msgExecCheckTxFixture, epochID uint64, n int) {
	t.Helper()
	participants := make([]blstypes.BLSParticipantInfo, n)
	for i := range participants {
		addr := fmt.Sprintf("gonka1participant%02d", i)
		if i == 0 {
			addr = f.granter.String()
		}
		participants[i] = blstypes.BLSParticipantInfo{
			Address:          addr,
			PercentageWeight: math.LegacyNewDec(1),
			SlotStartIndex:   uint32(i),
			SlotEndIndex:     uint32(i),
		}
	}
	ctx := f.testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  f.testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})
	require.NoError(t, f.testApp.BlsKeeper.SetEpochBLSData(ctx, blstypes.EpochBLSData{
		EpochId:                     epochID,
		ITotalSlots:                 uint32(n),
		TSlotsDegree:                1,
		DkgPhase:                    blstypes.DKGPhase_DKG_PHASE_VERIFYING,
		VerifyingPhaseDeadlineBlock: f.testApp.LastBlockHeight() + 10,
		Participants:                participants,
	}))
	_, err := f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = f.testApp.Commit()
	require.NoError(t, err)
}

// Most mainnet vectors arrive as MsgExec from a warm key. The base record the
// app's ante decorator reads for the inner message reaches the inner handler
// through authz dispatch, and the result is the same as with a store read.
func TestBlsVerificationVector_MsgExecReusesAnteBaseRead(t *testing.T) {
	const (
		epochID = uint64(480)
		n       = 17
	)
	f := setupMsgExecCheckTx(t, true)
	vector := &blstypes.MsgSubmitVerificationVector{
		Creator:        f.granter.String(),
		EpochId:        epochID,
		DealerValidity: make([]bool, n),
	}
	persistGrant(t, f, authz.NewGenericAuthorization(sdk.MsgTypeURL(vector)), nil)
	verifyingEpochWithGranter(t, f, epochID, n)

	execMsg := authz.NewMsgExec(f.grantee, []sdk.Msg{vector})
	acc := f.testApp.AccountKeeper.GetAccount(f.testApp.NewContext(true), f.grantee)
	require.NotNil(t, acc)
	tx, err := simtestutil.GenSignedMockTx(
		rand.New(rand.NewSource(1)),
		f.testApp.TxConfig(),
		[]sdk.Msg{&execMsg},
		sdk.NewCoins(),
		2_000_000,
		TallyTestChainID,
		[]uint64{acc.GetAccountNumber()},
		[]uint64{acc.GetSequence()},
		f.granteeKey,
	)
	require.NoError(t, err)

	// The whole ante chain of the app, so a reorder that drops the context
	// value before the handler fails here.
	anteHandler := f.testApp.AnteHandler()
	handler := f.testApp.MsgServiceRouter().Handler(&execMsg)
	require.NotNil(t, handler)

	handlerGas := func(reuse bool) (uint64, *blstypes.VerificationVectorSubmission) {
		base := f.testApp.NewUncachedContext(false, cmtproto.Header{
			Height:  f.testApp.LastBlockHeight() + 1,
			ChainID: TallyTestChainID,
			Time:    time.Now().UTC(),
		})
		ctx, _ := base.CacheContext()
		ctx = ctx.WithExecMode(sdk.ExecModeFinalize).WithGasMeter(storetypes.NewInfiniteGasMeter())
		ctx, err := anteHandler(ctx, tx, false)
		require.NoError(t, err)
		if !reuse {
			_, cached := blstypes.TakeEpochBase(ctx, epochID)
			require.True(t, cached, "ante must cache the base record of the inner message")
		}
		before := ctx.GasMeter().GasConsumed()
		_, err = handler(ctx, &execMsg)
		require.NoError(t, err)
		used := ctx.GasMeter().GasConsumed() - before
		stored, err := f.testApp.BlsKeeper.GetVerificationSubmission(ctx, epochID, 0)
		require.NoError(t, err)
		return used, stored
	}

	plain, plainStored := handlerGas(false)
	reused, reusedStored := handlerGas(true)
	t.Logf("MsgExec[SubmitVerificationVector] handler gas, %d participants: %d with a store read, %d reusing the ante read (-%d)", n, plain, reused, plain-reused)
	require.Less(t, reused, plain)
	require.Equal(t, plainStored, reusedStored)
	require.Len(t, reusedStored.DealerValidity, n)

	// The same wrapper through CheckTx and FinalizeBlock: accepted once,
	// a repeat in the next block is rejected by the handler.
	txBytes, checkResp := signCheckTx(t, f, []sdk.Msg{&execMsg}, f.grantee, f.granteeKey)
	require.Equal(t, uint32(0), checkResp.Code, "CheckTx log=%q", checkResp.Log)
	finResp, err := f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
		Txs:    [][]byte{txBytes},
	})
	require.NoError(t, err)
	require.Len(t, finResp.TxResults, 1)
	require.Equal(t, uint32(0), finResp.TxResults[0].Code, "FinalizeBlock log=%q", finResp.TxResults[0].Log)
	_, err = f.testApp.Commit()
	require.NoError(t, err)

	ctx := f.testApp.NewContext(true)
	stored, err := f.testApp.BlsKeeper.GetVerificationSubmission(ctx, epochID, 0)
	require.NoError(t, err)
	require.Equal(t, reusedStored, stored)
	baseAfter, err := f.testApp.BlsKeeper.GetEpochBLSDataBase(ctx, epochID)
	require.NoError(t, err)
	require.Equal(t, blstypes.DKGPhase_DKG_PHASE_VERIFYING, baseAfter.DkgPhase)
	require.Len(t, baseAfter.Participants, n)

	repeatBytes, _ := signCheckTx(t, f, []sdk.Msg{&execMsg}, f.grantee, f.granteeKey)
	finResp, err = f.testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.testApp.LastBlockHeight() + 1,
		Time:   time.Now().UTC(),
		Txs:    [][]byte{repeatBytes},
	})
	require.NoError(t, err)
	require.NotEqual(t, uint32(0), finResp.TxResults[0].Code)
	require.Contains(t, finResp.TxResults[0].Log, "already submitted verification vector")
	_, err = f.testApp.Commit()
	require.NoError(t, err)
}
