package signing

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"

	"github.com/cosmos/btcutil/bech32"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/ripemd160"
)

// Secp256k1Signer signs messages using a secp256k1 private key.
type Secp256k1Signer struct {
	key     *ecdsa.PrivateKey
	address string
}

func NewSecp256k1Signer(key *ecdsa.PrivateKey) (*Secp256k1Signer, error) {
	compressed := crypto.CompressPubkey(&key.PublicKey)
	addr, err := addressFromCompressed(compressed)
	if err != nil {
		return nil, fmt.Errorf("derive address: %w", err)
	}
	return &Secp256k1Signer{
		key:     key,
		address: addr,
	}, nil
}

func (s *Secp256k1Signer) Sign(message []byte) ([]byte, error) {
	hash := sha256.Sum256(message)
	return crypto.Sign(hash[:], s.key)
}

func (s *Secp256k1Signer) Address() string {
	return s.address
}

// DerivePeerSessionKey is the HMAC key for peer RPC session tokens.
// The label keeps this output from being a signature the host key could
// produce for any other message. keyID is the emergency rotation: a new id
// derives a different key, so tokens issued under the old id stop verifying.
func (s *Secp256k1Signer) DerivePeerSessionKey(host, version string, keyID byte) ([]byte, error) {
	if s == nil || s.key == nil {
		return nil, fmt.Errorf("peer session key: signer is required")
	}
	return DerivePeerSessionKeyFromSecret(crypto.FromECDSA(s.key), host, version, keyID)
}

// DerivePeerSessionKeyFromSecret scopes a host-local secret to one identity,
// protocol and key generation. HA storage supplies a secret independent of
// rotating warm signers; legacy callers still supply their private key.
func DerivePeerSessionKeyFromSecret(secret []byte, host, version string, keyID byte) ([]byte, error) {
	if len(secret) != 32 {
		return nil, fmt.Errorf("peer session key: a 32-byte secret is required")
	}
	info := fmt.Sprintf("devshard/peer-rpc-session/v1|%s|%s|%d", host, version, keyID)
	r := hkdf.New(sha256.New, secret, nil, []byte(info))
	out := make([]byte, 32)
	if _, err := io.ReadFull(r, out); err != nil {
		return nil, fmt.Errorf("peer session key: %w", err)
	}
	return out, nil
}

// Secp256k1Verifier recovers addresses from secp256k1 signatures.
type Secp256k1Verifier struct{}

func NewSecp256k1Verifier() *Secp256k1Verifier {
	return &Secp256k1Verifier{}
}

func (v *Secp256k1Verifier) RecoverAddress(message []byte, sig []byte) (string, error) {
	if len(sig) != 65 {
		return "", fmt.Errorf("invalid signature length: %d", len(sig))
	}
	hash := sha256.Sum256(message)
	pubkey, err := crypto.Ecrecover(hash[:], sig)
	if err != nil {
		return "", fmt.Errorf("ecrecover failed: %w", err)
	}
	return addressFromUncompressedPubkey(pubkey)
}

// CompactSignatureSize is the R||S form of a Sign result, without the
// recovery id.
const CompactSignatureSize = 64

// CompactSignature drops the recovery id from a 65-byte Sign result.
func CompactSignature(sig []byte) ([]byte, error) {
	if len(sig) != 65 && len(sig) != CompactSignatureSize {
		return nil, fmt.Errorf("invalid signature length: %d", len(sig))
	}
	return sig[:CompactSignatureSize], nil
}

// RecoverCompactPubKeys returns the uncompressed public keys a compact
// signature over message recovers to, one per recovery id that succeeds. The
// signature verifies against each of them, so a caller that does not already
// know the key keeps every candidate until a second signature, or the expected
// address, tells them apart.
func RecoverCompactPubKeys(message, sig []byte) [][]byte {
	if len(sig) != CompactSignatureSize {
		return nil
	}
	hash := sha256.Sum256(message)
	withID := make([]byte, 65)
	copy(withID, sig)
	var keys [][]byte
	for id := byte(0); id < 2; id++ {
		withID[64] = id
		if pubkey, err := crypto.Ecrecover(hash[:], withID); err == nil && crypto.VerifySignature(pubkey, hash[:], sig) {
			keys = append(keys, pubkey)
		}
	}
	return keys
}

// VerifyCompact reports whether sig is pubkey's compact signature over
// message. It rejects a high-S signature, which Sign never produces.
func VerifyCompact(pubkey, message, sig []byte) bool {
	if len(sig) != CompactSignatureSize {
		return false
	}
	hash := sha256.Sum256(message)
	return crypto.VerifySignature(pubkey, hash[:], sig)
}

func (s *Secp256k1Signer) PublicKeyBytes() []byte {
	return crypto.FromECDSAPub(&s.key.PublicKey)
}

func (s *Secp256k1Signer) CompressedPublicKeyBytes() []byte {
	return crypto.CompressPubkey(&s.key.PublicKey)
}

// PrivateKeyHex returns the 32-byte secp256k1 private key as a lowercase hex string.
func (s *Secp256k1Signer) PrivateKeyHex() string {
	return hex.EncodeToString(crypto.FromECDSA(s.key))
}

func GenerateKey() (*Secp256k1Signer, error) {
	key, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	return NewSecp256k1Signer(key)
}

// SignerFromHex creates a signer from a hex-encoded private key.
func SignerFromHex(hexKey string) (*Secp256k1Signer, error) {
	key, err := crypto.HexToECDSA(hexKey)
	if err != nil {
		return nil, fmt.Errorf("parse hex key: %w", err)
	}
	return NewSecp256k1Signer(key)
}

// AddressFromPubKey derives a gonka bech32 address from a public key.
// Accepts both compressed (33-byte) and uncompressed (65-byte) keys.
func AddressFromPubKey(pubkey []byte) (string, error) {
	switch len(pubkey) {
	case 33:
		pub, err := crypto.DecompressPubkey(pubkey)
		if err != nil {
			return "", fmt.Errorf("decompress pubkey: %w", err)
		}
		return addressFromCompressed(crypto.CompressPubkey(pub))
	case 65:
		return addressFromUncompressedPubkey(pubkey)
	default:
		return "", fmt.Errorf("invalid pubkey length: %d (expected 33 or 65)", len(pubkey))
	}
}

func addressFromUncompressedPubkey(pubkey []byte) (string, error) {
	pub, err := crypto.UnmarshalPubkey(pubkey)
	if err != nil {
		return "", fmt.Errorf("unmarshal pubkey: %w", err)
	}
	compressed := crypto.CompressPubkey(pub)
	return addressFromCompressed(compressed)
}

func addressFromCompressed(compressed []byte) (string, error) {
	sha := sha256.Sum256(compressed)
	rip := ripemd160.New() //nolint:gosec
	rip.Write(sha[:])
	addrBytes := rip.Sum(nil)
	conv, err := bech32.ConvertBits(addrBytes, 8, 5, true)
	if err != nil {
		return "", fmt.Errorf("convert bits: %w", err)
	}
	return bech32.Encode("gonka", conv)
}
