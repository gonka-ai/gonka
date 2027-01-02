package heightsync_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/types"
)

func TestFilterHostRaises_MismatchedEnvelopeOmitsRaise(t *testing.T) {
	hash := []byte{0xaa}
	own := map[uint32]struct{}{0: {}}
	ack := ackTxAt(1, 0, 180, hash)

	kept, n := heightsync.FilterHostRaises(100, 90, true, own, []*types.DevshardTx{ack})
	require.Equal(t, 1, n)
	require.Empty(t, kept)

	kept, n = heightsync.FilterHostRaises(100, 180, true, own, []*types.DevshardTx{ack})
	require.Zero(t, n)
	require.Len(t, kept, 1)

	carry := ackTxAt(1, 0, 100, hash)
	kept, n = heightsync.FilterHostRaises(100, 90, true, own, []*types.DevshardTx{carry})
	require.Zero(t, n)
	require.Len(t, kept, 1)

	kept, n = heightsync.FilterHostRaises(100, 0, false, own, []*types.DevshardTx{ack})
	require.Zero(t, n)
	require.Len(t, kept, 1)

	other := ackTxAt(1, 1, 180, hash)
	kept, n = heightsync.FilterHostRaises(100, 90, true, own, []*types.DevshardTx{other})
	require.Zero(t, n)
	require.Len(t, kept, 1)
}

func TestFilterHostRaises_SequencerStampsPass(t *testing.T) {
	hash := []byte{0xaa}
	hb := hbTx(180, 3, hash, nil)
	kept, n := heightsync.FilterHostRaises(100, 90, true, map[uint32]struct{}{0: {}}, []*types.DevshardTx{hb})
	require.Zero(t, n)
	require.Len(t, kept, 1)
}

func TestFilterHostRaises_FinishRaiseMustMatchEnvelope(t *testing.T) {
	hash := []byte{0xaa}
	finish := finishTxAt(7, 180, hash)
	kept, n := heightsync.FilterHostRaises(100, 90, true, nil, []*types.DevshardTx{finish})
	require.Equal(t, 1, n)
	require.Empty(t, kept)
	require.Equal(t, uint64(180), finish.GetFinishInference().ObservedHeight)

	match := finishTxAt(7, 180, hash)
	kept, n = heightsync.FilterHostRaises(100, 180, true, nil, []*types.DevshardTx{match})
	require.Zero(t, n)
	require.Equal(t, uint64(180), kept[0].GetFinishInference().ObservedHeight)
	require.Equal(t, hash, kept[0].GetFinishInference().ObservedBlockHash)

	carry := finishTxAt(7, 100, hash)
	kept, n = heightsync.FilterHostRaises(100, 90, true, nil, []*types.DevshardTx{carry})
	require.Zero(t, n)
	require.Equal(t, uint64(100), kept[0].GetFinishInference().ObservedHeight)
}
