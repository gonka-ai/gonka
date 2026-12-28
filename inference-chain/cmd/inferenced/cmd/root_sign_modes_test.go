package cmd

import (
	"testing"

	signingv1beta1 "cosmossdk.io/api/cosmos/tx/signing/v1beta1"
	"cosmossdk.io/depinject"
	"cosmossdk.io/log/v2"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app"
)

// The CLI offers the sign modes the node accepts: DIRECT, DIRECT_AUX and
// LEGACY_AMINO_JSON. The client context is built the way NewRootCmd builds it.
func TestClientContext_SignModesMatchNode(t *testing.T) {
	initSDKConfig()

	var clientCtx client.Context
	require.NoError(t, depinject.Inject(
		depinject.Configs(app.AppConfig(),
			depinject.Supply(
				log.NewNopLogger(),
			),
			depinject.Provide(
				ProvideClientContext,
				ProvideKeyring,
			),
		),
		&clientCtx,
	))

	require.ElementsMatch(t, []signingv1beta1.SignMode{
		signingv1beta1.SignMode_SIGN_MODE_DIRECT,
		signingv1beta1.SignMode_SIGN_MODE_DIRECT_AUX,
		signingv1beta1.SignMode_SIGN_MODE_LEGACY_AMINO_JSON,
	}, clientCtx.TxConfig.SignModeHandler().SupportedModes())
}
