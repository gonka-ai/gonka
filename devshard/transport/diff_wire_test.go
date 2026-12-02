package transport

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/stub"
	"devshard/transport/rpcpb"
	"devshard/types"
)

func TestDiffWireTxsMatchesMarshal(t *testing.T) {
	cases := []struct {
		name  string
		nonce uint64
		txs   []*types.DevshardTx
	}{
		{name: "empty", nonce: 1},
		{name: "start", nonce: 2, txs: []*types.DevshardTx{testutil.StartTx(1)}},
		{name: "many", nonce: 3, txs: []*types.DevshardTx{
			testutil.StartTxVersioned(1, "v6"),
			{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{InferenceId: 2, Model: "llama"}}},
			{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{InferenceId: 3, Model: "qwen"}}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stored, err := proto.Marshal(&types.DiffContent{Txs: tc.txs})
			require.NoError(t, err)
			want, err := marshalDiffWireTxs(types.Diff{Nonce: tc.nonce, Txs: tc.txs})
			require.NoError(t, err)
			require.Equal(t, want, DiffWireTxs(tc.nonce, stored))
		})
	}
}

func TestDecodeDiffWireUsesOuterNonce(t *testing.T) {
	user := testutil.MustGenerateKey(t)
	txs := []*types.DevshardTx{testutil.StartTxVersioned(1, "v6")}
	root := bytes.Repeat([]byte{3}, 32)
	const nonce = uint64(4)
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, txs, root)
	stored, err := proto.Marshal(&types.DiffContent{Txs: txs})
	require.NoError(t, err)

	decoded, err := types.DecodeDiffWire(types.DiffWire{
		Nonce:         nonce,
		Txs:           DiffWireTxs(99, stored),
		UserSig:       diff.UserSig,
		PostStateRoot: diff.PostStateRoot,
	})
	require.NoError(t, err)
	require.Equal(t, nonce, decoded.Nonce)
	require.NoError(t, state.VerifyDiffUserSig(signing.NewSecp256k1Verifier(), user.Address(), "escrow-1", decoded))
}

func TestDecodeDiffWireCopiesBytes(t *testing.T) {
	txs := []*types.DevshardTx{testutil.StartTx(1)}
	stored, err := proto.Marshal(&types.DiffContent{Nonce: 9, Txs: txs})
	require.NoError(t, err)
	buf := append([]byte(nil), stored...)
	sig := []byte("user-sig")
	root := bytes.Repeat([]byte{5}, 32)
	decoded, err := types.DecodeDiffWire(types.DiffWire{
		Nonce:         4,
		Txs:           buf,
		UserSig:       sig,
		PostStateRoot: root,
	})
	require.NoError(t, err)
	buf[0] ^= 0xff
	sig[0] ^= 0xff
	root[0] ^= 0xff

	fresh, err := proto.Marshal(&types.DiffContent{Txs: txs})
	require.NoError(t, err)
	again, err := types.DecodeDiffWire(types.DiffWire{
		Nonce:         4,
		Txs:           fresh,
		UserSig:       []byte("user-sig"),
		PostStateRoot: bytes.Repeat([]byte{5}, 32),
	})
	require.NoError(t, err)
	require.Equal(t, again.Nonce, decoded.Nonce)
	require.True(t, proto.Equal(again.Txs[0], decoded.Txs[0]))
	require.Equal(t, again.UserSig, decoded.UserSig)
	require.Equal(t, again.PostStateRoot, decoded.PostStateRoot)
}

