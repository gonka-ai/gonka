package user

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
)

const boundsProposer = 5

type boundsProposingClient struct {
	*InProcessClient
	extra atomic.Pointer[[]*types.DevshardTx]
}

func (c *boundsProposingClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	resp, err := c.InProcessClient.Send(ctx, req, stream, receiptHandler)
	if err != nil || resp == nil {
		return resp, err
	}
	if txs := c.extra.Swap(nil); txs != nil {
		resp.Mempool = append(resp.Mempool, *txs...)
	}
	return resp, nil
}

type boundsRecordingClient struct {
	*InProcessClient
	mu       sync.Mutex
	requests [][]types.Diff
}

func (c *boundsRecordingClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	c.mu.Lock()
	c.requests = append(c.requests, append([]types.Diff(nil), req.Diffs...))
	c.mu.Unlock()
	return c.InProcessClient.Send(ctx, req, stream, receiptHandler)
}

type boundsFixture struct {
	session  *Session
	hosts    []*signing.Secp256k1Signer
	proposer *boundsProposingClient
	recorded []*boundsRecordingClient
	diffsMu  sync.Mutex
	diffs    []types.Diff
}

func (f *boundsFixture) sealedDiffs() []types.Diff {
	f.diffsMu.Lock()
	defer f.diffsMu.Unlock()
	return append([]types.Diff(nil), f.diffs...)
}

func newBoundsFixture(t *testing.T, feePerNonce uint64) *boundsFixture {
	t.Helper()
	const numHosts = 16
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	config.FeePerNonce = feePerNonce
	// Hosts stamp confirms from their oracle tip; the first confirm seeds F.
	// Stamped confirms are the carried-clock path, so the flag must be on.
	config.HeightsyncTimeoutClock = true
	verifier := signing.NewSecp256k1Verifier()

	f := &boundsFixture{hosts: hosts}
	oracles, _ := sessionOracles(numHosts, 100)
	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := statetest.MustStateMachine(t, "escrow-1", config, group, 10_000_000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10), host.WithChainOracle(oracles[i]))
		require.NoError(t, err)
		if i == boundsProposer {
			f.proposer = &boundsProposingClient{InProcessClient: &InProcessClient{Host: h}}
			clients[i] = f.proposer
			continue
		}
		rc := &boundsRecordingClient{InProcessClient: &InProcessClient{Host: h}}
		f.recorded = append(f.recorded, rc)
		clients[i] = rc
	}
	userSM := statetest.MustStateMachine(t, "escrow-1", config, group, 10_000_000, user.Address(), verifier)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier)
	require.NoError(t, err)
	f.session = session
	session.SetDiffObserver(func(d types.Diff) {
		f.diffsMu.Lock()
		f.diffs = append(f.diffs, d)
		f.diffsMu.Unlock()
	})
	return f
}

func boundsParams() InferenceParams {
	return InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
}

func (f *boundsFixture) send(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		_, err := f.session.SendInference(context.Background(), boundsParams())
		require.NoError(t, err)
	}
}

func (f *boundsFixture) finishedByOther(t *testing.T) uint64 {
	t.Helper()
	for id := uint64(1); id <= f.session.Nonce(); id++ {
		rec, ok := f.session.StateMachine().GetInference(id)
		if ok && rec.Status == types.StatusFinished && rec.ExecutorSlot != boundsProposer {
			return id
		}
	}
	t.Fatal("no finished inference served by another slot")
	return 0
}

func (f *boundsFixture) finalize(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, f.session.Finalize(ctx))
}

func unknownPad(n int) []byte {
	pad := protowire.AppendTag(nil, 1000, protowire.BytesType)
	return protowire.AppendBytes(pad, make([]byte, n))
}

func (f *boundsFixture) proposeAndWatch(t *testing.T, tx *types.DevshardTx, match func(*types.DevshardTx) bool) (sealed []*types.DevshardTx, everyDiffFits bool) {
	t.Helper()
	f.proposer.extra.Store(&[]*types.DevshardTx{tx})
	f.send(t, 48)
	require.Nil(t, f.proposer.extra.Load(), "the proposer returned its tx")
	everyDiffFits = true
	for _, diff := range f.sealedDiffs() {
		everyDiffFits = everyDiffFits && !transport.DiffsExceedWireBytes([]types.Diff{diff}, catchUpChunkWireBytes)
		for _, dtx := range diff.Txs {
			if match(dtx) {
				sealed = append(sealed, dtx)
			}
		}
	}
	return sealed, everyDiffFits
}

