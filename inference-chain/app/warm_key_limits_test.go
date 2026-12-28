package app_test

import (
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestWarmKeyLimitRollsBackAuthzGrant(t *testing.T) {
	testApp := createTestApp(t)
	ctx := warmKeyCtx(testApp)
	priv := secp256k1.GenPrivKey()
	owner := sdk.AccAddress(priv.PubKey().Address())
	markWarmKeyParticipant(t, testApp, ctx, owner)
	fundAccount(t, ctx, testApp, owner, priv.PubKey())
	marker := authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL)
	for i := 1; i <= keeper.MaxLiveWarmKeysPerParticipant; i++ {
		key := make(sdk.AccAddress, 20)
		key[0] = byte(i)
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, marker, nil))
	}
	at := ctx.BlockTime()
	commitWarmKeyGasBlock(t, testApp, at)
	key := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	msg, err := authz.NewMsgGrant(owner, key, marker, nil)
	require.NoError(t, err)
	tx := signWarmKeyTx(t, testApp, owner, priv, warmKeyTestGas, msg)
	block, err := testApp.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: testApp.LastBlockHeight() + 1, Time: at.Add(time.Second), Txs: [][]byte{tx},
	})
	require.NoError(t, err)
	require.Len(t, block.TxResults, 1)
	result := block.TxResults[0]
	require.Equal(t, types.ErrWarmKeyLiveLimit.ABCICode(), result.Code, result.Log)
	_, err = testApp.Commit()
	require.NoError(t, err)
	grant, _ := testApp.AuthzKeeper.GetAuthorization(warmKeyCtx(testApp), key, owner, types.WarmKeyGrantMarkerTypeURL)
	require.Nil(t, grant)
	require.Len(t, warmKeyEntries(t, testApp, owner), keeper.MaxLiveWarmKeysPerParticipant)
}
