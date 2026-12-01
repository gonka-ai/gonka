package transport

import (
	"bytes"
	"runtime"
	"sync"
	"testing"

	"devshard/signing"
)

// These benchmarks time secp256k1 only. The preimages and signatures are
// built before the timer starts, so the hash chain and the Merkle tree are
// not in the number. Two hundred is one burst of one signature per stream.
// The batch column is the one signature that covers all of them.
//
// Check is what the gateway does. The first signature on a stream recovers
// the key (RecoverCompactPubKeys). A later signature verifies that key
// (VerifyCompact). A batch recovers once.
//
// Parallel spreads the two hundred checks across GOMAXPROCS workers, which
// is the shape of the live gateway: each stream is verified on its own
// goroutine, and one stream's signatures stay in order.

const cryptoBenchStreams = 200

type cryptoBench struct {
	pub      []byte
	msgs     [][]byte
	sigs     [][]byte
	batchMsg []byte
	batchSig []byte
	key      *signing.Secp256k1Signer
}

func prepareCryptoBench(b *testing.B) cryptoBench {
	b.Helper()
	key, err := signing.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	out := cryptoBench{pub: key.PublicKeyBytes(), key: key}
	out.msgs = make([][]byte, cryptoBenchStreams)
	out.sigs = make([][]byte, cryptoBenchStreams)
	hash := bytes.Repeat([]byte{7}, 32)
	for i := range out.msgs {
		hash[0] = byte(i)
		msg, err := chatFramePreimage("escrow-1", uint64(i+1), hash, uint64(i+1))
		if err != nil {
			b.Fatal(err)
		}
		full, err := key.Sign(msg)
		if err != nil {
			b.Fatal(err)
		}
		sig, err := signing.CompactSignature(full)
		if err != nil {
			b.Fatal(err)
		}
		out.msgs[i] = msg
		out.sigs[i] = sig
	}
	out.batchMsg, err = chatFrameBatchPreimage("escrow-1", 1, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		b.Fatal(err)
	}
	full, err := key.Sign(out.batchMsg)
	if err != nil {
		b.Fatal(err)
	}
	out.batchSig, err = signing.CompactSignature(full)
	if err != nil {
		b.Fatal(err)
	}
	return out
}

func BenchmarkChatFrameCrypto_Sign200(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, msg := range c.msgs {
			if _, err := c.key.Sign(msg); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkChatFrameCrypto_SignBatch(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.key.Sign(c.batchMsg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkChatFrameCrypto_Sign200Parallel(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		parallelCrypto(b, len(c.msgs), func(j int) {
			if _, err := c.key.Sign(c.msgs[j]); err != nil {
				b.Error(err)
			}
		})
	}
}

func BenchmarkChatFrameCrypto_Verify200(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range c.msgs {
			if !signing.VerifyCompact(c.pub, c.msgs[j], c.sigs[j]) {
				b.Fatal("verify")
			}
		}
	}
}

func BenchmarkChatFrameCrypto_VerifyBatch(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !signing.VerifyCompact(c.pub, c.batchMsg, c.batchSig) {
			b.Fatal("verify")
		}
	}
}

func BenchmarkChatFrameCrypto_Verify200Parallel(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		parallelCrypto(b, len(c.msgs), func(j int) {
			if !signing.VerifyCompact(c.pub, c.msgs[j], c.sigs[j]) {
				b.Error("verify")
			}
		})
	}
}

func BenchmarkChatFrameCrypto_Recover200(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range c.msgs {
			if len(signing.RecoverCompactPubKeys(c.msgs[j], c.sigs[j])) == 0 {
				b.Fatal("recover")
			}
		}
	}
}

func BenchmarkChatFrameCrypto_RecoverBatch(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(signing.RecoverCompactPubKeys(c.batchMsg, c.batchSig)) == 0 {
			b.Fatal("recover")
		}
	}
}

func BenchmarkChatFrameCrypto_Recover200Parallel(b *testing.B) {
	c := prepareCryptoBench(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		parallelCrypto(b, len(c.msgs), func(j int) {
			if len(signing.RecoverCompactPubKeys(c.msgs[j], c.sigs[j])) == 0 {
				b.Error("recover")
			}
		})
	}
}

func parallelCrypto(b *testing.B, n int, fn func(i int)) {
	b.Helper()
	workers := runtime.GOMAXPROCS(0)
	if workers > n {
		workers = n
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := w; i < n; i += workers {
				fn(i)
			}
		}(w)
	}
	wg.Wait()
}