func proposerValidation(target uint64) func(*types.DevshardTx) bool {
	return func(tx *types.DevshardTx) bool {
		v := tx.GetValidation()
		return v != nil && v.InferenceId == target && v.ValidatorSlot == boundsProposer
	}
}

func TestCanonicalHostTx_StripsUnknownFieldsAtEveryLevel(t *testing.T) {
	msg := &types.MsgValidation{InferenceId: 7, ValidatorSlot: 2, Valid: true, EscrowId: "escrow-1"}
	msg.ProtoReflect().SetUnknown(unknownPad(64))
	tx := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
	tx.ProtoReflect().SetUnknown(unknownPad(32))
	before := proto.Size(tx)

	clean := canonicalHostTx(tx)

	require.NotSame(t, tx, clean)
	require.Empty(t, clean.ProtoReflect().GetUnknown())
	require.Empty(t, clean.GetValidation().ProtoReflect().GetUnknown())
	require.True(t, proto.Equal(&types.MsgValidation{InferenceId: 7, ValidatorSlot: 2, Valid: true, EscrowId: "escrow-1"}, clean.GetValidation()))
	require.Equal(t, before, proto.Size(tx), "the received tx is left as it was")

	plain := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{InferenceId: 7}}}
	require.Same(t, plain, canonicalHostTx(plain))
	require.Nil(t, canonicalHostTx(nil))
}

func TestCanonicalHostTx_StripsUnknownFieldsInRepeatedMessages(t *testing.T) {
	vote := &types.TimeoutVote{VoterSlot: 1, Accept: true}
	vote.ProtoReflect().SetUnknown(unknownPad(16))
	tx := &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
		InferenceId: 3, Votes: []*types.TimeoutVote{vote},
	}}}

	clean := canonicalHostTx(tx)

	require.Empty(t, clean.GetTimeoutInference().GetVotes()[0].ProtoReflect().GetUnknown())
	require.NotEmpty(t, vote.ProtoReflect().GetUnknown())
}

func TestHostMayProposeTx_RefusesRevealSeed(t *testing.T) {
	require.False(t, hostMayProposeTx(&types.DevshardTx{Tx: &types.DevshardTx_RevealSeed{
		RevealSeed: &types.MsgRevealSeed{SlotId: 2, EscrowId: "escrow-1"},
	}}))
	require.True(t, hostMayProposeTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{
		Validation: &types.MsgValidation{InferenceId: 1},
	}}))
}

func TestHostProposedTx_SignedOversizedUnknownFieldIsNotSealed(t *testing.T) {
	f := newBoundsFixture(t, 0)
	f.send(t, 32)
	target := f.finishedByOther(t)
	msg := &types.MsgValidation{InferenceId: target, ValidatorSlot: boundsProposer, Valid: true, EscrowId: "escrow-1"}
	msg.ProtoReflect().SetUnknown(unknownPad(8 << 20))
	msg.ProposerSig = testutil.SignProposerTx(t, f.hosts[boundsProposer], msg)

	sealed, fits := f.proposeAndWatch(t, &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}, proposerValidation(target))

	require.Empty(t, sealed)
	require.True(t, fits, "every sealed diff fits one catch-up chunk")
	f.finalize(t)
}

func TestHostProposedTx_UnknownFieldAddedAfterSigningIsStrippedBeforeSealing(t *testing.T) {
	f := newBoundsFixture(t, 0)
	f.send(t, 32)
	target := f.finishedByOther(t)
	msg := &types.MsgValidation{InferenceId: target, ValidatorSlot: boundsProposer, Valid: true, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(t, f.hosts[boundsProposer], msg)
	padded := proto.Clone(msg).(*types.MsgValidation)
	padded.ProtoReflect().SetUnknown(unknownPad(1 << 10))

	sealed, _ := f.proposeAndWatch(t, &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: padded}}, proposerValidation(target))

	require.Len(t, sealed, 1)
	require.Empty(t, sealed[0].GetValidation().ProtoReflect().GetUnknown())
	require.True(t, proto.Equal(msg, sealed[0].GetValidation()))
	f.finalize(t)
}

