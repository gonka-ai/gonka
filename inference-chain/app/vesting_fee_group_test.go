package app_test

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cosmos/cosmos-sdk/client"
	kmultisig "github.com/cosmos/cosmos-sdk/crypto/keys/multisig"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	"github.com/cosmos/cosmos-sdk/crypto/types/multisig"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// The vesting fee group limits the account a vesting-create message can
// create, and tx_admission_params.max_signer_account_bytes limits the account
// a transaction may name. No code ties the two, so this test does: for every
// message shape it finds the largest account one transaction can create with
// the values the v0.2.17 upgrade writes, and checks that the account can still
// sign once it carries the largest public key an account can have.
//
// If this test fails after a change to the vesting group's price, ceiling or
// msg_bytes rate, or to the signer account limit, an account that can be
// created would be unable to sign.

// vestingShape builds a vesting-create message of a given size: n is the
// number of periods or of coins, whichever the shape grows.
type vestingShape struct {
	name  string
	build func(from, to sdk.AccAddress, n, attempt int, start int64) (sdk.Msg, sdk.Coins)
}

const (
	monthSeconds = int64(30 * 24 * 60 * 60)
	yearSeconds  = int64(365 * 24 * 60 * 60)
	// multisigKeys is tx_sig_limit: the most keys a signer's public key may hold.
	multisigKeys = 7
	// multisigSendGas is the gas a bank send from the largest account declares.
	multisigSendGas = 2_000_000
)

// largestAmount is the largest power of ten a coin amount can hold: 78 digits.
var largestAmount = sdkmath.NewIntFromBigInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(77), nil))

// longestDenom is a denom of the largest length the bank module accepts, 128
// characters. attempt keeps the denoms of one transaction apart from those of
// another, so that no denom's supply passes the largest amount.
func longestDenom(attempt, i int) string {
	prefix := fmt.Sprintf("d%03dx%03d", attempt, i)
	return prefix + strings.Repeat("z", 128-len(prefix))
}

// ibcDenom has the form of an IBC voucher denom: "ibc/" and 64 hex digits.
func ibcDenom(attempt, i int) string {
	return fmt.Sprintf("ibc/%032X%032X", attempt, i)
}

func coinsOf(n int, denom func(int) string, amount sdkmath.Int) sdk.Coins {
	coins := make(sdk.Coins, n)
	for i := range coins {
		coins[i] = sdk.NewCoin(denom(i), amount)
	}
	return sdk.NewCoins(coins...)
}

func periodicMsg(from, to sdk.AccAddress, start int64, periods []vestingtypes.Period) (sdk.Msg, sdk.Coins) {
	total := sdk.NewCoins()
	for _, p := range periods {
		total = total.Add(p.Amount...)
	}
	return &vestingtypes.MsgCreatePeriodicVestingAccount{
		FromAddress:    from.String(),
		ToAddress:      to.String(),
		StartTime:      start,
		VestingPeriods: periods,
	}, total
}

