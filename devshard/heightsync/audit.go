package heightsync

import (
	"strings"
	"sync"

	"common/chainoracle/blocks"
)

const defaultAuditRingCapacity = 1024

// See devshard/docs/height-sync-implementation.md#receiver-classification-and-audit.
type AttestationTrust string

const (
	TrustOracle                    AttestationTrust = "trusted_oracle"
	TrustUntrustedPeer             AttestationTrust = "untrusted_peer"
	TrustPeerAligned               AttestationTrust = "peer_aligned"
	TrustDisputeCarrier            AttestationTrust = "dispute_carrier"
	TrustForceRequestAnchorMissing AttestationTrust = "force_request_anchor_missing"
)

func IsAnchorSection(hs *HeightSyncSection) bool {
	if hs == nil || hs.ProofType != AnchorProofType {
		return false
	}
	if hs.MainnetHeight <= 0 || strings.TrimSpace(hs.MainnetBlockHashHex) == "" {
		return false
	}
	return true
}

func InboundTrust(hs *HeightSyncSection, oracleHdr *blocks.Header) AttestationTrust {
	if !IsAnchorSection(hs) {
		return ""
	}
	localH := int64(0)
	if oracleHdr != nil {
		localH = oracleHdr.Height
	}
	if hs.MainnetHeight > localH {
		return TrustUntrustedPeer
	}
	return TrustPeerAligned
}

type AnchorAttestation struct {
	PeerID                    string
	Direction                 string
	MainnetHeight             int64
	MainnetBlockHash          []byte
	ObservedAtUnixMs          int64
	SourceMessage             string
	Trust                     AttestationTrust
	Tag                       AnchorCadenceTag
	OriginatorSenderID        string
	OriginatorTimestampMs     int64
	OriginSignedBlobAvailable bool
}

type AuditRing struct {
	mu       sync.RWMutex
	capacity int
	peers    map[string]*peerRing
}

type peerRing struct {
	buf   []AnchorAttestation
	start int
	size  int
}

func NewAuditRing(capacity int) *AuditRing {
	if capacity <= 0 {
		capacity = defaultAuditRingCapacity
	}
	return &AuditRing{
		capacity: capacity,
		peers:    make(map[string]*peerRing),
	}
}

func (r *AuditRing) Append(a AnchorAttestation) {
	r.mu.Lock()
	defer r.mu.Unlock()

	pr := r.peers[a.PeerID]
	if pr == nil {
		pr = &peerRing{buf: make([]AnchorAttestation, r.capacity)}
		r.peers[a.PeerID] = pr
	}

	a.MainnetBlockHash = append([]byte(nil), a.MainnetBlockHash...)

	if pr.size < len(pr.buf) {
		idx := (pr.start + pr.size) % len(pr.buf)
		pr.buf[idx] = a
		pr.size++
		return
	}

	pr.buf[pr.start] = a
	pr.start = (pr.start + 1) % len(pr.buf)
}

func (r *AuditRing) List(peerID string) []AnchorAttestation {
	r.mu.RLock()
	defer r.mu.RUnlock()

	pr := r.peers[peerID]
	if pr == nil || pr.size == 0 {
		return nil
	}
	out := make([]AnchorAttestation, 0, pr.size)
	for i := 0; i < pr.size; i++ {
		idx := (pr.start + i) % len(pr.buf)
		v := pr.buf[idx]
		v.MainnetBlockHash = append([]byte(nil), v.MainnetBlockHash...)
		out = append(out, v)
	}
	return out
}

func (r *AuditRing) ListPeers() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.peers))
	for id := range r.peers {
		out = append(out, id)
	}
	return out
}