func TestHostProposedTx_SignatureOverUnknownFieldFailsAfterStripping(t *testing.T) {
	f := newBoundsFixture(t, 0)
	f.send(t, 32)
	target := f.finishedByOther(t)
	msg := &types.MsgValidation{InferenceId: target, ValidatorSlot: boundsProposer, Valid: true, EscrowId: "escrow-1"}
	msg.ProtoReflect().SetUnknown(unknownPad(256))
	msg.ProposerSig = testutil.SignProposerTx(t, f.hosts[boundsProposer], msg)
	require.LessOrEqual(t, proto.Size(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}), maxHostTxBytes)

	sealed, _ := f.proposeAndWatch(t, &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}, proposerValidation(target))

	require.Empty(t, sealed)
	f.finalize(t)
}

func TestHostProposedTx_OversizedKnownFieldIsNotSealed(t *testing.T) {
	f := newBoundsFixture(t, 0)
	f.send(t, 32)
	rs := &types.MsgRevealSeed{SlotId: boundsProposer, EscrowId: "escrow-1", Signature: bytes.Repeat([]byte{1}, 8<<20)}
	isRevealSeed := func(tx *types.DevshardTx) bool { return tx.GetRevealSeed() != nil }

	sealed, fits := f.proposeAndWatch(t, &types.DevshardTx{Tx: &types.DevshardTx_RevealSeed{RevealSeed: rs}}, isRevealSeed)

	require.Empty(t, sealed)
	require.True(t, fits, "every sealed diff fits one catch-up chunk")
	f.finalize(t)
}

func TestAddPendingFromHost_DropsTxOverSizeCap(t *testing.T) {
	f := newBoundsFixture(t, 0)
	f.send(t, 32)
	target := f.finishedByOther(t)
	msg := &types.MsgValidation{InferenceId: target, ValidatorSlot: boundsProposer, Valid: true, EscrowId: "escrow-1", ProposerSig: bytes.Repeat([]byte{1}, maxHostTxBytes)}
	tx := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
	require.Greater(t, proto.Size(tx), maxHostTxBytes)

	s := f.session
	s.mu.Lock()
	before := len(s.pendingTxs)
	s.addPendingFromHostLocked(boundsProposer, nil, tx)
	after := len(s.pendingTxs)
	queued := s.txKeyQueuedOrApplied(devshardTxKey(tx))
	s.mu.Unlock()

	require.Equal(t, before, after)
	require.False(t, queued, "a dropped oversized copy must not hold the dedup key")
}

func TestBoundPendingToDiffBudget_ChargesEveryCandidateInPriorityOrder(t *testing.T) {
	s, _, _ := setupSession(t, 3, 1000000, 100)
	ack := func(slot uint32, signatureBytes int) *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: &types.MsgHeightAck{
			RefNonce: 1, SlotId: slot, HostSig: make([]byte, signatureBytes),
		}}}
	}
	first, second, third := ack(0, 10), ack(1, 100), ack(2, 1)
	extra := errorMissTx(1, nil)
	budget := proto.Size(extra) + proto.Size(first) + proto.Size(third)

	kept, held, err := s.boundPendingToDiffBudgetLocked([]*types.DevshardTx{first, second, third}, []*types.DevshardTx{extra}, nil, budget)
	require.NoError(t, err)
	require.Equal(t, []*types.DevshardTx{first}, kept)
	require.Equal(t, []*types.DevshardTx{second, third}, held)

	kept, held, err = s.boundPendingToDiffBudgetLocked([]*types.DevshardTx{first, third}, []*types.DevshardTx{extra}, nil, budget)
	require.NoError(t, err)
	require.Equal(t, []*types.DevshardTx{first, third}, kept)
	require.Empty(t, held)
}

