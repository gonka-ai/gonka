package transport

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"net/http"

	"devshard/signing"
	"devshard/transport/rpcpb"
)

const SessionHeader = "X-Devshard-Session"

func EncodeSessionToken(token []byte) string {
	return hex.EncodeToString(token)
}

func SetSessionHeader(h http.Header, token []byte) {
	h.Set(SessionHeader, EncodeSessionToken(token))
}

const AttachDomain = "devshard.attach.v1"

const AttachProtocolVersion = "devshard.transport.v1"

func SignEnvelope(signer signing.Signer, escrowID string, payload []byte, ts int64) (*rpcpb.SignedEnvelope, error) {
	sig, err := SignRequest(signer, escrowID, payload, ts)
	if err != nil {
		return nil, err
	}
	return &rpcpb.SignedEnvelope{
		Payload:   payload,
		Signature: sig,
		Timestamp: ts,
		EscrowId:  escrowID,
	}, nil
}

func VerifyEnvelope(verifier signing.Verifier, env *rpcpb.SignedEnvelope, now int64) (string, error) {
	if env == nil {
		return "", fmt.Errorf("nil signed envelope")
	}
	return VerifyRequest(verifier, env.EscrowId, env.Payload, env.Signature, env.Timestamp, now)
}

// See devshard/docs/transport.md, "Signatures and authentication".
func AttachSignatureMessage(hostAddress string, ts int64, peerAddress string, attachNonce []byte, protocolVersion string, channelBinding []byte) []byte {
	h := sha256.New()
	h.Write([]byte(AttachDomain))
	writeLP(h, []byte(hostAddress))
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(ts))
	h.Write(tsBuf[:])
	writeLP(h, []byte(peerAddress))
	writeLP(h, attachNonce)
	writeLP(h, []byte(protocolVersion))
	writeLP(h, channelBinding)
	return h.Sum(nil)
}

func writeLP(h hash.Hash, b []byte) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(b)))
	h.Write(n[:])
	h.Write(b)
}

func SignAttach(signer signing.Signer, hostAddress string, ts int64, peerAddress string, attachNonce []byte, protocolVersion string, channelBinding []byte) ([]byte, error) {
	return signer.Sign(AttachSignatureMessage(hostAddress, ts, peerAddress, attachNonce, protocolVersion, channelBinding))
}

func VerifyAttach(verifier signing.Verifier, req *rpcpb.AttachRequest, now int64) (string, error) {
	if req == nil {
		return "", fmt.Errorf("nil attach request")
	}
	drift := req.Timestamp - now
	if drift < 0 {
		drift = -drift
	}
	if drift > MaxTimestampDrift {
		return "", fmt.Errorf("timestamp drift %ds exceeds maximum %ds", drift, MaxTimestampDrift)
	}
	msg := AttachSignatureMessage(req.HostAddress, req.Timestamp, req.PeerAddress, req.AttachNonce, req.ProtocolVersion, req.ChannelBinding)
	addr, err := verifier.RecoverAddress(msg, req.Signature)
	if err != nil {
		return "", fmt.Errorf("recover address: %w", err)
	}
	return addr, nil
}
