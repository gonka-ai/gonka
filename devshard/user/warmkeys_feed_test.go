package user

import (
	"context"
	"errors"
	"testing"
	"time"

	"common/chainoracle/blocks"
	"common/chainoracle/blocks/lightproof"
	"devshard/bridge"
	mockoracle "devshard/chainoracle/blocks/observer"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

type bootstrapGrantLog struct {
	height int64
	closed bool
}

func (b *bootstrapGrantLog) FetchWarmKeyLog(ctx context.Context, cold string) ([]bridge.WarmKeyEntry, error) {
	entries, _, err := b.FetchWarmKeyLogWithHeight(ctx, cold)
	return entries, err
}
func (b *bootstrapGrantLog) FetchWarmKeyLogWithHeight(context.Context, string) ([]bridge.WarmKeyEntry, int64, error) {
	if b.closed {
		return nil, 0, errors.New("direct grant query disabled")
	}
	return nil, b.height, nil
}
func (b *bootstrapGrantLog) FetchWarmKeyEntry(context.Context, string, uint64) (bridge.WarmKeyEntry, bool, error) {
	return bridge.WarmKeyEntry{}, false, errors.New("direct grant entry query disabled")
}

func TestV7FirstWarmReceiptAndBindShareDiffWithOfflineGrantQueries(t *testing.T) {
	ctx := context.Background()
	owner, cold, warm := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	addr, err := blocks.AddressBytes(cold.CompressedPublicKeyBytes())
	require.NoError(t, err)
	oracle, err := mockoracle.NewMock(mockoracle.MockConfig{
		LightBlocks: true, ChainID: "first-warm-receipt", InitialHeight: 100,
		Validators: []mockoracle.MockValidator{{Signer: cold, Address: addr, Power: 10}},
		Start:      time.Now().Add(-10 * time.Second).UTC(), BlockInterval: time.Second,
	})
	require.NoError(t, err)
	anchor, err := oracle.AdvanceOne()
	require.NoError(t, err)
	fetch := &bootstrapGrantLog{height: anchor.Height}
	gatewayGrants, hostGrants := bridge.NewWarmKeyLogCopy(fetch, time.Hour), bridge.NewWarmKeyLogCopy(fetch, time.Hour)
	for _, grants := range []*bridge.WarmKeyLogCopy{gatewayGrants, hostGrants} {
		_, err = grants.WarmKeyLogAtHeight(cold.Address(), anchor.Height)
		require.NoError(t, err)
		grants.ApplyWarmKeyFeedPage(1, 0, []bridge.WarmKeyFeedEvent{{Height: anchor.Height}})
	}
	fetch.closed = true

	cfg := testutil.DefaultConfig(1)
	cfg.MainnetAnchorHeight, cfg.MainnetAnchorHash = anchor.Height, anchor.BlockHash
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{cold})
	const escrow = "first-warm-receipt"
	const balance = 1_000_000
	verifier := signing.NewSecp256k1Verifier()
	makeSM := func(grants *bridge.WarmKeyLogCopy) *state.StateMachine {
		sm, err := state.NewStateMachine(escrow, cfg, group, balance, owner.Address(), verifier,
			testutil.MustMemoryStore(t, escrow, owner.Address(), cfg, group, balance),
			state.WithVersion("v7"), state.WithMainnetHeights(oracle),
			state.WithWarmKeyHeightChecker(func(cold, warm string, id uint64, height int64, at time.Time) (bool, error) {
				return bridge.CheckWarmKeyAtHeight(grants, cold, warm, id, height, at)
			}))
		require.NoError(t, err)
		statetest.SeedStartFloor(t, sm, anchor, oracle, cold)
		return sm
	}
	gatewaySM, hostSM := makeSM(gatewayGrants), makeSM(hostGrants)
	gateway, err := NewSession(gatewaySM, owner, escrow, group, make([]HostClient, 1), verifier, WithWarmKeyGrantSource(gatewayGrants))
	require.NoError(t, err)
	defer gateway.Close()
	receiver, err := host.NewHost(hostSM, cold, stub.NewInferenceEngine(), escrow, group, nil, host.WithChainOracle(oracle))
	require.NoError(t, err)

	gateway.nonce = gatewaySM.LatestNonce()
	start := statetest.StartAt(anchor)
	initial, _, err := gateway.composeDiffLocked(ctx, []*types.DevshardTx{start})
	require.NoError(t, err)
	require.Empty(t, gatewaySM.WarmKeyHistory())
	_, err = receiver.HandleRequest(ctx, host.HostRequest{Diffs: []types.Diff{initial}, Nonce: initial.Nonce})
	require.NoError(t, err)

	atH, err := oracle.AdvanceOne()
	require.NoError(t, err)
	entry := bridge.WarmKeyEntry{
		Granter: cold.Address(), Grantee: warm.Address(), ID: 1, GrantedAtHeight: atH.Height,
		ExpiresAtUnix: atH.Time.Add(time.Second).UnixNano(), // inclusive at the receiver tip, even though wall time has passed it
	}
	for _, grants := range []*bridge.WarmKeyLogCopy{gatewayGrants, hostGrants} {
		grants.ApplyWarmKeyFeedPage(1, 0, []bridge.WarmKeyFeedEvent{{Height: atH.Height, Entry: &entry}, {Height: atH.Height}})
	}

	// This is the key's first signature. The initial diff predates the grant.
	msg := start.GetStartInference()
	stamp := testutil.ReceiptStamp{Height: uint64(anchor.Height), Hash: anchor.BlockHash, TimeMs: anchor.Time.UnixMilli()}
	receipt := testutil.SignExecutorReceipt(t, warm, escrow, msg.InferenceId, msg.PromptHash, msg.Model, msg.InputLength, msg.MaxTokens, stamp)
	confirm := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: msg.InferenceId, ExecutorSig: receipt, ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
	}}}
	gateway.addPendingFromHostLocked(0, nil, confirm)
	gateway.SetWarmKeyGrantSource(unavailableGrants{gatewayGrants})
	_, _, firstErr := gateway.composeDiffLocked(ctx, nil)
	require.ErrorIs(t, firstErr, types.ErrHeaderPending)
	require.ErrorIs(t, firstErr, bridge.ErrWarmKeyViewBehind)
	require.Equal(t, initial.Nonce, gatewaySM.LatestNonce())
	require.Equal(t, initial.Nonce, gateway.Nonce())
	require.Empty(t, gatewaySM.WarmKeyHistory())
	gateway.SetWarmKeyGrantSource(gatewayGrants)
	diff, _, err := gateway.composeDiffLocked(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, initial.Nonce+1, diff.Nonce)
	require.Len(t, diff.Txs, 3)
	require.Equal(t, atH.Height, diff.Txs[0].GetMainnetHeight().Height)
	require.Equal(t, warm.Address(), diff.Txs[1].GetWarmKeyBind().Address)
	require.Equal(t, receipt, diff.Txs[2].GetConfirmStart().ExecutorSig)

	atNext, err := oracle.AdvanceOne()
	require.NoError(t, err)
	require.Equal(t, atH.Height+1, atNext.Height)
	hostGrants.ApplyWarmKeyFeedPage(1, 0, []bridge.WarmKeyFeedEvent{{Height: atNext.Height}})
	resp, err := receiver.HandleRequest(ctx, host.HostRequest{Diffs: []types.Diff{diff}, Nonce: diff.Nonce})
	require.NoError(t, err)
	require.NotEmpty(t, resp.StateSig)
	require.Equal(t, diff.PostStateRoot, resp.StateHash)
	require.Equal(t, gatewaySM.MainnetCheckpoint(), hostSM.MainnetCheckpoint())
	record, ok := hostSM.Inference(msg.InferenceId)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, record.Status)
}