var vestingShapes = []vestingShape{
	{
		name: "periodic, monthly periods of 1000 GNK",
		build: func(from, to sdk.AccAddress, n, _ int, start int64) (sdk.Msg, sdk.Coins) {
			periods := make([]vestingtypes.Period, n)
			for i := range periods {
				periods[i] = vestingtypes.Period{
					Length: monthSeconds,
					Amount: sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1_000_000_000_000)),
				}
			}
			return periodicMsg(from, to, start, periods)
		},
	},
	{
		name: "periodic, smallest periods",
		build: func(from, to sdk.AccAddress, n, _ int, start int64) (sdk.Msg, sdk.Coins) {
			periods := make([]vestingtypes.Period, n)
			for i := range periods {
				periods[i] = vestingtypes.Period{
					Length: 1,
					Amount: sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)),
				}
			}
			return periodicMsg(from, to, start, periods)
		},
	},
	{
		name: "periodic, one period, IBC denoms",
		build: func(from, to sdk.AccAddress, n, attempt int, start int64) (sdk.Msg, sdk.Coins) {
			amount := coinsOf(n, func(i int) string { return ibcDenom(attempt, i) }, sdkmath.NewInt(1_000_000_000_000))
			return periodicMsg(from, to, start, []vestingtypes.Period{{Length: monthSeconds, Amount: amount}})
		},
	},
	{
		name: "periodic, one period, longest denoms and largest amounts",
		build: func(from, to sdk.AccAddress, n, attempt int, start int64) (sdk.Msg, sdk.Coins) {
			amount := coinsOf(n, func(i int) string { return longestDenom(attempt, i) }, largestAmount)
			return periodicMsg(from, to, start, []vestingtypes.Period{{Length: monthSeconds, Amount: amount}})
		},
	},
	{
		name: "periodic, two periods, longest denoms",
		build: func(from, to sdk.AccAddress, n, attempt int, start int64) (sdk.Msg, sdk.Coins) {
			// A tenth of the largest amount, so that the two periods add up
			// to an amount a coin can hold.
			amount := coinsOf(n, func(i int) string { return longestDenom(attempt, i) }, largestAmount.QuoRaw(10))
			return periodicMsg(from, to, start, []vestingtypes.Period{
				{Length: monthSeconds, Amount: amount},
				{Length: monthSeconds, Amount: amount},
			})
		},
	},
	{
		name: "continuous, longest denoms and largest amounts",
		build: func(from, to sdk.AccAddress, n, attempt int, start int64) (sdk.Msg, sdk.Coins) {
			amount := coinsOf(n, func(i int) string { return longestDenom(attempt, i) }, largestAmount)
			return &vestingtypes.MsgCreateVestingAccount{
				FromAddress: from.String(),
				ToAddress:   to.String(),
				Amount:      amount,
				EndTime:     start + yearSeconds,
			}, amount
		},
	},
	{
		name: "permanently locked, longest denoms and largest amounts",
		build: func(from, to sdk.AccAddress, n, attempt int, _ int64) (sdk.Msg, sdk.Coins) {
			amount := coinsOf(n, func(i int) string { return longestDenom(attempt, i) }, largestAmount)
			return &vestingtypes.MsgCreatePermanentLockedAccount{
				FromAddress: from.String(),
				ToAddress:   to.String(),
				Amount:      amount,
			}, amount
		},
	},
}

func TestVestingFeeGroup_LargestAccountCanSign(t *testing.T) {
	for _, shape := range vestingShapes {
		t.Run(shape.name, func(t *testing.T) {
			f := newVestingFixture(t)

			// Find the largest n one transaction can create. Each attempt
			// sends to a new address and declares the group's whole ceiling.
			attempt := 0
			fits := func(n int) bool {
				attempt++
				to := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
				res := f.create(t, shape, to, n, attempt)
				if res.Code == 0 {
					return true
				}
				require.Equal(t, sdkerrors.ErrOutOfGas.ABCICode(), res.Code,
					"n=%d must be refused for gas only: log=%q", n, res.Log)
				return false
			}
			largest, refused := 0, 1
			for fits(refused) {
				largest, refused = refused, refused*2
			}
			for refused-largest > 1 {
				mid := (largest + refused) / 2
				if fits(mid) {
					largest = mid
				} else {
					refused = mid
				}
			}
			require.Positive(t, largest, "one transaction must be able to create the smallest account")

			// Create that account at the address of a multisig key with as
			// many keys as tx_sig_limit allows: the largest public key.
			privs := make([]cryptotypes.PrivKey, multisigKeys)
			pubs := make([]cryptotypes.PubKey, multisigKeys)
			for i := range privs {
				privs[i] = secp256k1.GenPrivKey()
				pubs[i] = privs[i].PubKey()
			}
			multiPub := kmultisig.NewLegacyAminoPubKey(1, pubs)
			vestingAddr := sdk.AccAddress(multiPub.Address())

			attempt++
			res := f.create(t, shape, vestingAddr, largest, attempt)
			require.Zero(t, res.Code, "log=%q", res.Log)
			msg, _ := shape.build(f.creator, vestingAddr, largest, attempt, 1)
			created := f.storedAccountSize(t, vestingAddr)

			// The account's own coins are locked. Give it free coins for fees.
			f.mint(t, vestingAddr, sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1_000_000_000)))

			// Its first transaction stores the public key.
			first := f.multisigSend(t, vestingAddr, multiPub, privs[0], pubs)
			res = f.runBlock(t, first)
			require.Zero(t, res.Code, "log=%q", res.Log)
			withPubKey := f.storedAccountSize(t, vestingAddr)
			require.Greater(t, withPubKey, created)

			limit := int(inferencetypes.DefaultMaxSignerAccountBytes)
			t.Logf("largest n=%d, message %d bytes, account %d bytes, with a %d-key public key %d bytes, limit %d, first send used %d gas",
				largest, proto.Size(msg), created, multisigKeys, withPubKey, limit, res.GasUsed)
			require.LessOrEqual(t, withPubKey, limit,
				"the largest account one transaction can create must stay within the signer account limit")

			// With the public key stored, the account still passes CheckTx.
			second := f.multisigSend(t, vestingAddr, multiPub, privs[0], pubs)
			check, err := f.app.CheckTx(&abci.RequestCheckTx{Tx: second, Type: abci.CheckTxType_New})
			require.NoError(t, err)
			require.Zero(t, check.Code, "log=%q", check.Log)
		})
	}
}

