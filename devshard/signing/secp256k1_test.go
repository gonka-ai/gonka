package signing

import (
	"crypto/sha256"
	"fmt"
	"io"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/hkdf"
)

func TestSign_RecoverAddress(t *testing.T) {
	signer, err := GenerateKey()
	require.NoError(t, err)

	verifier := NewSecp256k1Verifier()
	msg := []byte("hello devshard")

	sig, err := signer.Sign(msg)
	require.NoError(t, err)

	recovered, err := verifier.RecoverAddress(msg, sig)
	require.NoError(t, err)
	require.Equal(t, signer.Address(), recovered)
}

func TestSign_DifferentKeys(t *testing.T) {
	signer1, err := GenerateKey()
	require.NoError(t, err)
	signer2, err := GenerateKey()
	require.NoError(t, err)

	verifier := NewSecp256k1Verifier()
	msg := []byte("test message")

	sig1, err := signer1.Sign(msg)
	require.NoError(t, err)
	sig2, err := signer2.Sign(msg)
	require.NoError(t, err)

	addr1, err := verifier.RecoverAddress(msg, sig1)
	require.NoError(t, err)
	addr2, err := verifier.RecoverAddress(msg, sig2)
	require.NoError(t, err)

	require.NotEqual(t, addr1, addr2)
	require.Equal(t, signer1.Address(), addr1)
	require.Equal(t, signer2.Address(), addr2)
}

func TestVerify_TamperedMessage(t *testing.T) {
	signer, err := GenerateKey()
	require.NoError(t, err)

	verifier := NewSecp256k1Verifier()
	msg := []byte("original message")

	sig, err := signer.Sign(msg)
	require.NoError(t, err)

	tampered := []byte("tampered message")
	recovered, err := verifier.RecoverAddress(tampered, sig)
	require.NoError(t, err)
	require.NotEqual(t, signer.Address(), recovered)
}

func TestAddress_GonkaBech32(t *testing.T) {
	signer, err := GenerateKey()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(signer.Address(), "gonka1"))
}

func TestAddressFromPubKey_Compressed(t *testing.T) {
	signer, err := GenerateKey()
	require.NoError(t, err)

	// Uncompressed 65-byte key
	uncompressed := signer.PublicKeyBytes()
	addr, err := AddressFromPubKey(uncompressed)
	require.NoError(t, err)
	require.Equal(t, signer.Address(), addr)
}

// Test flow:
//  1. Ask AddressFromPubKey for a 33-byte key that is not a curve point.
//  2. Assert the call returns an error.
//  3. Ask the same call for a real compressed public key.
//  4. Assert the address matches the signer that owns that key.
func TestAddressFromPubKey_RejectsOffCurveCompressed(t *testing.T) {
	_, err := AddressFromPubKey(make([]byte, 33))
	require.Error(t, err)

	signer, err := GenerateKey()
	require.NoError(t, err)
	pub, err := crypto.UnmarshalPubkey(signer.PublicKeyBytes())
	require.NoError(t, err)
	addr, err := AddressFromPubKey(crypto.CompressPubkey(pub))
	require.NoError(t, err)
	require.Equal(t, signer.Address(), addr)
}

func TestAddressFromPubKey_InvalidLength(t *testing.T) {
	_, err := AddressFromPubKey([]byte{1, 2, 3})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid pubkey length")
}

func TestPeerSessionSecretKeepsLegacyDerivationAndScopesSharedKeys(t *testing.T) {
	signer, err := GenerateKey()
	require.NoError(t, err)
	host, version := signer.Address(), "v6"
	old := make([]byte, 32)
	_, err = io.ReadFull(hkdf.New(sha256.New, crypto.FromECDSA(signer.key), nil, []byte(fmt.Sprintf("devshard/peer-rpc-session/v1|%s|%s|%d", host, version, 1))), old)
	require.NoError(t, err)
	got, err := signer.DerivePeerSessionKey(host, version, 1)
	require.NoError(t, err)
	require.Equal(t, old, got)
	seed := make([]byte, 32)
	seed[0] = 42
	key, err := DerivePeerSessionKeyFromSecret(seed, host, "v7", 1)
	require.NoError(t, err)
	for _, scope := range []struct {
		host, version string
		id            byte
	}{{host, "v6", 1}, {"other", "v7", 1}, {host, "v7", 2}} {
		other, err := DerivePeerSessionKeyFromSecret(seed, scope.host, scope.version, scope.id)
		require.NoError(t, err)
		require.NotEqual(t, key, other)
	}
	_, err = DerivePeerSessionKeyFromSecret(nil, host, "v7", 1)
	require.Error(t, err)
}

func TestCompactSignature_RecoversAndVerifies(t *testing.T) {
	signer, err := GenerateKey()
	require.NoError(t, err)
	msg := []byte("devshard compact")

	full, err := signer.Sign(msg)
	require.NoError(t, err)
	sig, err := CompactSignature(full)
	require.NoError(t, err)
	require.Len(t, sig, CompactSignatureSize)

	var matched []byte
	for _, key := range RecoverCompactPubKeys(msg, sig) {
		require.True(t, VerifyCompact(key, msg, sig), "every recovered key verifies the signature it came from")
		if addr, err := AddressFromPubKey(key); err == nil && addr == signer.Address() {
			matched = key
		}
	}
	require.NotNil(t, matched, "one recovery id gives the signer's key")
	require.False(t, VerifyCompact(matched, []byte("devshard compacT"), sig))

	other, err := signer.Sign([]byte("another message"))
	require.NoError(t, err)
	require.True(t, VerifyCompact(matched, []byte("another message"), other[:CompactSignatureSize]),
		"the signer's key verifies its next signature too")
}

func TestCompactSignature_RejectsBadLengths(t *testing.T) {
	_, err := CompactSignature(make([]byte, 63))
	require.Error(t, err)
	require.Nil(t, RecoverCompactPubKeys([]byte("m"), make([]byte, 65)))
	require.False(t, VerifyCompact(nil, []byte("m"), make([]byte, 65)))
}

func TestRecoverCompactPubKeys_RejectsHighS(t *testing.T) {
	signer, err := GenerateKey()
	require.NoError(t, err)
	msg := []byte("devshard high-s test")

	full, err := signer.Sign(msg)
	require.NoError(t, err)
	sig, err := CompactSignature(full)
	require.NoError(t, err)
	require.NotEmpty(t, RecoverCompactPubKeys(msg, sig), "low-S signature recovers candidate keys")

	// Malleate S -> N - S (high-S).
	n := crypto.S256().Params().N
	s := new(big.Int).SetBytes(sig[32:64])
	highS := append([]byte(nil), sig...)
	new(big.Int).Sub(n, s).FillBytes(highS[32:64])

	// Raw Ecrecover still recovers the signer's key with the flipped recovery
	// id, proving highS is a valid curve signature rather than malformed bytes.
	hash := sha256.Sum256(msg)
	withID := make([]byte, 65)
	copy(withID, highS)
	withID[64] = full[64] ^ 1
	pub, err := crypto.Ecrecover(hash[:], withID)
	require.NoError(t, err)
	require.Equal(t, signer.PublicKeyBytes(), pub)

	require.Empty(t, RecoverCompactPubKeys(msg, highS), "high-S signature must not recover any key")
}