func TestComposeDiff_OverBudgetInvalidValidationReleasesDedupKey(t *testing.T) {
	f := newBoundsFixture(t, 0)
	s := f.session
	t.Cleanup(func() { _ = s.Close() })
	f.send(t, 8)
	require.NoError(t, s.DrainUnpinnedPending(t.Context()))

	msg := &types.MsgValidation{
		InferenceId: f.finishedByOther(t), ValidatorSlot: boundsProposer, Valid: true, EscrowId: s.escrowID,
	}
	invalid := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
	corrected := proto.CloneOf(invalid)
	corrected.GetValidation().ProposerSig = testutil.SignProposerTx(t, f.hosts[boundsProposer], corrected.GetValidation())
	key := devshardTxKey(invalid)
	require.NotEmpty(t, key)
	require.Equal(t, key, devshardTxKey(corrected))

	queue := func(tx *types.DevshardTx) {
		t.Helper()
		require.NoError(t, s.ProcessResponse(boundsProposer, &host.HostResponse{Mempool: []*types.DevshardTx{tx}}, s.Nonce()))
	}
	queue(invalid)
	require.Equal(t, []*types.DevshardTx{invalid}, s.PendingTxs())

	heartbeat := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(len(s.group)), Reason: string(heightsync.ReasonQuietSession),
	}}}
	s.mu.Lock()
	s.diffTxByteLimit = proto.Size(heartbeat) + proto.Size(invalid) - 1
	_, queuedBefore := s.pendingTxKeys[key]
	diff, _, err := s.composeDiffLocked(t.Context(), []*types.DevshardTx{heartbeat})
	_, queuedAfter := s.pendingTxKeys[key]
	s.mu.Unlock()
	require.True(t, queuedBefore)
	require.NoError(t, err)
	require.Equal(t, []*types.DevshardTx{heartbeat}, diff.Txs)
	require.False(t, queuedAfter)
	require.Empty(t, s.PendingTxs())

	queue(corrected)
	require.Equal(t, []*types.DevshardTx{corrected}, s.PendingTxs())
}

func TestRequiredDiffTxs_ReservesTimeoutAndItsEvidenceTogether(t *testing.T) {
	receipt := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{
		ConfirmStart: &types.MsgConfirmStart{InferenceId: 1},
	}}
	unrelated := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{
		ConfirmStart: &types.MsgConfirmStart{InferenceId: 2},
	}}
	timeout := timeoutInferenceTx(1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, nil)
	budget := proto.Size(receipt) + proto.Size(timeout)
	pending := []*types.DevshardTx{unrelated, receipt}
	extra := []*types.DevshardTx{timeout}

	require.Equal(t, map[*types.DevshardTx]struct{}{receipt: {}, timeout: {}}, requiredDiffTxs(pending, extra, nil, budget))
	require.Empty(t, requiredDiffTxs(pending, extra, nil, budget-1))
}

