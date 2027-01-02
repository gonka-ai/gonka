package tx

import (
	chaintx "common/chain/tx"

	"github.com/cosmos/cosmos-sdk/crypto/keyring"
	"google.golang.org/grpc"
)

type Manager = chaintx.Manager

func New(conn grpc.ClientConnInterface, kr keyring.Keyring, address, signerKeyName, chainID string) (*Manager, error) {
	return chaintx.NewWithKeyring(conn, kr, address, signerKeyName, chainID, chaintx.Config{})
}
