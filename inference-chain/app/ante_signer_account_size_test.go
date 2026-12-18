package app_test

import (
	"context"
	"testing"
	"time"

	"cosmossdk.io/collections"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/client"
	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

const (
	// Periods of a periodic vesting account stored in less than
	// DefaultMaxSignerAccountBytes, and of one stored in more.
	periodsWithinSignerLimit = 100
	periodsOverSignerLimit   = 600

	signerLimit = int(inferencetypes.DefaultMaxSignerAccountBytes)
)

// The wired ante chain accepts a transaction from accounts within the limit
// and rejects one that names a larger account as signer, fee payer or fee
// granter.
func TestSignerAccountSize_CheckTx(t *testing.T) {
	testApp := createTestApp(t)
	ctx := testApp.NewUncachedContext(false, cmtproto.Header{
		Height:  testApp.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    time.Now().UTC(),
	})

	plainPriv, plain := newFundedAccount(t, ctx, testApp)
	withinPriv, within := newFundedAccount(t, ctx, testApp)
	overPriv, over := newFundedAccount(t, ctx, testApp)

	withinSize := storeAsPeriodicVesting(t, ctx, testApp, within, periodsWithinSignerLimit)
	overSize := storeAsPeriodicVesting(t, ctx, testApp, over, periodsOverSignerLimit)
	require.Less(t, withinSize, signerLimit)
	require.Greater(t, overSize, signerLimit)

	t.Run("plain signer passes", func(t *testing.T) {
		b := newSendTx(t, testApp, plain)
		signDirect(t, testApp, b, plainPriv)
		resp := checkTx(t, testApp, b)
		require.Zero(t, resp.Code, "log=%q", resp.Log)
	})

	t.Run("vesting signer within the limit passes", func(t *testing.T) {
		b := newSendTx(t, testApp, within)
		signDirect(t, testApp, b, withinPriv)
		resp := checkTx(t, testApp, b)
		require.Zero(t, resp.Code, "log=%q", resp.Log)
	})

	// The rejected transactions carry placeholder signatures: the size check
	// runs before any signature is read.
	t.Run("signer over the limit is rejected", func(t *testing.T) {
		b := newSendTx(t, testApp, over)
		setPlaceholderSignatures(t, b, overPriv)
		requireRejectedForSize(t, checkTx(t, testApp, b), over)
	})

	t.Run("fee payer over the limit is rejected", func(t *testing.T) {
		b := newSendTx(t, testApp, plain)
		b.SetFeePayer(over)
		setPlaceholderSignatures(t, b, plainPriv, overPriv)
		requireRejectedForSize(t, checkTx(t, testApp, b), over)
	})

	t.Run("fee granter over the limit is rejected", func(t *testing.T) {
		b := newSendTx(t, testApp, plain)
		b.SetFeeGranter(over)
		setPlaceholderSignatures(t, b, plainPriv)
		requireRejectedForSize(t, checkTx(t, testApp, b), over)
	})

	// One signer more than tx_sig_limit, none with a public key in the
	// transaction: the count of public keys is zero, the count of signers is not.
	t.Run("more signers than tx_sig_limit is rejected", func(t *testing.T) {
		sigLimit := int(testApp.AccountKeeper.GetParams(ctx).TxSigLimit)
		b := newMultiSendTx(t, testApp, sigLimit+1)
		sigs := make([]signing.SignatureV2, sigLimit+1)
		for i := range sigs {
			sigs[i] = signing.SignatureV2{Data: &signing.SingleSignatureData{
				SignMode:  signing.SignMode_SIGN_MODE_DIRECT,
				Signature: make([]byte, 64),
			}}
		}
		require.NoError(t, b.SetSignatures(sigs...))
		resp := checkTx(t, testApp, b)
		require.Equal(t, sdkerrors.ErrTooManySignatures.ABCICode(), resp.Code, "log=%q", resp.Log)
		require.Contains(t, resp.Log, "more than tx_sig_limit")
	})
}

// The limit is inclusive, the stored value is not decoded, and the read is
// not charged to the transaction.
func TestSignerAccountSize_Decorator(t *testing.T) {
	testApp := createTestApp(t)
	authKey := testApp.GetKey(authtypes.StoreKey)
	decorator := app.NewSignerAccountSizeDecorator(runtime.NewKVStoreService(authKey), testApp.AccountKeeper, &testApp.InferenceKeeper)

	testCases := []struct {
		name   string
		size   int
		expErr bool
	}{
		{name: "no account stored", size: 0},
		{name: "at the limit", size: signerLimit},
		{name: "one byte over the limit", size: signerLimit + 1, expErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testApp.NewUncachedContext(false, cmtproto.Header{ChainID: TallyTestChainID})
			signer := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
			if tc.size > 0 {
				// Not a valid account encoding: the decorator must not decode it.
				key, err := collections.EncodeKeyWithPrefix(authtypes.AddressStoreKeyPrefix, sdk.AccAddressKey, signer)
				require.NoError(t, err)
				ctx.KVStore(authKey).Set(key, make([]byte, tc.size))
			}
			b := newSendTx(t, testApp, signer)

			ctx = ctx.WithGasMeter(storetypes.NewGasMeter(1_000_000))
			nextCalled := false
			_, err := decorator.AnteHandle(ctx, b.GetTx(), false,
				func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
					nextCalled = true
					return ctx, nil
				})

			require.Zero(t, ctx.GasMeter().GasConsumed(), "the size read must not be charged")
			if tc.expErr {
				require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
				require.ErrorContains(t, err, signer.String())
				require.False(t, nextCalled)
				return
			}
			require.NoError(t, err)
			require.True(t, nextCalled)
		})
	}
}