func TestComposeDiff_BudgetHoldsPrefixSensitiveHeightAcks(t *testing.T) {
	for _, path := range []string{"memory", "stored"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			const balance = 1_000_000
			s, hosts, user := setupSession(t, 3, balance, 100)
			t.Cleanup(func() { _ = s.Close() })
			firstKey, laterKey := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
			config := testutil.DefaultConfig(len(hosts))
			store := testutil.MustMemoryStore(t, s.escrowID, user.Address(), config, s.group, balance)
			sm, err := state.NewStateMachine(s.escrowID, config, s.group, balance, user.Address(),
				signing.NewSecp256k1Verifier(), store, state.WithWarmKeyResolver(func(warm, cold string) (bool, error) {
					return cold == hosts[0].Address() && (warm == firstKey.Address() || warm == laterKey.Address()), nil
				}))
			require.NoError(t, err)
			s.sm = sm
			if path == "stored" {
				s.store = store
			}

			heartbeat := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
				SlotsNum: uint64(len(hosts)), Reason: string(heightsync.ReasonQuietSession),
			}}}
			compose := func(extra ...*types.DevshardTx) types.Diff {
				t.Helper()
				s.mu.Lock()
				diff, _, err := s.composeDiffLocked(ctx, extra)
				s.mu.Unlock()
				require.NoError(t, err)
				return diff
			}
			firstRef, laterRef := compose(heartbeat).Nonce, compose(heartbeat).Nonce
			makeAck := func(ref uint64, signer signing.Signer, hash []byte) *types.DevshardTx {
				t.Helper()
				ack := &types.MsgHeightAck{
					RefNonce: ref, SlotId: 0, ObservedHeight: 50, ObservedBlockHash: hash,
					SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
				}
				require.NoError(t, heightsync.SignAck(signer, ack))
				return &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}}
			}
			first := makeAck(firstRef, firstKey, bytes.Repeat([]byte{1}, 32))
			later := makeAck(laterRef, laterKey, []byte{1})

			preview, err := sm.PreviewLocalBestEffort(laterRef+1, []*types.DevshardTx{first, later, heartbeat})
			require.NoError(t, err)
			require.Equal(t, []*types.DevshardTx{first, heartbeat}, preview.Applied)
			preview, err = sm.PreviewLocalBestEffort(laterRef+1, []*types.DevshardTx{later, heartbeat})
			require.NoError(t, err)
			require.Equal(t, []*types.DevshardTx{later, heartbeat}, preview.Applied)

			s.mu.Lock()
			s.addPendingTx(first)
			s.addPendingTx(later)
			s.mu.Unlock()

			s.diffTxByteLimit = proto.Size(heartbeat) + proto.Size(later) - 1
			diff := compose(heartbeat)
			require.Equal(t, []*types.DevshardTx{heartbeat}, diff.Txs)
			require.LessOrEqual(t, proto.Size(diff.Txs[0]), s.diffTxByteLimit)
			require.Equal(t, []*types.DevshardTx{first, later}, s.PendingTxs())
		})
	}
}

func TestComposeDiff_RejectsMandatoryOverflowWithoutAdvancing(t *testing.T) {
	s, _, _ := setupSession(t, 3, 1000000, 100)
	s.diffTxByteLimit = 1
	before := s.Nonce()

	s.mu.Lock()
	_, _, err := s.composeDiffLocked(context.Background(), []*types.DevshardTx{errorMissTx(1, nil)})
	s.mu.Unlock()

	require.ErrorContains(t, err, "mandatory diff transactions exceed")
	require.Equal(t, before, s.Nonce())
	require.Equal(t, before, s.StateMachine().LatestNonce())
}

func TestComposeDiff_StoredPinnedPairOverflowLeavesQueueAndNonce(t *testing.T) {
	store := storage.NewMemory()
	s := setupStoredSession(t, store)
	t.Cleanup(func() { _ = s.Close() })
	const id = 1
	finish := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
		FinishInference: &types.MsgFinishInference{InferenceId: id},
	}}
	miss := errorMissTx(id, nil)
	s.diffTxByteLimit = proto.Size(finish) + proto.Size(miss) - 1
	s.PinPendingFinish(id)

	s.mu.Lock()
	s.addPendingTx(finish)
	s.addPendingTx(miss)
	_, _, err := s.composeDiffLockedInclude(context.Background(), nil, []uint64{id}, 0, false)
	s.mu.Unlock()

	require.ErrorContains(t, err, "mandatory diff transactions exceed")
	require.Equal(t, []*types.DevshardTx{finish, miss}, s.PendingTxs())
	require.Zero(t, s.Nonce())
	meta, err := store.GetSessionMeta(s.escrowID)
	require.NoError(t, err)
	require.Zero(t, meta.LatestNonce)
}

func TestComposeDiff_ErrorMissKeepsItsPinnedFinishUnderTightBudget(t *testing.T) {
	s, keys, _ := setupSession(t, 3, 1000000, 100)
	id, executor := startConfirmForErrorMiss(t, s, keys, finalizeTestParams())
	payload := errorMissPayload(t)
	finish, raw := signedErrorFinishTx(t, keys, id, executor, payload)
	require.NoError(t, s.ProcessResponse(executor, &host.HostResponse{Mempool: []*types.DevshardTx{finish}}, id))
	var votes []*types.ErrorMissVote
	for i := range keys {
		if i != executor {
			votes = append(votes, &types.ErrorMissVote{VoterSlot: uint32(i), Accept: true, Signature: make([]byte, 65)})
		}
	}
	s.diffTxByteLimit = proto.Size(errorMissTx(id, votes)) + proto.Size(finish)
	wrapApplyingErrorMissVerifiers(s, keys)

	result, err := s.HandleErrorMiss(context.Background(), id, raw, payload)

	require.ErrorIs(t, err, ErrInferenceMissed)
	require.True(t, result.Accepted)
}

