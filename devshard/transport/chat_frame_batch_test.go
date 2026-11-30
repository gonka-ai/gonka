package transport

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestChatFrameBatch_SingleStreamKeepsThePerStreamSchedule(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	count := &countingSigner{Signer: key}
	batch := NewChatFrameBatch(count, "escrow-1", nil)
	require.NoError(t, batch.Open(7, []byte("prompt")))
	now := time.Unix(1_700_000_000, 0)

	for n := 1; n < DefaultChatFrameSignEvery; n++ {
		out, err := batch.Sent(7, chunkOf(7, n), uint64(n), int64(n), now)
		require.NoError(t, err)
		require.Nil(t, out.Packet)
		require.Nil(t, out.Single)
	}
	out, err := batch.Sent(7, chunkOf(7, DefaultChatFrameSignEvery), uint64(DefaultChatFrameSignEvery), int64(DefaultChatFrameSignEvery), now)
	require.NoError(t, err)
	require.Nil(t, out.Packet)
	require.NotNil(t, out.Single)
	require.Equal(t, 1, count.signs)
	require.True(t, bytes.HasPrefix(singlePreimage(t, out.Single), []byte(types.DomainChatFrame)))
	require.False(t, bytes.HasPrefix(singlePreimage(t, out.Single), []byte(types.DomainChatFrameBatch)))
	require.True(t, signing.VerifyCompact(key.PublicKeyBytes(), singlePreimage(t, out.Single), out.Single.Sig))

	// A tick must not sign the lone stream a second time.
	ticked, err := batch.Tick(now.Add(2 * time.Second))
	require.NoError(t, err)
	require.Nil(t, ticked.Packet)
	require.Nil(t, ticked.Single)

	tail, err := batch.Sent(7, []byte("tail"), uint64(DefaultChatFrameSignEvery+1), 99, now)
	require.NoError(t, err)
	require.Nil(t, tail.Single)
	closed, err := batch.Close(7, now)
	require.NoError(t, err)
	require.Nil(t, closed.Packet)
	require.NotNil(t, closed.Single)
	require.Equal(t, 2, count.signs)
}

func TestChatFrameBatch_TwoStreamsShareOneSignaturePerSecond(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	count := &countingSigner{Signer: key}
	batch := NewChatFrameBatch(count, "escrow-1", nil)
	require.NoError(t, batch.Open(2, []byte("prompt-2")))
	require.NoError(t, batch.Open(5, []byte("prompt-5")))
	now := time.Unix(1_700_000_000, 0)

	first, err := batch.Sent(5, chunkOf(5, 1), 1, 10, now)
	require.NoError(t, err)
	require.Nil(t, first.Packet)
	second, err := batch.Sent(2, chunkOf(2, 1), 1, 11, now)
	require.NoError(t, err)
	require.Nil(t, second.Packet)
	require.Equal(t, 0, count.signs)

	early, err := batch.Tick(now.Add(500 * time.Millisecond))
	require.NoError(t, err)
	require.Nil(t, early.Packet)

	out, err := batch.Tick(now.Add(time.Second))
	require.NoError(t, err)
	require.NotNil(t, out.Packet)
	require.Nil(t, out.Single)
	require.Equal(t, 1, count.signs)
	require.Equal(t, []uint64{2, 5}, entryIDs(out.Packet))
	require.False(t, packetCarriesHash(*out.Packet, leafHashes(t, batch, out.Packet.Tick)))

	// The next prefix chains from the hash the first signature covered.
	again, err := batch.Sent(5, chunkOf(5, 2), 2, 20, now.Add(time.Second))
	require.NoError(t, err)
	require.Nil(t, again.Packet)
	_, err = batch.Sent(2, chunkOf(2, 2), 2, 21, now.Add(time.Second))
	require.NoError(t, err)
	next, err := batch.Tick(now.Add(2 * time.Second))
	require.NoError(t, err)
	require.NotNil(t, next.Packet)
	require.Equal(t, 2, count.signs)
	prev, ok := batch.Proof(5, 1)
	require.True(t, ok)
	got, ok := batch.Proof(5, 2)
	require.True(t, ok)
	want := types.ChatFrameCombine(prev.Leaf.ContentHash, [][]byte{types.ChatFrameChunkHash(chunkOf(5, 2), 20)})
	require.Equal(t, want, got.Leaf.ContentHash)
}