// The limit is the governance param, not a compiled number.
func TestSignerAccountSize_LimitFromParams(t *testing.T) {
	testApp := createTestApp(t)
	authKey := testApp.GetKey(authtypes.StoreKey)
	decorator := app.NewSignerAccountSizeDecorator(runtime.NewKVStoreService(authKey), testApp.AccountKeeper, &testApp.InferenceKeeper)
	ctx := testApp.NewUncachedContext(false, cmtproto.Header{ChainID: TallyTestChainID})

	const lowered = inferencetypes.MinSignerAccountBytes
	params, err := testApp.InferenceKeeper.GetParams(ctx)
	require.NoError(t, err)
	params.TxAdmissionParams.MaxSignerAccountBytes = lowered
	require.NoError(t, testApp.InferenceKeeper.SetParams(ctx, params))

	run := func(size uint64) error {
		signer := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		key, err := collections.EncodeKeyWithPrefix(authtypes.AddressStoreKeyPrefix, sdk.AccAddressKey, signer)
		require.NoError(t, err)
		ctx.KVStore(authKey).Set(key, make([]byte, size))
		_, err = decorator.AnteHandle(ctx, newSendTx(t, testApp, signer).GetTx(), false,
			func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) { return ctx, nil })
		return err
	}
	require.NoError(t, run(lowered))
	require.ErrorIs(t, run(lowered+1), sdkerrors.ErrInvalidRequest)
}

// A transaction may name tx_sig_limit signers and no more. The count is taken
// before any account record is read.
func TestSignerAccountSize_SignerCount(t *testing.T) {
	testApp := createTestApp(t)
	authKey := testApp.GetKey(authtypes.StoreKey)
	decorator := app.NewSignerAccountSizeDecorator(runtime.NewKVStoreService(authKey), testApp.AccountKeeper, &testApp.InferenceKeeper)
	ctx := testApp.NewUncachedContext(false, cmtproto.Header{ChainID: TallyTestChainID})
	sigLimit := int(testApp.AccountKeeper.GetParams(ctx).TxSigLimit)

	run := func(signers int) (bool, uint64, error) {
		metered := ctx.WithGasMeter(storetypes.NewGasMeter(1_000_000))
		nextCalled := false
		_, err := decorator.AnteHandle(metered, newMultiSendTx(t, testApp, signers).GetTx(), false,
			func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
				nextCalled = true
				return ctx, nil
			})
		return nextCalled, metered.GasMeter().GasConsumed(), err
	}

	nextCalled, gas, err := run(sigLimit)
	require.NoError(t, err)
	require.True(t, nextCalled)
	require.Zero(t, gas, "the param reads must not be charged")

	nextCalled, gas, err = run(sigLimit + 1)
	require.ErrorIs(t, err, sdkerrors.ErrTooManySignatures)
	require.False(t, nextCalled)
	require.Zero(t, gas)
}

// newMultiSendTx builds a transaction of one MsgSend per signer, each from a
// new address, so it names that many signers.
func newMultiSendTx(t *testing.T, testApp *app.App, signers int) client.TxBuilder {
	t.Helper()
	msgs := make([]sdk.Msg, signers)
	for i := range msgs {
		from := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		msgs[i] = &banktypes.MsgSend{
			FromAddress: from.String(),
			ToAddress:   from.String(),
			Amount:      sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)),
		}
	}
	b := testApp.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(msgs...))
	b.SetGasLimit(500_000)
	b.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 5_000_000)))
	return b
}