func TestChallengeCatchUpAppliesTheSameRoot(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(signers)
	config := testutil.DefaultConfig(len(signers))
	newHost := func() *host.Host {
		t.Helper()
		sm, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), signing.NewSecp256k1Verifier(),
			testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
		require.NoError(t, err)
		h, err := host.NewHost(sm, signers[0], stub.NewInferenceEngine(), "escrow-1", group, nil)
		require.NoError(t, err)
		return h
	}
	preview, err := state.NewStateMachine("escrow-1", config, group, 10000, user.Address(), signing.NewSecp256k1Verifier(),
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	txs := []*types.DevshardTx{testutil.StartTx(1)}
	root, err := preview.ApplyLocal(1, txs)
	require.NoError(t, err)
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, txs, root)
	stored, err := proto.Marshal(&types.DiffContent{Txs: diff.Txs})
	require.NoError(t, err)

	body, err := ChallengeCatchUpBody(1, []types.DiffWire{{
		Nonce:         diff.Nonce,
		Txs:           stored,
		UserSig:       diff.UserSig,
		PostStateRoot: diff.PostStateRoot,
	}})
	require.NoError(t, err)
	var req rpcpb.ChallengeReceiptRequest
	require.NoError(t, proto.Unmarshal(body, &req))
	decoded, err := DiffsFromJSON(diffsJSONFromProto(req.GetDiffs()), PageLimits)
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	require.True(t, proto.Equal(diff.Txs[0], decoded[0].Txs[0]))

	verifier := signing.NewSecp256k1Verifier()
	require.NoError(t, state.VerifyDiffUserSig(verifier, user.Address(), "escrow-1", diff))
	require.NoError(t, state.VerifyDiffUserSig(verifier, user.Address(), "escrow-1", decoded[0]))

	ctx := context.Background()
	original := newHost()
	fromWire := newHost()
	_, _, err = original.ChallengeReceipt(ctx, 1, nil, []types.Diff{diff})
	require.NoError(t, err)
	_, _, err = fromWire.ChallengeReceipt(ctx, 1, nil, decoded)
	require.NoError(t, err)
	rootOriginal, err := original.StateRoot()
	require.NoError(t, err)
	rootWire, err := fromWire.StateRoot()
	require.NoError(t, err)
	require.Equal(t, root, rootOriginal)
	require.Equal(t, rootOriginal, rootWire)
}

func TestChallengeCatchUpBodyAllocsIgnoreTxCount(t *testing.T) {
	const total = 4 << 20
	oneTx := []*types.DevshardTx{{
		Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			PromptHash: bytes.Repeat([]byte{0xab}, total),
		}},
	}}
	const n = 200
	chunk := total / n
	manyTx := make([]*types.DevshardTx, n)
	for i := range manyTx {
		manyTx[i] = &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			PromptHash: bytes.Repeat([]byte{byte(i)}, chunk),
		}}}
	}
	oneStored, err := proto.Marshal(&types.DiffContent{Txs: oneTx})
	require.NoError(t, err)
	manyStored, err := proto.Marshal(&types.DiffContent{Txs: manyTx})
	require.NoError(t, err)
	sig := bytes.Repeat([]byte{1}, 64)
	root := bytes.Repeat([]byte{2}, 32)
	one := types.DiffWire{Nonce: 1, Txs: oneStored, UserSig: sig, PostStateRoot: root}
	many := types.DiffWire{Nonce: 1, Txs: manyStored, UserSig: sig, PostStateRoot: root}

	oneAllocs := testing.AllocsPerRun(20, func() {
		if _, err := ChallengeCatchUpBody(1, []types.DiffWire{one}); err != nil {
			panic(err)
		}
	})
	manyAllocs := testing.AllocsPerRun(20, func() {
		if _, err := ChallengeCatchUpBody(1, []types.DiffWire{many}); err != nil {
			panic(err)
		}
	})
	require.LessOrEqual(t, manyAllocs, oneAllocs+2)
}