// A vesting-create transaction may not declare more gas than the group's
// ceiling, so the search above cannot be passed by declaring more.
func TestVestingFeeGroup_DeclaredGasCeiling(t *testing.T) {
	f := newVestingFixture(t)
	to := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	msg, coins := vestingShapes[0].build(f.creator, to, 1, 1, f.now().Unix()+yearSeconds)
	f.mint(t, f.creator, coins)

	check := func(gas uint64) *abci.ResponseCheckTx {
		resp, err := f.app.CheckTx(&abci.RequestCheckTx{Tx: f.signedCreate(t, msg, gas), Type: abci.CheckTxType_New})
		require.NoError(t, err)
		return resp
	}
	over := check(inferencetypes.VestingMaxGas + 1)
	require.Equal(t, sdkerrors.ErrInvalidGasLimit.ABCICode(), over.Code, "log=%q", over.Log)
	require.Contains(t, over.Log, "exceeds vesting maximum")

	at := check(inferencetypes.VestingMaxGas)
	require.Zero(t, at.Code, "log=%q", at.Log)
}

// The test app starts from genesis, so it has the vesting group and the
// signer account limit that the v0.2.17 upgrade writes on an existing chain.
type vestingFixture struct {
	app         *app.App
	creator     sdk.AccAddress
	creatorPriv cryptotypes.PrivKey
}

func newVestingFixture(t *testing.T) *vestingFixture {
	t.Helper()
	testApp := createTestApp(t)
	f := &vestingFixture{app: testApp, creatorPriv: secp256k1.GenPrivKey()}
	f.creator = sdk.AccAddress(f.creatorPriv.PubKey().Address())

	ctx := f.uncachedCtx()
	fundAccount(t, ctx, testApp, f.creator, f.creatorPriv.PubKey())

	params, err := testApp.InferenceKeeper.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, inferencetypes.VestingFeeGroup(), params.FeeParams.GroupByName(inferencetypes.FeeGroupVesting),
		"the test must run with the vesting group the upgrade writes")
	require.True(t, params.FeeParams.IsGroupEnabled(inferencetypes.FeeGroupVesting))
	require.Equal(t, inferencetypes.DefaultTxAdmissionParams(), params.TxAdmissionParams)
	require.EqualValues(t, multisigKeys, testApp.AccountKeeper.GetParams(ctx).TxSigLimit)

	f.commitEmptyBlock(t)
	return f
}

func (f *vestingFixture) now() time.Time { return time.Now().UTC() }

func (f *vestingFixture) uncachedCtx() sdk.Context {
	return f.app.NewUncachedContext(false, cmtproto.Header{
		Height:  f.app.LastBlockHeight(),
		ChainID: TallyTestChainID,
		Time:    f.now(),
	})
}

// mint writes coins to addr between blocks.
func (f *vestingFixture) mint(t *testing.T, addr sdk.AccAddress, coins sdk.Coins) {
	t.Helper()
	ctx := f.uncachedCtx()
	require.NoError(t, f.app.BankKeeper.MintCoins(ctx, inferencetypes.TopRewardPoolAccName, coins))
	require.NoError(t, f.app.BankKeeper.SendCoinsFromModuleToAccount(ctx, inferencetypes.TopRewardPoolAccName, addr, coins))
}

func (f *vestingFixture) commitEmptyBlock(t *testing.T) {
	t.Helper()
	_, err := f.app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: f.app.LastBlockHeight() + 1, Time: f.now()})
	require.NoError(t, err)
	_, err = f.app.Commit()
	require.NoError(t, err)
}

