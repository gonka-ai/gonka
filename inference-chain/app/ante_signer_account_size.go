package app

import (
	"context"

	"cosmossdk.io/collections"
	corestoretypes "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// SignerLimitAccountKeeper reads the auth params, for tx_sig_limit.
type SignerLimitAccountKeeper interface {
	GetParams(ctx context.Context) authtypes.Params
}

// TxAdmissionParamsKeeper reads the inference params, for
// tx_admission_params.max_signer_account_bytes.
type TxAdmissionParamsKeeper interface {
	GetParams(ctx context.Context) (inferencetypes.Params, error)
}

// SignerAccountSizeDecorator bounds the accounts a transaction makes the
// node load before its signatures are checked. It rejects a transaction
// that names more signers than tx_sig_limit, and one whose signer, fee payer
// or fee granter account is stored in more bytes than
// tx_admission_params.max_signer_account_bytes.
//
// ValidateSigCountDecorator counts the public keys present in the
// transaction, and a signer without a public key counts as none, so it does
// not bound the number of signers. Signature verification refuses a signer
// without a public key, so a transaction that is accepted today has at most
// tx_sig_limit signers.
//
// It runs before every decorator that loads an account. It reads the stored
// bytes and does not decode them. Neither that read nor the two param reads
// are metered, so the gas of a transaction that passes is the same as
// without this decorator.
type SignerAccountSizeDecorator struct {
	authStore       corestoretypes.KVStoreService
	accountKeeper   SignerLimitAccountKeeper
	inferenceKeeper TxAdmissionParamsKeeper
}

// NewSignerAccountSizeDecorator takes the store service of the auth module,
// the account keeper and the inference keeper.
func NewSignerAccountSizeDecorator(
	authStore corestoretypes.KVStoreService,
	accountKeeper SignerLimitAccountKeeper,
	inferenceKeeper TxAdmissionParamsKeeper,
) SignerAccountSizeDecorator {
	return SignerAccountSizeDecorator{
		authStore:       authStore,
		accountKeeper:   accountKeeper,
		inferenceKeeper: inferenceKeeper,
	}
}

func (d SignerAccountSizeDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	sigTx, ok := tx.(authsigning.SigVerifiableTx)
	if !ok {
		return ctx, errorsmod.Wrap(sdkerrors.ErrTxDecode, "invalid tx type")
	}
	addrs, err := sigTx.GetSigners()
	if err != nil {
		return ctx, err
	}

	unmetered := ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())

	sigLimit := d.accountKeeper.GetParams(unmetered).TxSigLimit
	if uint64(len(addrs)) > sigLimit {
		return ctx, errorsmod.Wrapf(sdkerrors.ErrTooManySignatures,
			"transaction names %d signers, more than tx_sig_limit %d", len(addrs), sigLimit)
	}

	params, err := d.inferenceKeeper.GetParams(unmetered)
	if err != nil {
		return ctx, err
	}
	maxBytes := params.TxAdmissionParams.SignerAccountBytesLimit()

	if feeTx, ok := tx.(sdk.FeeTx); ok {
		addrs = append(addrs, feeTx.FeePayer(), feeTx.FeeGranter())
	}

	store := d.authStore.OpenKVStore(unmetered)
	for _, addr := range addrs {
		if len(addr) == 0 {
			continue
		}
		key, err := collections.EncodeKeyWithPrefix(authtypes.AddressStoreKeyPrefix, sdk.AccAddressKey, sdk.AccAddress(addr))
		if err != nil {
			return ctx, err
		}
		bz, err := store.Get(key)
		if err != nil {
			return ctx, err
		}
		if uint64(len(bz)) > maxBytes {
			return ctx, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
				"account %s is stored in %d bytes, more than %d",
				sdk.AccAddress(addr), len(bz), maxBytes)
		}
	}
	return next(ctx, tx, simulate)
}