func TestChallengeReceiptWireBodyKeepsStoredBytes(t *testing.T) {
	stored := bytes.Repeat([]byte{0xab}, 64)
	sig := bytes.Repeat([]byte{1}, 64)
	root := bytes.Repeat([]byte{2}, 32)
	payload := &host.InferencePayload{Prompt: []byte("prompt"), Model: "llama"}
	wire := types.DiffWire{Nonce: 7, Txs: stored, UserSig: sig, PostStateRoot: root}

	body, err := ChallengeReceiptWireBody(3, payload, []types.DiffWire{wire})
	require.NoError(t, err)
	var req rpcpb.ChallengeReceiptRequest
	require.NoError(t, proto.Unmarshal(body, &req))
	require.Equal(t, uint64(3), req.GetInferenceId())
	require.Equal(t, payload.Prompt, req.GetPayload().GetPrompt())
	require.Len(t, req.GetDiffs(), 1)
	require.Equal(t, DiffWireTxs(wire.Nonce, stored), req.GetDiffs()[0].GetTxs())
	require.Equal(t, sig, req.GetDiffs()[0].GetUserSig())

	const total = 4 << 20
	oneTx := []*types.DevshardTx{{
		Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			PromptHash: bytes.Repeat([]byte{0xab}, total),
		}},
	}}
	const n = 200
	chunk := total / n
	manyTx := make([]*types.DevshardTx, n)
	for i := range manyTx {
		manyTx[i] = &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			PromptHash: bytes.Repeat([]byte{byte(i)}, chunk),
		}}}
	}
	oneStored, err := proto.Marshal(&types.DiffContent{Txs: oneTx})
	require.NoError(t, err)
	manyStored, err := proto.Marshal(&types.DiffContent{Txs: manyTx})
	require.NoError(t, err)
	one := types.DiffWire{Nonce: 1, Txs: oneStored, UserSig: sig, PostStateRoot: root}
	many := types.DiffWire{Nonce: 1, Txs: manyStored, UserSig: sig, PostStateRoot: root}
	oneAllocs := testing.AllocsPerRun(20, func() {
		if _, err := ChallengeReceiptWireBody(1, payload, []types.DiffWire{one}); err != nil {
			panic(err)
		}
	})
	manyAllocs := testing.AllocsPerRun(20, func() {
		if _, err := ChallengeReceiptWireBody(1, payload, []types.DiffWire{many}); err != nil {
			panic(err)
		}
	})
	require.LessOrEqual(t, manyAllocs, oneAllocs+2)
}

func TestChallengeEnvelopeMatchesProtoMarshal(t *testing.T) {
	sig := bytes.Repeat([]byte{1}, 65)
	root := bytes.Repeat([]byte{2}, 32)
	wires := []types.DiffWire{
		{Nonce: 0, Txs: []byte{0x12, 0x00}},
		{Nonce: 7, Txs: bytes.Repeat([]byte{0xab}, 300), UserSig: sig, PostStateRoot: root},
		{Nonce: 1 << 40, UserSig: sig},
	}
	prompt := &host.InferencePayload{Prompt: bytes.Repeat([]byte("p"), 200), Model: "llama", InputLength: 5, MaxTokens: 10, StartedAt: 1000}
	cases := []struct {
		name        string
		inferenceID uint64
		payload     *host.InferencePayload
		wires       []types.DiffWire
	}{
		{name: "catch-up page", inferenceID: 9, wires: wires},
		{name: "payload and page", inferenceID: 3, payload: prompt, wires: wires[1:2]},
		{name: "empty payload", payload: &host.InferencePayload{}},
		{name: "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := &rpcpb.ChallengeReceiptRequest{
				InferenceId: tc.inferenceID,
				Payload:     PayloadJSONToProto(PayloadToJSON(tc.payload)),
			}
			for _, w := range tc.wires {
				want.Diffs = append(want.Diffs, &rpcpb.Diff{
					Nonce:         w.Nonce,
					Txs:           DiffWireTxs(w.Nonce, w.Txs),
					UserSig:       w.UserSig,
					PostStateRoot: w.PostStateRoot,
				})
			}
			wantBody, err := proto.Marshal(want)
			require.NoError(t, err)

			body, err := newChallengeBody(tc.inferenceID, tc.payload, tc.wires)
			require.NoError(t, err)
			require.Equal(t, len(wantBody), body.size())
			require.True(t, bytes.Equal(wantBody, body.appendTo(nil)), "body bytes")

			env := &challengeEnvelope{escrowID: "escrow-1", body: body, bodySize: body.size(), sig: sig, ts: 1_700_000_000}
			require.Equal(t, signatureMessage("escrow-1", wantBody, env.ts), env.signatureMessage())
			wantEnv, err := proto.Marshal(&rpcpb.SignedEnvelope{Payload: wantBody, Signature: sig, Timestamp: env.ts, EscrowId: "escrow-1"})
			require.NoError(t, err)
			require.Equal(t, len(wantEnv), env.size())
			got, err := challengeCodec{}.MarshalAppend(nil, env)
			require.NoError(t, err)
			require.True(t, bytes.Equal(wantEnv, got), "envelope bytes")
			require.Nil(t, env.body.wires, "the encoded envelope drops the page")
			_, err = challengeCodec{}.MarshalAppend(nil, env)
			require.ErrorIs(t, err, errChallengeEnvelopeSent)
		})
	}
}

