package app

import (
	txsigning "cosmossdk.io/x/tx/signing"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
)

// WithoutTextualSignMode rebuilds the depinject TxConfig with the default sign
// modes (DIRECT, DIRECT_AUX, LEGACY_AMINO_JSON).
//
// x/auth/tx/config adds SIGN_MODE_TEXTUAL whenever a bank keeper is present.
// Nothing in Gonka signs with TEXTUAL, and SDK v0.54+ removes it upstream.
//
// The signing context is carried over unchanged, so the remaining sign modes
// produce the same sign bytes as before.
//
// This changes which txs are valid, so it must ship in a chain upgrade.
//
// The CLI builds its own TxConfig through depinject and applies this too.
func WithoutTextualSignMode(cdc codec.Codec, txConfig client.TxConfig) client.TxConfig {
	signingCtx := txConfig.SigningContext()
	cfg, err := authtx.NewTxConfigWithOptions(cdc, authtx.ConfigOptions{
		EnabledSignModes: authtx.DefaultSignModes,
		SigningContext:   signingCtx,
		// Same resolvers as the depinject build: FileResolver is the interface
		// registry there, TypeResolver is left nil (handlers use GlobalTypes).
		SigningOptions: &txsigning.Options{
			FileResolver:          signingCtx.FileResolver(),
			AddressCodec:          signingCtx.AddressCodec(),
			ValidatorAddressCodec: signingCtx.ValidatorAddressCodec(),
		},
	})
	if err != nil {
		//nolint:forbidigo
		//init code:
		panic(err)
	}
	return cfg
}