func TestChatFrameBatch_SpanBudgetSignsBeforeTheTick(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	count := &countingSigner{Signer: key}
	batch := NewChatFrameBatch(count, "escrow-1", &host.ChatFrameSchedule{SignEvery: 4})
	require.NoError(t, batch.Open(1, []byte("p")))
	require.NoError(t, batch.Open(2, []byte("p")))
	now := time.Unix(1_700_000_000, 0)

	_, err := batch.Sent(2, chunkOf(2, 1), 1, 1, now)
	require.NoError(t, err)
	var out ChatFrameBatchOutcome
	for n := 1; n <= 4; n++ {
		out, err = batch.Sent(1, chunkOf(1, n), uint64(n), int64(n), now)
		require.NoError(t, err)
	}
	require.NotNil(t, out.Packet)
	require.Equal(t, 1, count.signs)
	require.Equal(t, []uint64{1, 2}, entryIDs(out.Packet))
	require.False(t, out.Packet.Entries[0].End)
}

func TestChatFrameBatch_ClosePutsTheTailInTheBatch(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	batch := NewChatFrameBatch(key, "escrow-1", nil)
	require.NoError(t, batch.Open(1, []byte("p")))
	require.NoError(t, batch.Open(2, []byte("p")))
	now := time.Unix(1_700_000_000, 0)
	_, err := batch.Sent(1, chunkOf(1, 1), 1, 1, now)
	require.NoError(t, err)
	_, err = batch.Sent(2, chunkOf(2, 1), 1, 2, now)
	require.NoError(t, err)

	out, err := batch.Close(1, now)
	require.NoError(t, err)
	require.NotNil(t, out.Packet)
	require.True(t, entryByID(out.Packet, 1).End)
	require.False(t, entryByID(out.Packet, 2).End)
	proof, ok := batch.Proof(1, out.Packet.Tick)
	require.True(t, ok)
	require.True(t, proof.Leaf.End)
	require.True(t, proof.Verify(key.PublicKeyBytes()))
}

func TestChatFrameBatch_GatewayRecoversOnce(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	exec, check := pairedBatch(t, key, []uint64{4, 9})
	now := time.Unix(1_700_000_000, 0)
	sendBoth(t, exec, check, now)
	out, err := exec.Tick(now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, check.File(*out.Packet))
	require.Equal(t, 1, check.Accepted)
	require.Equal(t, 1, check.Recoveries)
	require.Empty(t, check.Err)

	// A second recovery does not run for a tick the checker already accepted.
	require.Error(t, check.File(*out.Packet))
	require.Equal(t, 1, check.Recoveries)
}

func TestChatFrameBatch_SlowStreamFailsClosed(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	exec := NewChatFrameBatch(key, "escrow-1", nil)
	check := NewChatFrameBatchChecker("escrow-1", key.Address())
	require.NoError(t, exec.Open(1, []byte("p")))
	require.NoError(t, exec.Open(2, []byte("p")))
	require.NoError(t, check.Open(1, []byte("p")))
	require.NoError(t, check.Open(2, []byte("p")))
	now := time.Unix(1_700_000_000, 0)
	_, err := exec.Sent(1, chunkOf(1, 1), 1, 1, now)
	require.NoError(t, err)
	_, err = exec.Sent(2, chunkOf(2, 1), 1, 2, now)
	require.NoError(t, err)
	require.NoError(t, check.Wrote(1, chunkOf(1, 1), 1, 1))
	out, err := exec.Tick(now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, check.File(*out.Packet))
	require.Equal(t, 0, check.Accepted)
	require.Equal(t, 0, check.Recoveries)

	// The fast stream keeps accepting chunks while the batch waits.
	_, err = exec.Sent(1, chunkOf(1, 2), 2, 3, now.Add(time.Second))
	require.NoError(t, err)
	_, err = exec.Sent(2, chunkOf(2, 2), 2, 4, now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, check.Wrote(1, chunkOf(1, 2), 2, 3))
	next, err := exec.Tick(now.Add(2 * time.Second))
	require.NoError(t, err)
	err = check.File(*next.Packet)
	require.Error(t, err)
	require.True(t, check.Failed[2])
	require.False(t, check.Failed[1])
	require.Equal(t, 0, check.Accepted)
	require.NoError(t, check.Wrote(1, chunkOf(1, 3), 3, 5))
	require.Error(t, check.Wrote(2, chunkOf(2, 1), 1, 2))
}