func TestChallengeEnvelopeEncodesIntoTheSendBuffer(t *testing.T) {
	const n, each = 100, 40 << 10
	sig := bytes.Repeat([]byte{1}, 65)
	root := bytes.Repeat([]byte{2}, 32)
	page := make([]types.DiffWire, n)
	for i := range page {
		page[i] = types.DiffWire{Nonce: uint64(i + 1), Txs: bytes.Repeat([]byte{byte(i)}, each), UserSig: sig, PostStateRoot: root}
	}
	body, err := newChallengeBody(1, nil, page)
	require.NoError(t, err)
	env := &challengeEnvelope{escrowID: "escrow-1", body: body, bodySize: body.size(), sig: sig, ts: 1}
	dst := make([]byte, 0, env.size())

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_ = env.signatureMessage()
	out, err := challengeCodec{}.MarshalAppend(dst, env)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Equal(t, env.size(), len(out))
	require.Same(t, unsafe.SliceData(dst[:1]), unsafe.SliceData(out), "the page is written into the buffer it was given")
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<10), "signing and encoding a %d KiB page", n*each>>10)
}

func TestDiffsFromJSONCapsTxsAcrossDiffs(t *testing.T) {
	for _, lim := range []DiffLimits{PageLimits, CatchUpLimits} {
		per := lim.Txs / 16 // each diff alone is under the cap
		txs := bytes.Repeat([]byte{0x12, 0x00}, per)
		var djs []DiffJSON
		for n := 0; n <= lim.Txs; n += per {
			djs = append(djs, DiffJSON{Nonce: uint64(len(djs) + 1), Txs: txs})
		}
		_, err := DiffsFromJSON(djs, lim)
		require.ErrorIs(t, err, types.ErrDecodeLimit)

		_, err = DiffsFromJSON(djs[:len(djs)-1], lim)
		require.NoError(t, err)
	}
	_, err := DiffsFromJSON(make([]DiffJSON, CatchUpMaxDiffs+1), CatchUpLimits)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	_, err = DiffsFromJSON(make([]DiffJSON, CatchUpMaxDiffs+1), PageLimits)
	require.NoError(t, err)
}

func TestHostRequestFromJSONCountsDiffs(t *testing.T) {
	_, err := HostRequestFromJSON(InferenceRequest{Diffs: make([]DiffJSON, CatchUpMaxDiffs+1)})
	require.ErrorIs(t, err, types.ErrDecodeLimit)

	half := bytes.Repeat([]byte{0x12, 0x00}, CatchUpLimits.Txs/2+1)
	_, err = HostRequestFromJSON(InferenceRequest{Diffs: []DiffJSON{{Nonce: 1, Txs: half}, {Nonce: 2, Txs: half}}})
	require.ErrorIs(t, err, types.ErrDecodeLimit)

	req, err := HostRequestFromJSON(InferenceRequest{Diffs: honestCatchUp(t, CatchUpMaxDiffs), Nonce: CatchUpMaxDiffs})
	require.NoError(t, err)
	require.Len(t, req.Diffs, CatchUpMaxDiffs)
}

// honestCatchUp is n diffs that fill CatchUpLimits exactly: per diff one
// heartbeat with a full sync_vector and the rest of the tx budget empty, the
// last diff taking the remainder.
func honestCatchUp(t *testing.T, n int) []DiffJSON {
	t.Helper()
	content := func(count int) []byte {
		txs := []*types.DevshardTx{{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
			SlotsNum:   types.MaxGroupSize,
			SyncVector: make([]*types.SyncVectorEntry, types.MaxGroupSize),
		}}}}
		for len(txs) < count {
			txs = append(txs, &types.DevshardTx{})
		}
		b, err := proto.Marshal(&types.DiffContent{Txs: txs})
		require.NoError(t, err)
		return b
	}
	perDiff := CatchUpLimits.Txs / n
	body := content(perDiff)
	djs := make([]DiffJSON, n)
	for i := range djs {
		djs[i] = DiffJSON{Nonce: uint64(i + 1), Txs: body}
	}
	djs[n-1].Txs = content(CatchUpLimits.Txs - perDiff*(n-1))
	return djs
}

