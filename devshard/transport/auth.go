package transport

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"devshard/signing"
)

const (
	HeaderSignature = "X-Devshard-Signature"
	HeaderTimestamp = "X-Devshard-Timestamp"

	MaxTimestampDrift = 30
)

// See devshard/docs/transport.md, "Signatures and authentication".
func signatureMessage(escrowID string, body []byte, ts int64) []byte {
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(ts))

	h := sha256.New()
	h.Write([]byte(escrowID))
	h.Write(body)
	h.Write(tsBuf[:])
	return h.Sum(nil)
}

// See devshard/docs/transport.md, "Signatures and authentication".
func SignRequest(signer signing.Signer, escrowID string, body []byte, ts int64) ([]byte, error) {
	msg := signatureMessage(escrowID, body, ts)
	return signer.Sign(msg)
}

func VerifyRequest(verifier signing.Verifier, escrowID string, body []byte, sig []byte, ts, now int64) (string, error) {
	drift := ts - now
	if drift < 0 {
		drift = -drift
	}
	if drift > MaxTimestampDrift {
		return "", fmt.Errorf("timestamp drift %ds exceeds maximum %ds", drift, MaxTimestampDrift)
	}

	msg := signatureMessage(escrowID, body, ts)
	addr, err := verifier.RecoverAddress(msg, sig)
	if err != nil {
		return "", fmt.Errorf("recover address: %w", err)
	}
	return addr, nil
}