func TestProcessResponse_FinishSignedOverUnknownFieldDoesNotMarkNonceFinished(t *testing.T) {
	s, hosts, _ := setupSession(t, 3, 1000000, 100)
	nonce, executor := startConfirmForErrorMiss(t, s, hosts, finalizeTestParams())
	require.Nil(t, pendingFinishFor(s, nonce))
	msg := finishTxFor(t, hosts[executor], nonce, uint32(executor), testutil.TestResponseHash).GetFinishInference()
	msg.ProposerSig = nil
	msg.ProtoReflect().SetUnknown(unknownPad(256))
	msg.ProposerSig = testutil.SignProposerTx(t, hosts[executor], msg)
	tx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}

	require.NoError(t, s.ProcessResponse(executor, &host.HostResponse{Mempool: []*types.DevshardTx{tx}}, nonce))

	require.Nil(t, pendingFinishFor(s, nonce))
	require.False(t, s.IsNonceFinished(nonce), "a Finish the gateway rejected must not close the nonce")
	require.NotEmpty(t, msg.ProtoReflect().GetUnknown(), "the response object is left as it was")
}

func TestProcessResponse_FinishWithUnknownFieldAddedAfterSigningIsQueuedClean(t *testing.T) {
	s, hosts, _ := setupSession(t, 3, 1000000, 100)
	nonce, executor := startConfirmForErrorMiss(t, s, hosts, finalizeTestParams())
	msg := finishTxFor(t, hosts[executor], nonce, uint32(executor), testutil.TestResponseHash).GetFinishInference()
	padded := proto.Clone(msg).(*types.MsgFinishInference)
	padded.ProtoReflect().SetUnknown(unknownPad(256))
	tx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: padded}}

	require.NoError(t, s.ProcessResponse(executor, &host.HostResponse{Mempool: []*types.DevshardTx{tx}}, nonce))

	queued := pendingFinishFor(s, nonce)
	require.NotNil(t, queued)
	require.Empty(t, queued.ProtoReflect().GetUnknown())
	require.Empty(t, queued.GetFinishInference().ProtoReflect().GetUnknown())
	require.True(t, proto.Equal(msg, queued.GetFinishInference()))
	require.True(t, s.IsNonceFinished(nonce))
}

func TestComposeDiff_InvalidHostTxsOverBudgetDoNotSpendExtraNonces(t *testing.T) {
	f := newTimeoutVoteFixture(t)
	s := f.session
	p, err := s.PrepareInference(context.Background(), finalizeTestParams())
	require.NoError(t, err)
	txs := make([]*types.DevshardTx, 1700)
	total := 0
	for i := range txs {
		txs[i] = &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{
			InferenceId: p.Nonce(), ValidatorSlot: uint32(100 + i), EscrowId: "escrow-1",
			ProposerSig: bytes.Repeat([]byte{1}, 1900),
		}}}
		require.LessOrEqual(t, proto.Size(txs[i]), maxHostTxBytes)
		total += proto.Size(txs[i])
	}
	require.Greater(t, total, maxDiffTxBytes)
	require.NoError(t, s.ProcessResponse(0, &host.HostResponse{Mempool: txs}, p.Nonce()))
	require.Len(t, s.PendingTxs(), len(txs))
	beforeNonce := s.Nonce()

	require.NoError(t, s.DrainUnpinnedPending(context.Background()))

	require.Equal(t, beforeNonce, s.Nonce(), "rejected transactions must not spend a paid nonce")
	require.Empty(t, s.PendingTxs())
}