func TestChatFrameBatch_MissingStreamAndHashMismatchFailTheBatch(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	exec := NewChatFrameBatch(key, "escrow-1", &host.ChatFrameSchedule{SignEvery: 2})
	check := NewChatFrameBatchChecker("escrow-1", key.Address())
	for _, id := range []uint64{1, 2} {
		require.NoError(t, exec.Open(id, []byte("p")))
		require.NoError(t, check.Open(id, []byte("p")))
	}
	now := time.Unix(1_700_000_000, 0)
	var out ChatFrameBatchOutcome
	var err error
	for n := 1; n <= 2; n++ {
		out, err = exec.Sent(1, chunkOf(1, n), uint64(n), int64(n), now)
		require.NoError(t, err)
		require.NoError(t, check.Wrote(1, chunkOf(1, n), uint64(n), int64(n)))
	}
	require.NotNil(t, out.Packet)
	require.NoError(t, check.Wrote(2, chunkOf(2, 1), 1, 9))
	err = check.File(*out.Packet)
	require.Error(t, err)
	require.Contains(t, check.Err, "missing")
	require.Equal(t, 0, check.Accepted)

	exec, check = pairedBatch(t, key, []uint64{3, 4})
	_, err = exec.Sent(3, chunkOf(3, 1), 1, 3, now)
	require.NoError(t, err)
	_, err = exec.Sent(4, chunkOf(4, 1), 1, 4, now)
	require.NoError(t, err)
	require.NoError(t, check.Wrote(3, chunkOf(3, 1), 1, 3))
	bad := append([]byte(nil), chunkOf(4, 1)...)
	bad[0] ^= 0xff
	require.NoError(t, check.Wrote(4, bad, 1, 4))
	signed, err := exec.Tick(now.Add(time.Second))
	require.NoError(t, err)
	err = check.File(*signed.Packet)
	require.Error(t, err)
	require.Equal(t, 0, check.Accepted)
	require.Equal(t, 1, check.Recoveries)
	require.NotContains(t, check.Err, "missing")
}

func TestChatFrameBatch_DisputeOpensOneLeaf(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	other := testutil.MustGenerateKey(t)
	exec, check := pairedBatch(t, key, []uint64{8, 3, 5})
	now := time.Unix(1_700_000_000, 0)
	sendAll(t, exec, check, []uint64{8, 3, 5}, now)
	out, err := exec.Tick(now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, check.File(*out.Packet))
	require.Equal(t, 1, check.Recoveries)

	proof, ok := exec.Proof(3, out.Packet.Tick)
	require.True(t, ok)
	require.Equal(t, uint64(3), proof.Leaf.InferenceId)
	require.True(t, proof.Verify(key.PublicKeyBytes()))
	require.False(t, proof.Verify(other.PublicKeyBytes()))
	for _, id := range []uint64{8, 5} {
		require.NotEqual(t, id, proof.Leaf.InferenceId)
	}
	// The path carries sibling hashes, not the other streams' ids.
	for _, step := range proof.Path {
		require.Len(t, step.Hash, 32)
	}

	lied := proof
	lied.Leaf.TokenCount++
	require.False(t, lied.Verify(key.PublicKeyBytes()))
	short := proof
	short.Path = nil
	require.False(t, short.Verify(key.PublicKeyBytes()))
}

func TestChatFrameBatch_TwoHundredStreamsSignOnce(t *testing.T) {
	key := testutil.MustGenerateKey(t)
	count := &countingSigner{Signer: key}
	batch := NewChatFrameBatch(count, "escrow-1", &host.ChatFrameSchedule{SignEvery: 13})
	const streams = 200
	ids := make([]uint64, streams)
	for i := range ids {
		ids[i] = uint64(i + 1)
		require.NoError(t, batch.Open(ids[i], []byte("prompt")))
	}
	now := time.Unix(1_700_000_000, 0)
	for _, id := range ids {
		for n := 1; n < 13; n++ {
			out, err := batch.Sent(id, chunkOf(id, n), uint64(n), int64(n), now)
			require.NoError(t, err)
			require.Nil(t, out.Packet)
		}
	}
	require.Equal(t, 0, count.signs)
	out, err := batch.Sent(ids[0], chunkOf(ids[0], 13), 13, 13, now)
	require.NoError(t, err)
	require.NotNil(t, out.Packet)
	require.Equal(t, 1, count.signs)
	require.Len(t, out.Packet.Entries, streams)

	alone := 0
	for _, id := range ids {
		signer := NewChatFrameSigner(count, "escrow-1", id, []byte("prompt"))
		for n := 1; n <= 13; n++ {
			signer.add(chunkOf(id, n))
			signer.endChunk(int64(n))
		}
		if _, _, err := signer.sign(13, 13); err != nil {
			t.Fatal(err)
		}
		alone++
	}
	require.Equal(t, streams, alone)
	require.Equal(t, 1+streams, count.signs)
}