func newFundedAccount(t *testing.T, ctx sdk.Context, testApp *app.App) (cryptotypes.PrivKey, sdk.AccAddress) {
	t.Helper()
	priv := secp256k1.GenPrivKey()
	addr := sdk.AccAddress(priv.PubKey().Address())
	fundAccount(t, ctx, testApp, addr, priv.PubKey())
	return priv, addr
}

// storeAsPeriodicVesting replaces the account at addr with a periodic vesting
// account of the given number of periods, written through the keeper. It
// returns the size of the stored record.
func storeAsPeriodicVesting(t *testing.T, ctx sdk.Context, testApp *app.App, addr sdk.AccAddress, periods int) int {
	t.Helper()
	base, ok := testApp.AccountKeeper.GetAccount(ctx, addr).(*authtypes.BaseAccount)
	require.True(t, ok)

	vestingPeriods := make(vestingtypes.Periods, periods)
	for i := range vestingPeriods {
		vestingPeriods[i] = vestingtypes.Period{
			Length: 1,
			Amount: sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)),
		}
	}
	total := sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, int64(periods)))
	start := ctx.BlockTime().Add(24 * time.Hour).Unix()
	acc, err := vestingtypes.NewPeriodicVestingAccount(base, total, start, vestingPeriods)
	require.NoError(t, err)
	testApp.AccountKeeper.SetAccount(ctx, acc)

	bz, err := testApp.AppCodec().MarshalInterface(acc)
	require.NoError(t, err)
	return len(bz)
}

func newSendTx(t *testing.T, testApp *app.App, from sdk.AccAddress) client.TxBuilder {
	t.Helper()
	b := testApp.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(&banktypes.MsgSend{
		FromAddress: from.String(),
		ToAddress:   from.String(),
		Amount:      sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)),
	}))
	b.SetGasLimit(500_000)
	b.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 5_000_000)))
	return b
}

func signDirect(t *testing.T, testApp *app.App, b client.TxBuilder, priv cryptotypes.PrivKey) {
	t.Helper()
	const mode = signing.SignMode_SIGN_MODE_DIRECT
	addr := sdk.AccAddress(priv.PubKey().Address())
	acc := testApp.AccountKeeper.GetAccount(testApp.NewContext(true), addr)
	require.NotNil(t, acc)

	require.NoError(t, b.SetSignatures(signing.SignatureV2{
		PubKey:   priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: mode},
		Sequence: acc.GetSequence(),
	}))
	sig, err := clienttx.SignWithPrivKey(context.Background(), mode, authsigning.SignerData{
		Address:       addr.String(),
		ChainID:       TallyTestChainID,
		AccountNumber: acc.GetAccountNumber(),
		Sequence:      acc.GetSequence(),
		PubKey:        priv.PubKey(),
	}, b, priv, testApp.TxConfig(), acc.GetSequence())
	require.NoError(t, err)
	require.NoError(t, b.SetSignatures(sig))
}

func setPlaceholderSignatures(t *testing.T, b client.TxBuilder, privs ...cryptotypes.PrivKey) {
	t.Helper()
	sigs := make([]signing.SignatureV2, len(privs))
	for i, priv := range privs {
		sigs[i] = signing.SignatureV2{
			PubKey: priv.PubKey(),
			Data: &signing.SingleSignatureData{
				SignMode:  signing.SignMode_SIGN_MODE_DIRECT,
				Signature: make([]byte, 64),
			},
		}
	}
	require.NoError(t, b.SetSignatures(sigs...))
}

func checkTx(t *testing.T, testApp *app.App, b client.TxBuilder) *abci.ResponseCheckTx {
	t.Helper()
	txBytes, err := testApp.TxConfig().TxEncoder()(b.GetTx())
	require.NoError(t, err)
	resp, err := testApp.CheckTx(&abci.RequestCheckTx{Tx: txBytes, Type: abci.CheckTxType_New})
	require.NoError(t, err)
	return resp
}

func requireRejectedForSize(t *testing.T, resp *abci.ResponseCheckTx, account sdk.AccAddress) {
	t.Helper()
	require.Equal(t, sdkerrors.ErrInvalidRequest.ABCICode(), resp.Code, "log=%q", resp.Log)
	require.Contains(t, resp.Log, account.String())
	require.Contains(t, resp.Log, "is stored in")
}