func TestPendingFlush_RejectedInGroupBatchesDoNotCharge(t *testing.T) {
	for _, mode := range []struct {
		name           string
		direct, stored bool
	}{
		{name: "drain_memory"},
		{name: "drain_stored", stored: true},
		{name: "direct_memory", direct: true},
		{name: "direct_stored", direct: true, stored: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			f := newBoundsFixture(t, 7)
			s := f.session
			t.Cleanup(func() { _ = s.Close() })
			if mode.stored {
				s.store = testutil.MustMemoryStore(t, s.escrowID, s.signer.Address(), s.sm.Config(), s.group, s.sm.Balance())
			}
			flush := s.DrainUnpinnedPending
			if mode.direct {
				flush = s.SendPendingDiff
			}
			ctx := context.Background()
			f.send(t, 12)
			require.NoError(t, flush(ctx))
			var txs []*types.DevshardTx
			for id := uint64(1); id <= s.Nonce() && len(txs) < 4; id++ {
				rec, ok := s.sm.GetInference(id)
				if !ok || rec.Status != types.StatusFinished || rec.ExecutorSlot == boundsProposer {
					continue
				}
				msg := &types.MsgValidation{
					InferenceId: id, ValidatorSlot: boundsProposer, Valid: true, EscrowId: s.escrowID,
				}
				signer := f.hosts[boundsProposer]
				if len(txs)%2 == 0 {
					signer = f.hosts[rec.ExecutorSlot]
				}
				msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
				txs = append(txs, &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}})
			}
			require.Len(t, txs, 4)
			s.diffTxByteLimit = proto.Size(txs[1]) + proto.Size(txs[3])
			require.NoError(t, s.ProcessResponse(boundsProposer, &host.HostResponse{Mempool: txs}, s.Nonce()))
			require.Equal(t, txs, s.PendingTxs())
			before := s.sm.SnapshotState()
			require.NotZero(t, before.Config.FeePerNonce)

			require.NoError(t, flush(ctx))

			after := s.sm.SnapshotState()
			require.Equal(t, before.LatestNonce+1, after.LatestNonce)
			require.Equal(t, before.Config.FeePerNonce, after.Fees-before.Fees)
			require.Empty(t, s.PendingTxs())
			diffs := f.sealedDiffs()
			require.Equal(t, []*types.DevshardTx{txs[1], txs[3]}, diffs[len(diffs)-1].Txs)
			rejected := []*types.DevshardTx{txs[0], txs[2]}
			require.NoError(t, s.ProcessResponse(boundsProposer, &host.HostResponse{Mempool: rejected}, s.Nonce()))
			require.Equal(t, rejected, s.PendingTxs())
			if mode.direct {
				for i := range s.clients {
					s.clients[i] = &ErrorClient{Err: errors.New("empty pending send must not dispatch")}
				}
			}
			require.NoError(t, flush(ctx))
			afterRejected := s.sm.SnapshotState()
			require.Equal(t, after.LatestNonce, afterRejected.LatestNonce)
			require.Equal(t, after.Fees, afterRejected.Fees)
			require.Empty(t, s.PendingTxs())
			if mode.stored {
				meta, err := s.store.GetSessionMeta(s.escrowID)
				require.NoError(t, err)
				require.Equal(t, after.LatestNonce, meta.LatestNonce)
			}
		})
	}
}

func TestComposeDiff_TxBytesStayWithinDiffBudget(t *testing.T) {
	const budget = 600
	f := newBoundsFixture(t, 0)
	f.session.diffTxByteLimit = budget
	f.send(t, 32)
	var txs []*types.DevshardTx
	targets := make(map[uint64]bool)
	for id := uint64(1); id <= f.session.Nonce() && len(txs) < 8; id++ {
		rec, ok := f.session.StateMachine().GetInference(id)
		if !ok || rec.Status != types.StatusFinished || rec.ExecutorSlot == boundsProposer {
			continue
		}
		msg := &types.MsgValidation{InferenceId: id, ValidatorSlot: boundsProposer, Valid: true, EscrowId: "escrow-1"}
		msg.ProposerSig = testutil.SignProposerTx(t, f.hosts[boundsProposer], msg)
		txs = append(txs, &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}})
		targets[id] = true
	}
	require.Len(t, txs, 8)
	f.proposer.extra.Store(&txs)
	f.send(t, 48)
	require.Nil(t, f.proposer.extra.Load(), "the proposer returned its txs")

	sealed := make(map[uint64]bool)
	for _, diff := range f.sealedDiffs() {
		total := 0
		for _, tx := range diff.Txs {
			total += proto.Size(tx)
			if v := tx.GetValidation(); v != nil && v.ValidatorSlot == boundsProposer && targets[v.InferenceId] {
				sealed[v.InferenceId] = true
			}
		}
		require.LessOrEqual(t, total, budget, "diff %d", diff.Nonce)
	}
	require.Len(t, sealed, len(targets), "txs over the budget wait for a later diff instead of being lost")
	f.finalize(t)
}