func BenchmarkChatFrameBatch_Sign200(b *testing.B) {
	key, err := signing.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	const streams = 200
	chunks := make([][]byte, streams)
	for i := range chunks {
		chunks[i] = chunkOf(uint64(i+1), 1)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batch := NewChatFrameBatch(key, "escrow-1", nil)
		now := time.Unix(1_700_000_000, 0)
		for id := uint64(1); id <= streams; id++ {
			if err := batch.Open(id, []byte("prompt")); err != nil {
				b.Fatal(err)
			}
			if _, err := batch.Sent(id, chunks[id-1], 1, 1, now); err != nil {
				b.Fatal(err)
			}
		}
		out, err := batch.Tick(now.Add(time.Second))
		if err != nil || out.Packet == nil || len(out.Packet.Entries) != streams {
			b.Fatalf("batch = %+v err=%v", out, err)
		}
	}
}

func BenchmarkChatFrameBatch_Sign200Individually(b *testing.B) {
	key, err := signing.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	const streams = 200
	chunks := make([][]byte, streams)
	for i := range chunks {
		chunks[i] = chunkOf(uint64(i+1), 1)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for id := uint64(1); id <= streams; id++ {
			signer := NewChatFrameSigner(key, "escrow-1", id, []byte("prompt"))
			signer.add(chunks[id-1])
			signer.endChunk(1)
			if _, _, err := signer.sign(1, 1); err != nil {
				b.Fatal(err)
			}
		}
	}
}

type countingSigner struct {
	signing.Signer
	signs int
}

func (c *countingSigner) Sign(message []byte) ([]byte, error) {
	c.signs++
	return c.Signer.Sign(message)
}

func pairedBatch(t *testing.T, key *signing.Secp256k1Signer, ids []uint64) (*ChatFrameBatch, *ChatFrameBatchChecker) {
	t.Helper()
	exec := NewChatFrameBatch(key, "escrow-1", nil)
	check := NewChatFrameBatchChecker("escrow-1", key.Address())
	for _, id := range ids {
		require.NoError(t, exec.Open(id, []byte("p")))
		require.NoError(t, check.Open(id, []byte("p")))
	}
	return exec, check
}

func sendBoth(t *testing.T, exec *ChatFrameBatch, check *ChatFrameBatchChecker, now time.Time) {
	t.Helper()
	sendAll(t, exec, check, []uint64{4, 9}, now)
}

func sendAll(t *testing.T, exec *ChatFrameBatch, check *ChatFrameBatchChecker, ids []uint64, now time.Time) {
	t.Helper()
	for _, id := range ids {
		_, err := exec.Sent(id, chunkOf(id, 1), 1, int64(id), now)
		require.NoError(t, err)
		require.NoError(t, check.Wrote(id, chunkOf(id, 1), 1, int64(id)))
	}
}

func chunkOf(id uint64, n int) []byte {
	return []byte(fmt.Sprintf("stream-%d-chunk-%d", id, n))
}

func entryIDs(pkt *ChatFrameBatchPacket) []uint64 {
	ids := make([]uint64, len(pkt.Entries))
	for i, e := range pkt.Entries {
		ids[i] = e.InferenceID
	}
	return ids
}

func entryByID(pkt *ChatFrameBatchPacket, id uint64) ChatFrameBatchEntry {
	for _, e := range pkt.Entries {
		if e.InferenceID == id {
			return e
		}
	}
	return ChatFrameBatchEntry{}
}

func leafHashes(t *testing.T, batch *ChatFrameBatch, tick uint64) [][]byte {
	t.Helper()
	var hashes [][]byte
	for key, proof := range batch.proofs {
		if key.tick == tick {
			hashes = append(hashes, proof.Leaf.ContentHash)
		}
	}
	return hashes
}

func singlePreimage(t *testing.T, sig *ChatFrameSingleSig) []byte {
	t.Helper()
	preimage, err := chatFramePreimage("escrow-1", sig.InferenceID, sig.ContentHash, sig.TokenCount)
	require.NoError(t, err)
	return preimage
}