func TestCheckPayloadPassesHonestCatchUp(t *testing.T) {
	field := fieldNumber(t, &rpcpb.VerifyTimeoutRequest{}, "diffs")
	djs := honestCatchUp(t, CatchUpMaxDiffs)
	diffs := make([]*rpcpb.Diff, len(djs))
	for i, dj := range djs {
		diffs[i] = &rpcpb.Diff{Nonce: dj.Nonce, Txs: dj.Txs}
	}
	b, err := proto.Marshal(&rpcpb.VerifyTimeoutRequest{Diffs: diffs})
	require.NoError(t, err)
	require.NoError(t, CheckDiffsPayload(b, CatchUpLimits, field))
	_, err = DiffsFromJSON(djs, CatchUpLimits)
	require.NoError(t, err)

	// One more diff, or one more tx in the last diff, is over.
	b, err = proto.Marshal(&rpcpb.VerifyTimeoutRequest{Diffs: append(diffs, diffs[0])})
	require.NoError(t, err)
	require.ErrorIs(t, CheckDiffsPayload(b, CatchUpLimits, field), types.ErrDecodeLimit)
	last := diffs[len(diffs)-1]
	diffs[len(diffs)-1] = &rpcpb.Diff{Nonce: last.Nonce, Txs: append(bytes.Clone(last.Txs), 0x12, 0x00)}
	b, err = proto.Marshal(&rpcpb.VerifyTimeoutRequest{Diffs: diffs})
	require.NoError(t, err)
	require.ErrorIs(t, CheckDiffsPayload(b, CatchUpLimits, field), types.ErrDecodeLimit)
}

func TestDevshardTxsFromBytesCap(t *testing.T) {
	data := make([][]byte, types.MaxDecodedTxs+1)
	_, err := DevshardTxsFromBytes(data)
	require.ErrorIs(t, err, types.ErrDecodeLimit)

	txs, err := DevshardTxsFromBytes(data[:types.MaxDecodedTxs])
	require.NoError(t, err)
	require.Len(t, txs, types.MaxDecodedTxs)
}

func TestCheckPayloadCounts(t *testing.T) {
	empty := bytes.Repeat([]byte{0x12, 0x00}, 4000)
	var diffs []*rpcpb.Diff
	for n := 0; n <= types.MaxDecodedTxs; n += 4000 {
		diffs = append(diffs, &rpcpb.Diff{Nonce: uint64(len(diffs) + 1), Txs: empty})
	}
	field := fieldNumber(t, &rpcpb.ChallengeReceiptRequest{}, "diffs")
	b, err := proto.Marshal(&rpcpb.ChallengeReceiptRequest{Diffs: diffs})
	require.NoError(t, err)
	require.ErrorIs(t, CheckDiffsPayload(b, PageLimits, field), types.ErrDecodeLimit)
	b, err = proto.Marshal(&rpcpb.ChallengeReceiptRequest{Diffs: diffs[1:]})
	require.NoError(t, err)
	require.NoError(t, CheckDiffsPayload(b, PageLimits, field))
	// Catch-up keeps the page tx budget (an honest chunk is not ~8 txs/diff).
	require.NoError(t, CheckDiffsPayload(b, CatchUpLimits, field))

	b, err = proto.Marshal(&rpcpb.GossipTxsRequest{Txs: make([][]byte, types.MaxDecodedTxs+1)})
	require.NoError(t, err)
	require.ErrorIs(t, CheckTxsPayload(b, 1), types.ErrDecodeLimit)
	b, err = proto.Marshal(&rpcpb.GossipTxsRequest{Txs: make([][]byte, types.MaxDecodedTxs)})
	require.NoError(t, err)
	require.NoError(t, CheckTxsPayload(b, 1))
}

func TestCheckPayloadLeavesParseErrorsToDecoder(t *testing.T) {
	b, err := proto.Marshal(&rpcpb.VerifyTimeoutRequest{Diffs: []*rpcpb.Diff{{Nonce: 1, Txs: []byte{0xff}}}})
	require.NoError(t, err)
	require.NoError(t, CheckDiffsPayload(b, CatchUpLimits, 4))
	require.NoError(t, CheckDiffsPayload([]byte{0x22, 0x05}, CatchUpLimits, 4))
	require.NoError(t, CheckTxsPayload([]byte{0x0a, 0x05}, 1))
}

func timeoutVotes(n int) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
		Votes: make([]*types.TimeoutVote, n),
	}}}
}

