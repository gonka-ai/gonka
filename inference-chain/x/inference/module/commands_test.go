package inference

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/testutil/cli"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestRegisterBridgeKeyLinkGenerateOnly(t *testing.T) {
	enc := moduletestutil.MakeTestEncodingConfig(AppModuleBasic{})
	ctx := client.Context{}.WithCodec(enc.Codec).WithTxConfig(enc.TxConfig).
		WithInterfaceRegistry(enc.InterfaceRegistry).WithHomeDir(t.TempDir())
	gonka := secp256k1.GenPrivKey().PubKey()
	creator := sdk.AccAddress(gonka.Address()).String()
	gonkaPub := types.CanonicalSecp256k1PubKeyHex(gonka.Bytes())
	ethPub := types.CanonicalSecp256k1PubKeyHex(secp256k1.GenPrivKey().PubKey().Bytes())

	// This signature's Base64 encoding also starts with "0x".
	sig := append([]byte{0xd3, 0x10}, bytes.Repeat([]byte{0xab}, 63)...)
	rawHex := hex.EncodeToString(sig)
	file := filepath.Join(t.TempDir(), "signature.bin")
	require.NoError(t, os.WriteFile(file, sig, 0600))

	for name, input := range map[string]string{
		"wallet": "0x" + rawHex,
		"hex":    rawHex,
		"base64": base64.StdEncoding.EncodeToString(sig),
		"file":   file,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := cli.ExecTestCLICmd(ctx, GetTxCmd(), []string{
				"register-bridge-key-link", ethPub, gonkaPub, input, "1",
				"--from", creator, "--chain-id", "gonka-test", "--generate-only",
			})
			require.NoError(t, err)
			tx, err := enc.TxConfig.TxJSONDecoder()(out.Bytes())
			require.NoError(t, err)
			require.Len(t, tx.GetMsgs(), 1)
			require.Equal(t, types.NewMsgRegisterBridgeKeyLink(creator, ethPub, gonkaPub, sig, 1), tx.GetMsgs()[0])
		})
	}
}

func TestParseBridgeSignatureRejectsInvalidInput(t *testing.T) {
	for _, input := range []string{
		"0xzz",
		"0x" + hex.EncodeToString(make([]byte, 64)),
		hex.EncodeToString(make([]byte, 66)),
		base64.StdEncoding.EncodeToString(make([]byte, 99)),
	} {
		_, err := parseBridgeSignature(input)
		require.ErrorContains(t, err, "eth_signature must be 65 bytes")
	}
}