type unavailableGrants struct{ *bridge.WarmKeyLogCopy }

func (unavailableGrants) WarmKeyLogAtHeight(string, int64) (map[uint64]bridge.WarmKeyEntry, error) {
	return nil, bridge.ErrWarmKeyViewBehind
}

type isolatedGrantLog struct {
	*bridge.WarmKeyLogCopy
	offline      string
	pointOffline bool
}

func (l *isolatedGrantLog) WarmKeyLogAtHeight(cold string, h int64) (map[uint64]bridge.WarmKeyEntry, error) {
	if cold == l.offline {
		return nil, bridge.ErrWarmKeyViewBehind
	}
	return l.WarmKeyLogCopy.WarmKeyLogAtHeight(cold, h)
}

func (l *isolatedGrantLog) WarmKeyEntryAtHeight(cold string, id uint64, h int64) (bridge.WarmKeyEntry, bool, error) {
	if l.pointOffline && cold == l.offline {
		return bridge.WarmKeyEntry{}, false, bridge.ErrWarmKeyViewBehind
	}
	return l.WarmKeyLogCopy.WarmKeyEntryAtHeight(cold, id, h)
}

func TestV7UnavailableParticipantDoesNotBlockOtherSlotsOrFinalization(t *testing.T) {
	ctx := t.Context()
	const escrow = "isolated-log"
	owner, warm := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	keys := makeKeys(t, 2)
	group := testutil.MakeGroup(keys)
	cold := keys[1]
	addr, err := blocks.AddressBytes(cold.CompressedPublicKeyBytes())
	require.NoError(t, err)
	oracle, err := mockoracle.NewMock(mockoracle.MockConfig{
		LightBlocks: true, ChainID: escrow, InitialHeight: 100,
		Validators: []mockoracle.MockValidator{{Signer: cold, Address: addr, Power: 10}},
		Start:      time.Now().Add(-10 * time.Second).UTC(), BlockInterval: time.Second,
	})
	require.NoError(t, err)
	h, err := oracle.AdvanceOne()
	require.NoError(t, err)
	cfg := testutil.DefaultConfig(len(keys))
	cfg.MainnetAnchorHeight, cfg.MainnetAnchorHash = h.Height, h.BlockHash
	verifier := signing.NewSecp256k1Verifier()
	sm := statetest.MustStateMachine(t, escrow, cfg, group, 1_000_000, owner.Address(), verifier, state.WithVersion("v7"), state.WithMainnetHeights(oracle),
		state.WithWarmKeyResolver(func(w, c string) (bool, error) { return w == warm.Address() && c == cold.Address(), nil }))
	// Establish the start floor with both slots acknowledging the heartbeat.
	proof, cp, err := lightproof.Build(ctx, sm.MainnetCheckpoint(), h.Height, oracle)
	require.NoError(t, err)
	height := func(blocks [][]byte) *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_MainnetHeight{MainnetHeight: &types.MsgMainnetHeight{Height: h.Height, TimeUnixNano: cp.Time.UnixNano(), LightBlocks: blocks}}}
	}
	_, err = sm.ApplyLocal(1, []*types.DevshardTx{height(proof), {Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{SlotsNum: 2, Reason: string(heightsync.ReasonQuietSession)}}}})
	require.NoError(t, err)
	acks := []*types.DevshardTx{height(nil)}
	for i, key := range keys {
		ack := &types.MsgHeightAck{SlotId: uint32(i), RefNonce: 1, ObservedHeight: uint64(h.Height), ObservedBlockHash: h.BlockHash, ObservedTimeMs: h.Time.UnixMilli(), SyncState: types.SyncState_SYNCED, PeerSeen: []byte{3}}
		require.NoError(t, heightsync.SignAck(key, ack))
		acks = append(acks, &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}})
	}
	_, err = sm.ApplyLocal(2, acks)
	require.NoError(t, err)
	fetch := &bootstrapGrantLog{height: h.Height}
	log := &isolatedGrantLog{WarmKeyLogCopy: bridge.NewWarmKeyLogCopy(fetch, time.Hour)}
	s, err := NewSession(sm, owner, escrow, group, make([]HostClient, 2), verifier, WithWarmKeyGrantSource(log))
	require.NoError(t, err)
	defer s.Close()
	s.nonce = sm.LatestNonce()
	start := statetest.StartAt(h)
	_, _, err = s.composeDiffLocked(ctx, []*types.DevshardTx{start})
	require.NoError(t, err)
	next, err := oracle.AdvanceOne()
	require.NoError(t, err)
	log.offline = cold.Address()
	grant := bridge.WarmKeyEntry{Granter: cold.Address(), Grantee: warm.Address(), ID: 1, GrantedAtHeight: next.Height}
	log.ApplyWarmKeyFeedPage(1, h.Height, []bridge.WarmKeyFeedEvent{{Height: next.Height, Entry: &grant}, {Height: next.Height}})
	msg := start.GetStartInference()
	stamp := testutil.ReceiptStamp{Height: uint64(h.Height), Hash: h.BlockHash, TimeMs: h.Time.UnixMilli()}
	sig := testutil.SignExecutorReceipt(t, warm, escrow, msg.InferenceId, msg.PromptHash, msg.Model, msg.InputLength, msg.MaxTokens, stamp)
	confirm := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: msg.InferenceId, ExecutorSig: sig, ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
	}}}
	s.addPendingFromHostLocked(1, nil, confirm)
	finish := &types.MsgFinishInference{
		InferenceId: msg.InferenceId, ExecutorSlot: 1, EscrowId: escrow,
		ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40,
		ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
	}
	finish.ProposerSig = testutil.SignProposerTx(t, warm, finish)
	s.addPendingFromHostLocked(1, nil, &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}})
	// The valid timeout must wait behind the evidence that needs the new binding.
	reason := types.TimeoutReason_TIMEOUT_REASON_REFUSED
	var votes []*types.TimeoutVote
	for slot, key := range keys {
		vote := testutil.SignTimeoutVote(t, key, escrow, msg.InferenceId, reason, true)
		vote.VoterSlot = uint32(slot)
		votes = append(votes, vote)
	}
	s.addPendingTx(timeoutInferenceTx(msg.InferenceId, reason, votes))
	submit := func(id uint64, signer signing.Signer) {
		t.Helper()
		receipt := testutil.SignExecutorReceipt(t, signer, escrow, id, msg.PromptHash, msg.Model, msg.InputLength, msg.MaxTokens, stamp)
		s.addPendingFromHostLocked(int(id%2), nil, &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: id, ExecutorSig: receipt, ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
		}}})
		result := &types.MsgFinishInference{
			InferenceId: id, ExecutorSlot: uint32(id % 2), EscrowId: escrow,
			ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens: 80, OutputTokens: 40, ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
		}
		result.ProposerSig = testutil.SignProposerTx(t, signer, result)
		s.addPendingFromHostLocked(int(id%2), nil, &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: result}})
	}
	// Both slots keep taking turns, including the cold signer of the offline participant.
	for id := uint64(4); id <= 9; id++ {
		request := statetest.StartAt(h)
		request.GetStartInference().InferenceId = id
		diff, slot, err := s.composeDiffLocked(ctx, []*types.DevshardTx{request})
		require.NoError(t, err)
		require.Equal(t, id, diff.Nonce)
		require.Equal(t, int(id%2), slot)
		require.NotNil(t, diff.Txs[len(diff.Txs)-1].GetStartInference())
		require.Len(t, s.pendingTxs, 3)
		record, ok := sm.Inference(msg.InferenceId)
		require.True(t, ok)
		require.Equal(t, types.StatusPending, record.Status)
		if id > 4 {
			record, ok = sm.Inference(id - 1)
			require.True(t, ok)
			require.Equal(t, types.StatusFinished, record.Status)
		}
		if id < 9 {
			submit(id, keys[slot])
		}
	}
	empty, _, err := s.composeDiffLockedInclude(ctx, nil, nil, host.HostRequest{}, true)
	require.NoError(t, err)
	require.Zero(t, empty.Nonce)
	require.Len(t, s.pendingTxs, 3)
	require.Equal(t, uint64(9), sm.LatestNonce())
	log.offline = ""
	recovered, _, err := s.composeDiffLocked(ctx, nil)
	require.NoError(t, err)
	require.Len(t, recovered.Txs, 4)
	require.Equal(t, warm.Address(), recovered.Txs[1].GetWarmKeyBind().Address)
	require.Equal(t, sig, recovered.Txs[2].GetConfirmStart().ExecutorSig)
	require.Equal(t, finish.ProposerSig, recovered.Txs[3].GetFinishInference().ProposerSig)
	require.Empty(t, s.pendingTxs)
	before, after := host.HostRequest{Nonce: 9}, host.HostRequest{Nonce: recovered.Nonce}
	s.setFrameSigners(&before, 1)
	s.setFrameSigners(&after, 1)
	require.False(t, before.FrameSignerAllowed(warm.Address()))
	require.True(t, after.FrameSignerAllowedAny(ctx, []string{warm.Address()}))
	log.offline = cold.Address()
	submit(9, warm)
	bound, _, err := s.composeDiffLocked(ctx, nil)
	require.NoError(t, err)
	require.Len(t, bound.Txs, 3)
	require.NotNil(t, bound.Txs[2].GetFinishInference())
	log.pointOffline = true
	_, _, err = s.composeDiffLocked(ctx, []*types.DevshardTx{finalizeRoundTx()})
	require.ErrorIs(t, err, types.ErrHeaderPending)
	require.Equal(t, bound.Nonce, sm.LatestNonce())
	log.pointOffline = false
	final, _, err := s.composeDiffLocked(ctx, []*types.DevshardTx{finalizeRoundTx()})
	require.NoError(t, err)
	require.NotNil(t, final.Txs[len(final.Txs)-1].GetFinalizeRound())
	require.Equal(t, types.PhaseFinalizing, sm.Phase())
}
