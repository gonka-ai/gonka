package testutil

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"common/chainoracle/blocks"
	"common/chainoracle/blocks/lightproof"
	mockoracle "devshard/chainoracle/blocks/observer"
	"devshard/types"
	"github.com/stretchr/testify/require"
)

// Replicas and restored sessions must see the same signed anchor. This chain
// stays at its first block. Tests that advance a chain use a private oracle.
var fixtureChain struct {
	sync.Once
	oracle *mockoracle.Mock
	anchor *blocks.Header
}

type PinnedChain struct{ *mockoracle.Mock }

// The fixture's synthetic stamp clock and its signed blocks are independent.
func (c PinnedChain) CanonicalHeaderForProof(ctx context.Context, height int64) (*blocks.Header, error) {
	return c.At(ctx, height)
}

func PinMainnet(t testing.TB, cfg *types.SessionConfig) PinnedChain {
	t.Helper()
	fixtureChain.Do(func() {
		validator := MustGenerateKey(t)
		addr, err := blocks.AddressBytes(validator.CompressedPublicKeyBytes())
		require.NoError(t, err)
		// The fixed v7 checkpoint must cover every synthetic floor, including
		// the jump to height 1,000,000 in the stamp-time tests.
		fixtureChain.oracle, err = mockoracle.NewMock(mockoracle.MockConfig{LightBlocks: true, ChainID: "fixture", InitialHeight: 1_000_000, Validators: []mockoracle.MockValidator{{Signer: validator, Address: addr, Power: 10}}, Start: time.Now().Add(-3 * time.Second), BlockInterval: time.Second})
		require.NoError(t, err)
		fixtureChain.anchor, err = fixtureChain.oracle.AdvanceOne()
		require.NoError(t, err)
	})
	cfg.MainnetAnchorHeight, cfg.MainnetAnchorHash = fixtureChain.anchor.Height, bytes.Clone(fixtureChain.anchor.BlockHash)
	return PinnedChain{fixtureChain.oracle}
}

// WithHeight prepends the bootstrap proof once, then repeats the verified height.
func WithHeight(t testing.TB, version string, nonce uint64, txs []*types.DevshardTx) []*types.DevshardTx {
	t.Helper()
	if !types.RequiresMainnetHeightProof(version) {
		return txs
	}
	var cfg types.SessionConfig
	oracle := PinMainnet(t, &cfg)
	msg := &types.MsgMainnetHeight{Height: cfg.MainnetAnchorHeight, TimeUnixNano: fixtureChain.anchor.Time.UnixNano()}
	if nonce == 1 {
		proof, _, err := lightproof.Build(t.Context(), lightproof.Checkpoint{Height: cfg.MainnetAnchorHeight, Hash: cfg.MainnetAnchorHash}, cfg.MainnetAnchorHeight, oracle)
		require.NoError(t, err)
		msg.LightBlocks = proof
	}
	return append([]*types.DevshardTx{{Tx: &types.DevshardTx_MainnetHeight{MainnetHeight: msg}}}, txs...)
}