func signedFinishWithObservedHash(t *testing.T, s *Session, key *signing.Secp256k1Signer, id uint64, executor int, hashLen int) *types.DevshardTx {
	t.Helper()
	msg := finishTxFor(t, key, id, uint32(executor), testutil.TestResponseHash).GetFinishInference()
	msg.ProposerSig = nil
	msg.ObservedHeight = 1
	msg.ObservedBlockHash = bytes.Repeat([]byte{1}, hashLen)
	msg.ProposerSig = testutil.SignProposerTx(t, key, msg)
	return &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}
}

func TestCheckEvidence_RejectsFinishWithOversizedObservedBlockHash(t *testing.T) {
	s, keys, _ := setupSession(t, 3, 1000000, 100)
	id, executor := startConfirmForErrorMiss(t, s, keys, finalizeTestParams())
	rec, ok := s.StateMachine().Inference(id)
	require.True(t, ok)

	for _, n := range []int{33, 3000} {
		err := s.StateMachine().CheckEvidence(rec, signedFinishWithObservedHash(t, s, keys[executor], id, executor, n))
		require.ErrorIs(t, err, types.ErrInvalidFinishHash, "observed hash of %d bytes", n)
	}
	err := s.StateMachine().CheckEvidence(rec, signedFinishWithObservedHash(t, s, keys[executor], id, executor, 32))
	require.NotErrorIs(t, err, types.ErrInvalidFinishHash)
}

func TestProcessResponse_FinishWithOversizedObservedBlockHashDoesNotMarkNonceFinished(t *testing.T) {
	s, keys, _ := setupSession(t, 3, 1000000, 100)
	id, executor := startConfirmForErrorMiss(t, s, keys, finalizeTestParams())
	tx := signedFinishWithObservedHash(t, s, keys[executor], id, executor, 3000)
	require.Greater(t, proto.Size(tx), maxHostTxBytes)

	require.NoError(t, s.ProcessResponse(executor, &host.HostResponse{Mempool: []*types.DevshardTx{tx}}, id))

	require.Nil(t, pendingFinishFor(s, id))
	require.False(t, s.IsNonceFinished(id))
}

func TestAdmissibleHostMempool_StripsAndDropsOversizedWithoutTouchingTheResponse(t *testing.T) {
	small := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{InferenceId: 1}}}
	padded := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{InferenceId: 2}}}
	padded.GetValidation().ProtoReflect().SetUnknown(unknownPad(64))
	big := &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{InferenceId: 3, ProposerSig: make([]byte, maxHostTxBytes)}}}
	resp := &host.HostResponse{Nonce: 7, Mempool: []*types.DevshardTx{small, padded, big, nil}}

	out := admissibleHostMempool(resp)

	require.NotSame(t, resp, out)
	require.Equal(t, uint64(7), out.Nonce)
	require.Len(t, out.Mempool, 3)
	require.Same(t, small, out.Mempool[0])
	require.Empty(t, out.Mempool[1].GetValidation().ProtoReflect().GetUnknown())
	require.Nil(t, out.Mempool[2])
	require.Len(t, resp.Mempool, 4)
	require.NotEmpty(t, padded.GetValidation().ProtoReflect().GetUnknown())

	clean := &host.HostResponse{Mempool: []*types.DevshardTx{small}}
	require.Same(t, clean, admissibleHostMempool(clean))
}
