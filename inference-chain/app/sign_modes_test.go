package app_test

import (
	"context"
	"testing"
	"time"

	signingv1beta1 "cosmossdk.io/api/cosmos/tx/signing/v1beta1"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/client"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	txsigning "github.com/cosmos/cosmos-sdk/x/tx/signing"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// The node accepts only DIRECT, DIRECT_AUX and LEGACY_AMINO_JSON.
// SIGN_MODE_TEXTUAL is dropped ahead of its removal in SDK v0.54+.

// textualSignMode is SIGN_MODE_TEXTUAL by number. SDK v0.54+ reserves the
// value and drops the constant, so the tests use the raw value on both SDKs.
const textualSignMode = signing.SignMode(2)

func TestSignModes_TextualNotSupported(t *testing.T) {
	testApp := createTestApp(t)
	require.ElementsMatch(t, []signingv1beta1.SignMode{
		signingv1beta1.SignMode_SIGN_MODE_DIRECT,
		signingv1beta1.SignMode_SIGN_MODE_DIRECT_AUX,
		signingv1beta1.SignMode_SIGN_MODE_LEGACY_AMINO_JSON,
	}, testApp.TxConfig().SignModeHandler().SupportedModes())
}

func TestSignModes_CheckTx(t *testing.T) {
	testApp := createTestApp(t)
	ctx := testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})
	priv := secp256k1.GenPrivKey()
	addr := sdk.AccAddress(priv.PubKey().Address())
	fundAccount(t, ctx, testApp, addr, priv.PubKey())

	// Each tx reads the sequence from the check state, which an accepted
	// CheckTx advances and a rejected one leaves alone.
	resp := checkTxWithSignMode(t, testApp, addr, priv, textualSignMode)
	require.NotZero(t, resp.Code, "TEXTUAL tx must be rejected: log=%q", resp.Log)
	require.Contains(t, resp.Log, "sign mode")

	resp = checkTxWithSignMode(t, testApp, addr, priv, signing.SignMode_SIGN_MODE_DIRECT)
	require.Zero(t, resp.Code, "DIRECT tx must pass: log=%q", resp.Log)

	resp = checkTxWithSignMode(t, testApp, addr, priv, signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON)
	require.Zero(t, resp.Code, "LEGACY_AMINO_JSON tx must pass: log=%q", resp.Log)
}

// The rebuilt config must sign the remaining modes exactly as the depinject
// config did, including for Gonka's own messages.
func TestSignModes_SignBytesUnchanged(t *testing.T) {
	testApp := createTestApp(t)
	cdc := testApp.AppCodec()
	signingCtx := testApp.TxConfig().SigningContext()

	// Built the way x/auth/tx/config builds it, minus TEXTUAL.
	reference, err := authtx.NewTxConfigWithOptions(cdc, authtx.ConfigOptions{
		SigningOptions: &txsigning.Options{
			AddressCodec:          signingCtx.AddressCodec(),
			ValidatorAddressCodec: signingCtx.ValidatorAddressCodec(),
			FileResolver:          cdc.InterfaceRegistry(),
		},
	})
	require.NoError(t, err)

	priv := secp256k1.GenPrivKey()
	addr := sdk.AccAddress(priv.PubKey().Address())
	b := testApp.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(
		&inferencetypes.MsgSubmitNewParticipant{Creator: addr.String(), Url: "http://node:8000"},
		&banktypes.MsgSend{FromAddress: addr.String(), ToAddress: addr.String(), Amount: sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1))},
	))
	b.SetGasLimit(200_000)
	b.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1_000)))
	// DIRECT_AUX is refused for the fee payer, so another account pays.
	b.SetFeePayer(sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address()))
	b.SetMemo("sign-bytes")
	require.NoError(t, b.SetSignatures(signing.SignatureV2{
		PubKey:   priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
		Sequence: 7,
	}))

	signerData := authsigning.SignerData{
		Address:       addr.String(),
		ChainID:       TallyTestChainID,
		AccountNumber: 3,
		Sequence:      7,
		PubKey:        priv.PubKey(),
	}
	for _, mode := range []signing.SignMode{
		signing.SignMode_SIGN_MODE_DIRECT,
		signing.SignMode_SIGN_MODE_DIRECT_AUX,
		signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON,
	} {
		got, err := authsigning.GetSignBytesAdapter(context.Background(), testApp.TxConfig().SignModeHandler(), mode, signerData, b.GetTx())
		require.NoError(t, err, mode.String())
		want, err := authsigning.GetSignBytesAdapter(context.Background(), reference.SignModeHandler(), mode, signerData, b.GetTx())
		require.NoError(t, err, mode.String())
		require.Equal(t, want, got, mode.String())
	}
}

func checkTxWithSignMode(
	t *testing.T,
	testApp *app.App,
	addr sdk.AccAddress,
	priv cryptotypes.PrivKey,
	mode signing.SignMode,
) *abci.ResponseCheckTx {
	t.Helper()
	txCfg := testApp.TxConfig()
	acc := testApp.AccountKeeper.GetAccount(testApp.NewContext(true), addr)
	require.NotNil(t, acc)
	seq := acc.GetSequence()

	b := txCfg.NewTxBuilder()
	require.NoError(t, b.SetMsgs(&banktypes.MsgSend{
		FromAddress: addr.String(),
		ToAddress:   addr.String(),
		Amount:      sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)),
	}))
	b.SetGasLimit(200_000)
	b.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1_000_000)))

	var sig signing.SignatureV2
	if mode == textualSignMode {
		// The node cannot produce textual sign bytes any more, and the
		// signature content does not matter: the mode is refused first.
		sig = signing.SignatureV2{
			PubKey:   priv.PubKey(),
			Data:     &signing.SingleSignatureData{SignMode: mode, Signature: make([]byte, 64)},
			Sequence: seq,
		}
	} else {
		sig = signWithMode(t, txCfg, b, priv, mode, acc.GetAccountNumber(), seq)
	}
	require.NoError(t, b.SetSignatures(sig))

	txBytes, err := txCfg.TxEncoder()(b.GetTx())
	require.NoError(t, err)
	resp, err := testApp.CheckTx(&abci.RequestCheckTx{Tx: txBytes, Type: abci.CheckTxType_New})
	require.NoError(t, err)
	return resp
}

func signWithMode(
	t *testing.T,
	txCfg client.TxConfig,
	b client.TxBuilder,
	priv cryptotypes.PrivKey,
	mode signing.SignMode,
	accNum, seq uint64,
) signing.SignatureV2 {
	t.Helper()
	require.NoError(t, b.SetSignatures(signing.SignatureV2{
		PubKey:   priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: mode},
		Sequence: seq,
	}))
	sig, err := clienttx.SignWithPrivKey(context.Background(), mode, authsigning.SignerData{
		Address:       sdk.AccAddress(priv.PubKey().Address()).String(),
		ChainID:       TallyTestChainID,
		AccountNumber: accNum,
		Sequence:      seq,
		PubKey:        priv.PubKey(),
	}, b, priv, txCfg, seq)
	require.NoError(t, err)
	return sig
}
