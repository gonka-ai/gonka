package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func siblingSM(t *testing.T) (sm *StateMachine, cold, warm *signing.Secp256k1Signer, calls *int) {
	t.Helper()
	cold = testutil.MustGenerateKey(t)
	other := testutil.MustGenerateKey(t)
	warm = testutil.MustGenerateKey(t)
	user := testutil.MustGenerateKey(t)

	group := testutil.MakeMultiSlotGroup([]*signing.Secp256k1Signer{cold, other}, []int{2, 1})
	require.Len(t, group, 3)
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	calls = new(int)
	resolver := func(warmAddr, coldAddr string) (bool, error) {
		*calls++
		return warmAddr == warm.Address() && coldAddr == cold.Address(), nil
	}
	sm, err := NewStateMachine("escrow-1", config, group, 100000, user.Address(), verifier,
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100000),
		WithWarmKeyResolver(resolver))
	require.NoError(t, err)
	return sm, cold, warm, calls
}

func TestApplyConfirmStart_SiblingWarmKeyNeedsNoBridgeCall(t *testing.T) {
	sm, _, warm, calls := siblingSM(t)
	sm.InjectWarmKeys(map[uint32]string{0: warm.Address()})

	_, err := sm.ApplyLocal(1, []*types.DevshardTx{testutil.StartTx(1)})
	require.NoError(t, err)
	rec, ok := sm.Inference(1)
	require.True(t, ok)
	require.Equal(t, uint32(1), rec.ExecutorSlot)

	execSig := testutil.SignExecutorReceipt(t, warm, "escrow-1", 1, testutil.TestPromptHash[:],
		"llama", 100, testutil.TestMaxTokens)
	_, err = sm.ApplyLocal(2, []*types.DevshardTx{{
		Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: 1, ExecutorSig: execSig,
		}},
	}})
	require.NoError(t, err)
	rec, ok = sm.Inference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, rec.Status)

	require.Zero(t, *calls, "sibling binding is already in state; apply must not hit the bridge")
	require.NotContains(t, sm.WarmKeys(), uint32(1), "sibling acceptance must not write a new binding")
}

func TestApplyConfirmStart_BoundSlotRejectsSiblingWarmKey(t *testing.T) {
	sm, _, warm, calls := siblingSM(t)
	stranger := testutil.MustGenerateKey(t)
	sm.InjectWarmKeys(map[uint32]string{0: warm.Address(), 1: stranger.Address()})

	_, err := sm.ApplyLocal(1, []*types.DevshardTx{testutil.StartTx(1)})
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warm, "escrow-1", 1, testutil.TestPromptHash[:],
		"llama", 100, testutil.TestMaxTokens)
	_, err = sm.ApplyLocal(2, []*types.DevshardTx{{
		Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: 1, ExecutorSig: execSig,
		}},
	}})
	require.ErrorIs(t, err, types.ErrInvalidExecutorSig)
	require.Zero(t, *calls, "a bound slot is decided from state alone")
	require.Equal(t, stranger.Address(), sm.WarmKeys()[1], "binding must not be replaced")
}

func TestApplyConfirmStart_ColdKeyActsForBoundSlot(t *testing.T) {
	sm, cold, _, calls := siblingSM(t)
	stranger := testutil.MustGenerateKey(t)
	sm.InjectWarmKeys(map[uint32]string{1: stranger.Address()})

	_, err := sm.ApplyLocal(1, []*types.DevshardTx{testutil.StartTx(1)})
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, cold, "escrow-1", 1, testutil.TestPromptHash[:],
		"llama", 100, testutil.TestMaxTokens)
	_, err = sm.ApplyLocal(2, []*types.DevshardTx{{
		Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: 1, ExecutorSig: execSig,
		}},
	}})
	require.NoError(t, err)
	require.Zero(t, *calls)
}

func TestApplyHeightAck_SiblingWarmKeyNeedsNoBridgeCall(t *testing.T) {
	sm, _, warm, calls := siblingSM(t)
	sm.InjectWarmKeys(map[uint32]string{0: warm.Address()})
	hash := []byte{0xaa}

	_, _, err := sm.ApplyLocalBestEffort(1, []*types.DevshardTx{{
		Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
			ObservedHeight: 50, ObservedBlockHash: hash, SlotsNum: 3,
		}},
	}})
	require.NoError(t, err)

	ack := &types.MsgHeightAck{
		RefNonce: 1, SlotId: 1, ObservedHeight: 50, ObservedBlockHash: hash,
		SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(warm, ack))
	_, applied, err := sm.ApplyLocalBestEffort(2, []*types.DevshardTx{
		{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}},
	})
	require.NoError(t, err)
	require.Len(t, applied, 1)
	require.Zero(t, *calls, "sibling binding is already in state; apply must not hit the bridge")
	require.NotContains(t, sm.WarmKeys(), uint32(1), "sibling acceptance must not write a new binding")
}

func TestHostSignerAllowedAddr_AtMostOneBridgeCall(t *testing.T) {
	sm, cold, warm, calls := siblingSM(t)

	require.True(t, sm.HostSignerAllowedAddr(cold.Address(), cold.Address()))
	require.Zero(t, *calls, "cold key needs no bridge call")

	require.True(t, sm.HostSignerAllowedAddr(cold.Address(), warm.Address()))
	require.Equal(t, 1, *calls)

	*calls = 0
	sm.InjectWarmKeys(map[uint32]string{0: warm.Address()})
	require.True(t, sm.HostSignerAllowedAddr(cold.Address(), warm.Address()))
	require.Zero(t, *calls, "cached binding must short-circuit the bridge")

	*calls = 0
	stranger := testutil.MustGenerateKey(t)
	require.False(t, sm.HostSignerAllowedAddr(cold.Address(), stranger.Address()))
	require.Equal(t, 1, *calls)
	require.False(t, sm.HostSignerAllowedAddr("", stranger.Address()))
}

func TestHostSignerAllowed_BoundSlotRejectsSecondGrantedKey(t *testing.T) {
	cold := testutil.MustGenerateKey(t)
	other := testutil.MustGenerateKey(t)
	warm1 := testutil.MustGenerateKey(t)
	warm2 := testutil.MustGenerateKey(t)
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup([]*signing.Secp256k1Signer{cold, other}, []int{2, 1})
	config := testutil.DefaultConfig(len(group))
	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return coldAddr == cold.Address() && (warmAddr == warm1.Address() || warmAddr == warm2.Address()), nil
	}
	sm, err := NewStateMachine("escrow-1", config, group, 100000, user.Address(), signing.NewSecp256k1Verifier(),
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100000),
		WithWarmKeyResolver(resolver))
	require.NoError(t, err)

	require.True(t, sm.HostSignerAllowed(0, warm2.Address()), "unbound slot: any granted key")

	sm.InjectWarmKeys(map[uint32]string{0: warm1.Address()})
	require.True(t, sm.HostSignerAllowed(0, warm1.Address()))
	require.True(t, sm.HostSignerAllowed(0, cold.Address()))
	require.False(t, sm.HostSignerAllowed(0, warm2.Address()), "bound slot: apply would reject warm2")

	sm.mu.Lock()
	applyAllows := sm.hostSignerAllowedLocked(0, warm2.Address())
	sm.mu.Unlock()
	require.False(t, applyAllows)
}