func TestCheckPayloadCountsVotesInsideTxs(t *testing.T) {
	field := fieldNumber(t, &rpcpb.VerifyTimeoutRequest{}, "diffs")
	for _, n := range []int{types.MaxGroupSize + 1, types.MaxGroupSize} {
		content, err := proto.Marshal(&types.DiffContent{Txs: []*types.DevshardTx{timeoutVotes(n)}})
		require.NoError(t, err)
		b, err := proto.Marshal(&rpcpb.VerifyTimeoutRequest{Diffs: []*rpcpb.Diff{{Nonce: 1, Txs: content}}})
		require.NoError(t, err)
		tx, err := proto.Marshal(timeoutVotes(n))
		require.NoError(t, err)
		gossip, err := proto.Marshal(&rpcpb.GossipTxsRequest{Txs: [][]byte{tx}})
		require.NoError(t, err)
		if n > types.MaxGroupSize {
			require.ErrorIs(t, CheckDiffsPayload(b, CatchUpLimits, field), types.ErrDecodeLimit)
			require.ErrorIs(t, CheckTxsPayload(gossip, 1), types.ErrDecodeLimit)
			_, err = DevshardTxsFromBytes([][]byte{tx})
			require.ErrorIs(t, err, types.ErrDecodeLimit)
		} else {
			require.NoError(t, CheckDiffsPayload(b, CatchUpLimits, field))
			require.NoError(t, CheckTxsPayload(gossip, 1))
		}
	}
}

func TestCheckPayloadPassesHonestHeartbeatPage(t *testing.T) {
	hb := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum:   types.MaxGroupSize,
		SyncVector: make([]*types.SyncVectorEntry, types.MaxGroupSize),
	}}}
	content, err := proto.Marshal(&types.DiffContent{Txs: []*types.DevshardTx{hb}})
	require.NoError(t, err)
	diffs := make([]*rpcpb.Diff, MaxDecodedDiffs)
	for i := range diffs {
		diffs[i] = &rpcpb.Diff{Nonce: uint64(i + 1), Txs: content}
	}
	b, err := proto.Marshal(&rpcpb.ChallengeReceiptRequest{Diffs: diffs})
	require.NoError(t, err)
	field := fieldNumber(t, &rpcpb.ChallengeReceiptRequest{}, "diffs")
	require.NoError(t, CheckDiffsPayload(b, PageLimits, field))
	require.ErrorIs(t, CheckDiffsPayload(b, CatchUpLimits, field), types.ErrDecodeLimit)
}

func TestCheckPayloadCountsErrorMissFinishTx(t *testing.T) {
	errorMiss := func(n int) []byte {
		b, err := proto.Marshal(&types.DevshardTx{Tx: &types.DevshardTx_ErrorMiss{ErrorMiss: &types.MsgErrorMiss{
			Votes: make([]*types.ErrorMissVote, n),
		}}})
		require.NoError(t, err)
		return b
	}
	field := fieldNumber(t, &rpcpb.VerifyErrorMissRequest{}, "finish_tx")
	diffs := fieldNumber(t, &rpcpb.VerifyErrorMissRequest{}, "diffs")
	b, err := proto.Marshal(&rpcpb.VerifyErrorMissRequest{FinishTx: errorMiss(types.MaxGroupSize + 1)})
	require.NoError(t, err)
	require.ErrorIs(t, CheckDiffsPayload(b, CatchUpLimits, diffs, field), types.ErrDecodeLimit)

	// finish_tx shares the entry budget with the votes inside the diffs.
	var content []byte
	for range CatchUpLimits.Entries / types.MaxGroupSize {
		content = protowire.AppendBytes(protowire.AppendTag(content, 2, protowire.BytesType), errorMiss(types.MaxGroupSize))
	}
	b, err = proto.Marshal(&rpcpb.VerifyErrorMissRequest{
		Diffs:    []*rpcpb.Diff{{Nonce: 1, Txs: content}},
		FinishTx: errorMiss(1),
	})
	require.NoError(t, err)
	require.ErrorIs(t, CheckDiffsPayload(b, CatchUpLimits, diffs, field), types.ErrDecodeLimit)
	require.NoError(t, CheckDiffsPayload(b, CatchUpLimits, diffs))
}

func fieldNumber(t *testing.T, m proto.Message, name string) protowire.Number {
	t.Helper()
	return m.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name)).Number()
}