// runBlock delivers one transaction in a block of its own and commits it.
func (f *vestingFixture) runBlock(t *testing.T, tx []byte) *abci.ExecTxResult {
	t.Helper()
	resp, err := f.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: f.app.LastBlockHeight() + 1,
		Time:   f.now(),
		Txs:    [][]byte{tx},
	})
	require.NoError(t, err)
	require.Len(t, resp.TxResults, 1)
	_, err = f.app.Commit()
	require.NoError(t, err)
	return resp.TxResults[0]
}

// create sends the shape's message of size n to a new account, declaring the
// vesting group's whole ceiling, and returns the result.
func (f *vestingFixture) create(t *testing.T, shape vestingShape, to sdk.AccAddress, n, attempt int) *abci.ExecTxResult {
	t.Helper()
	msg, coins := shape.build(f.creator, to, n, attempt, f.now().Unix()+yearSeconds)
	f.mint(t, f.creator, coins)
	return f.runBlock(t, f.signedCreate(t, msg, inferencetypes.VestingMaxGas))
}

// signedCreate signs msg from the creator at the vesting group's price.
func (f *vestingFixture) signedCreate(t *testing.T, msg sdk.Msg, gas uint64) []byte {
	t.Helper()
	b := f.app.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(msg))
	b.SetGasLimit(gas)
	fee := sdkmath.NewIntFromUint64(gas).MulRaw(int64(inferencetypes.VestingMinGasPriceNgonka))
	b.SetFeeAmount(sdk.NewCoins(sdk.NewCoin(inferencetypes.BaseCoin, fee)))
	signDirect(t, f.app, b, f.creatorPriv)
	return f.encode(t, b)
}

func (f *vestingFixture) encode(t *testing.T, b client.TxBuilder) []byte {
	t.Helper()
	bz, err := f.app.TxConfig().TxEncoder()(b.GetTx())
	require.NoError(t, err)
	return bz
}

// storedAccountSize is the length of the record the signer account check reads.
func (f *vestingFixture) storedAccountSize(t *testing.T, addr sdk.AccAddress) int {
	t.Helper()
	key, err := collections.EncodeKeyWithPrefix(authtypes.AddressStoreKeyPrefix, sdk.AccAddressKey, addr)
	require.NoError(t, err)
	bz := f.uncachedCtx().KVStore(f.app.GetKey(authtypes.StoreKey)).Get(key)
	require.NotEmpty(t, bz)
	return len(bz)
}

// multisigSend builds a bank send from the multisig account, signed by one of
// its keys. The transaction carries the whole public key.
func (f *vestingFixture) multisigSend(
	t *testing.T,
	from sdk.AccAddress,
	multiPub cryptotypes.PubKey,
	priv cryptotypes.PrivKey,
	pubs []cryptotypes.PubKey,
) []byte {
	t.Helper()
	const mode = signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON
	acc := f.app.AccountKeeper.GetAccount(f.app.NewContext(true), from)
	require.NotNil(t, acc)

	b := f.app.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(&banktypes.MsgSend{
		FromAddress: from.String(),
		ToAddress:   f.creator.String(),
		Amount:      sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 1)),
	}))
	// Every write of the account record is charged per byte, so a transaction
	// from the largest account needs more gas than one from an ordinary account.
	b.SetGasLimit(multisigSendGas)
	b.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(inferencetypes.BaseCoin, 5_000_000)))

	multiData := multisig.NewMultisig(len(pubs))
	require.NoError(t, b.SetSignatures(signing.SignatureV2{PubKey: multiPub, Data: multiData, Sequence: acc.GetSequence()}))
	signBytes, err := authsigning.GetSignBytesAdapter(context.Background(), f.app.TxConfig().SignModeHandler(), mode,
		authsigning.SignerData{
			Address:       from.String(),
			ChainID:       TallyTestChainID,
			AccountNumber: acc.GetAccountNumber(),
			Sequence:      acc.GetSequence(),
			PubKey:        multiPub,
		}, b.GetTx())
	require.NoError(t, err)
	sig, err := priv.Sign(signBytes)
	require.NoError(t, err)
	require.NoError(t, multisig.AddSignatureV2(multiData, signing.SignatureV2{
		PubKey:   priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: mode, Signature: sig},
		Sequence: acc.GetSequence(),
	}, pubs))
	require.NoError(t, b.SetSignatures(signing.SignatureV2{PubKey: multiPub, Data: multiData, Sequence: acc.GetSequence()}))
	return f.encode(t, b)
}
