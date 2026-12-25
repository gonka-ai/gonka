package transport

import (
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/types"
)

// DiffJSON is the JSON wire format for a single diff.
// Proto-serialized fields travel as base64 to preserve signature integrity.
type DiffJSON struct {
	Nonce         uint64 `json:"nonce"`
	Txs           []byte `json:"txs"`                       // proto bytes of DiffContent.Txs wrapper
	UserSig       []byte `json:"user_sig"`                  // raw sig bytes
	PostStateRoot []byte `json:"post_state_root,omitempty"` // state root after applying txs
}

// PayloadJSON is the JSON wire format for inference payload.
type PayloadJSON struct {
	Prompt      []byte `json:"prompt"`
	Model       string `json:"model"`
	InputLength uint64 `json:"input_length"`
	MaxTokens   uint64 `json:"max_tokens"`
	StartedAt   int64  `json:"started_at"`
}

// InferenceRequest is the JSON body for POST /sessions/:id/chat/completions.
type InferenceRequest struct {
	Diffs   []DiffJSON   `json:"diffs"`
	Nonce   uint64       `json:"nonce"`
	Payload *PayloadJSON `json:"payload,omitempty"`
	Stream  bool         `json:"stream,omitempty"` // hint: stream SSE deltas vs single JSON event
	// ForceHeightSyncAnchor triggers manual-force Anchor on this message (policy hook).
	ForceHeightSyncAnchor        bool  `json:"force_height_sync_anchor,omitempty"`
	LogprobsOptimizationOverride *bool `json:"logprobs_optimization_override,omitempty"`
	// ChatFrames is the gateway's frame schedule. Nil disables join/sign for
	// this request. A host that predates the field ignores it and sends one
	// unsigned frame per event.
	ChatFrames *host.ChatFrameSchedule `json:"chat_frames,omitempty"`
}

// InferenceResponse is the JSON body returned by the inference endpoint.
type InferenceResponse struct {
	StateSig    []byte   `json:"state_sig,omitempty"`
	StateHash   []byte   `json:"state_hash,omitempty"`
	Nonce       uint64   `json:"nonce"`
	Receipt     []byte   `json:"receipt,omitempty"`
	ConfirmedAt int64    `json:"confirmed_at,omitempty"`
	Mempool     [][]byte `json:"mempool,omitempty"` // each: proto bytes of DevshardTx
	// The receipt's stamp is signed with it, so the reader must see the same values.
	ObservedHeight    uint64 `json:"observed_height,omitempty"`
	ObservedBlockHash []byte `json:"observed_block_hash,omitempty"`
	ObservedTimeMs    int64  `json:"observed_time_ms,omitempty"`
}

// VerifyTimeoutRequest is the JSON body for POST /sessions/:id/verify-timeout.
type VerifyTimeoutRequest struct {
	InferenceID uint64       `json:"inference_id"`
	Reason      string       `json:"reason"` // "refused" or "execution"
	Payload     *PayloadJSON `json:"payload,omitempty"`
	Diffs       []DiffJSON   `json:"diffs,omitempty"` // catch-up diffs so verifier knows about the inference
}

// VerifyErrorMissRequest is the JSON body for POST /sessions/:id/verify-error-miss.
type VerifyErrorMissRequest struct {
	InferenceID     uint64     `json:"inference_id"`
	Diffs           []DiffJSON `json:"diffs,omitempty"`
	FinishTx        []byte     `json:"finish_tx"`
	ResponsePayload []byte     `json:"response_payload"`
}

// VerifyErrorMissResponse is returned by the error-miss verification endpoint.
type VerifyErrorMissResponse struct {
	Accept      bool     `json:"accept"`
	Signature   []byte   `json:"signature,omitempty"`
	VoterSlot   uint32   `json:"voter_slot"`
	Mempool     [][]byte `json:"mempool,omitempty"`
	RejectCause string   `json:"reject_cause,omitempty"` // no_finish_tx, no_payload, sig, hash_mismatch, not_error_body
}

// VerifyTimeoutResponse is returned by the timeout verification endpoint.
type VerifyTimeoutResponse struct {
	Accept      bool     `json:"accept"`
	Signature   []byte   `json:"signature,omitempty"` // signed TimeoutVoteContent
	VoterSlot   uint32   `json:"voter_slot"`
	Mempool     [][]byte `json:"mempool,omitempty"` // recovery txs on reject; each: proto bytes of DevshardTx
	RejectCause string   `json:"reject_cause,omitempty"`
}

// ChallengeReceiptRequest is the JSON body for POST /sessions/:id/challenge-receipt.
type ChallengeReceiptRequest struct {
	InferenceID     uint64       `json:"inference_id"`
	Payload         *PayloadJSON `json:"payload"`
	Diffs           []DiffJSON   `json:"diffs"`
	ProtocolVersion string       `json:"protocol_version,omitempty"`
}

// ChallengeReceiptResponse is returned by the challenge-receipt endpoint.
type ChallengeReceiptResponse struct {
	Receipt         []byte   `json:"receipt,omitempty"`
	Mempool         [][]byte `json:"mempool,omitempty"`          // each: proto bytes of DevshardTx
	EvidencePending bool     `json:"evidence_pending,omitempty"` // usable evidence may accompany unresolved work
}

// A pending response may contain a complete proof for the caller's phase.
// Keep those bytes: timeout verification checks them before using its bounded
// deferral policy for missing evidence.
func challengeEvidenceError(pending bool) error {
	if pending {
		return fmt.Errorf("%w: challenge evidence pending", types.ErrHeaderPending)
	}
	return nil
}

// GossipNonceRequest is the JSON body for POST /sessions/:id/gossip/nonce.
type GossipNonceRequest struct {
	Nonce     uint64 `json:"nonce"`
	StateHash []byte `json:"state_hash"`
	StateSig  []byte `json:"state_sig"`
	SlotID    uint32 `json:"slot_id"`
}

// GossipTxsRequest is the JSON body for POST /sessions/:id/gossip/txs.
type GossipTxsRequest struct {
	Txs [][]byte `json:"txs"` // each: proto bytes of DevshardTx
}

// SignaturesResponse is returned by the signatures endpoint.
type SignaturesResponse struct {
	Signatures map[uint32][]byte `json:"signatures"` // slotID -> sig bytes
}

// DiffToJSON converts a domain Diff to its JSON wire format.
func DiffToJSON(d types.Diff) (DiffJSON, error) {
	txsBytes, err := marshalDiffWireTxs(d)
	if err != nil {
		return DiffJSON{}, err
	}
	return DiffJSON{
		Nonce:         d.Nonce,
		Txs:           txsBytes,
		UserSig:       d.UserSig,
		PostStateRoot: d.PostStateRoot,
	}, nil
}

// marshalDiffWireTxs is the Txs field on DiffJSON / rpcpb.Diff: proto bytes
// of DiffContent{Nonce, Txs}. Same bytes JSON and Connect must emit.
func marshalDiffWireTxs(d types.Diff) ([]byte, error) {
	content := &types.DiffContent{Nonce: d.Nonce, Txs: d.Txs}
	txsBytes, err := proto.Marshal(content)
	if err != nil {
		return nil, fmt.Errorf("marshal diff content: %w", err)
	}
	return txsBytes, nil
}

// DiffWireTxs is the Txs field on the wire: protowire field 1 (varint nonce)
// followed by the stored txs_proto. That stored blob is the repeated txs
// field of DiffContent, which marshalDiffWireTxs emits after the nonce.
// nonce 0 is still written; proto.Marshal omits a zero nonce.
func DiffWireTxs(nonce uint64, stored []byte) []byte {
	out := make([]byte, 0, 1+protowire.SizeVarint(nonce)+len(stored))
	out = protowire.AppendTag(out, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, nonce)
	return append(out, stored...)
}

// DiffFromJSON converts a JSON wire diff back to the domain Diff.
func DiffFromJSON(dj DiffJSON) (types.Diff, error) {
	return types.DecodeDiffWire(types.DiffWire{
		Nonce:         dj.Nonce,
		Txs:           dj.Txs,
		UserSig:       dj.UserSig,
		PostStateRoot: dj.PostStateRoot,
	})
}

// DiffsFromJSON decodes a challenge / verify diffs list within lim. txs are
// encoded DevshardTxs of the same request that share the budget; they are
// counted, not decoded.
func DiffsFromJSON(djs []DiffJSON, lim DiffLimits, txs ...[]byte) ([]types.Diff, error) {
	if err := countDiffsJSON(djs, lim, txs...); err != nil {
		return nil, err
	}
	if len(djs) == 0 {
		return nil, nil
	}
	diffs := make([]types.Diff, 0, len(djs))
	for i, dj := range djs {
		d, err := DiffFromJSON(dj)
		if err != nil {
			return nil, fmt.Errorf("decode diff %d: %w", i, err)
		}
		diffs = append(diffs, d)
	}
	return diffs, nil
}

// HostRequestToJSON converts a HostRequest to InferenceRequest.
func HostRequestToJSON(req host.HostRequest) (InferenceRequest, error) {
	diffs := make([]DiffJSON, len(req.Diffs))
	for i, d := range req.Diffs {
		dj, err := DiffToJSON(d)
		if err != nil {
			return InferenceRequest{}, fmt.Errorf("diff %d: %w", i, err)
		}
		diffs[i] = dj
	}

	ir := InferenceRequest{
		Diffs:                        diffs,
		Nonce:                        req.Nonce,
		ForceHeightSyncAnchor:        req.ForceHeightSyncAnchor,
		LogprobsOptimizationOverride: req.LogprobsOptimizationOverride,
		ChatFrames:                   req.ChatFrames,
	}
	ir.Payload = PayloadToJSON(req.Payload)
	return ir, nil
}

// HostRequestFromJSON converts an InferenceRequest back to HostRequest.
func HostRequestFromJSON(ir InferenceRequest) (host.HostRequest, error) {
	if err := countDiffsJSON(ir.Diffs, CatchUpLimits); err != nil {
		return host.HostRequest{}, err
	}
	diffs := make([]types.Diff, len(ir.Diffs))
	for i, dj := range ir.Diffs {
		d, err := DiffFromJSON(dj)
		if err != nil {
			return host.HostRequest{}, fmt.Errorf("diff %d: %w", i, err)
		}
		diffs[i] = d
	}

	req := host.HostRequest{
		Diffs:                        diffs,
		Nonce:                        ir.Nonce,
		ForceHeightSyncAnchor:        ir.ForceHeightSyncAnchor,
		LogprobsOptimizationOverride: ir.LogprobsOptimizationOverride,
		ChatFrames:                   ir.ChatFrames,
	}
	req.Payload = PayloadFromJSON(ir.Payload)
	return req, nil
}

// HostResponseToJSON converts a HostResponse to InferenceResponse.
func HostResponseToJSON(resp *host.HostResponse) (InferenceResponse, error) {
	var mempool [][]byte
	for _, tx := range resp.Mempool {
		b, err := proto.Marshal(tx)
		if err != nil {
			return InferenceResponse{}, fmt.Errorf("marshal mempool tx: %w", err)
		}
		mempool = append(mempool, b)
	}
	return InferenceResponse{
		StateSig:    resp.StateSig,
		StateHash:   resp.StateHash,
		Nonce:       resp.Nonce,
		Receipt:     resp.Receipt,
		ConfirmedAt: resp.ConfirmedAt,
		Mempool:     mempool,

		ObservedHeight:    resp.ObservedHeight,
		ObservedBlockHash: resp.ObservedBlockHash,
		ObservedTimeMs:    resp.ObservedTimeMs,
	}, nil
}

// HostResponseFromJSON converts an InferenceResponse back to HostResponse.
func HostResponseFromJSON(ir InferenceResponse) (*host.HostResponse, error) {
	return &host.HostResponse{
		StateSig:    ir.StateSig,
		StateHash:   ir.StateHash,
		Nonce:       ir.Nonce,
		Receipt:     ir.Receipt,
		ConfirmedAt: ir.ConfirmedAt,
		Mempool:     decodeHostMempool(ir.Mempool),

		ObservedHeight:    ir.ObservedHeight,
		ObservedBlockHash: ir.ObservedBlockHash,
		ObservedTimeMs:    ir.ObservedTimeMs,
	}, nil
}

// DevshardTxsToBytes serializes a slice of DevshardTx to proto byte slices.
func DevshardTxsToBytes(txs []*types.DevshardTx) ([][]byte, error) {
	result := make([][]byte, len(txs))
	for i, tx := range txs {
		b, err := proto.Marshal(tx)
		if err != nil {
			return nil, fmt.Errorf("marshal tx %d: %w", i, err)
		}
		result[i] = b
	}
	return result, nil
}

// DevshardTxsFromBytes deserializes proto byte slices to DevshardTx.
func DevshardTxsFromBytes(data [][]byte) ([]*types.DevshardTx, error) {
	if len(data) > types.MaxTxListSize {
		return nil, txListLimit()
	}
	for i, b := range data {
		if err := types.CheckDevshardTx(b); err != nil {
			return nil, fmt.Errorf("preflight tx %d: %w", i, err)
		}
	}
	result := make([]*types.DevshardTx, len(data))
	for i, b := range data {
		tx := &types.DevshardTx{}
		if err := types.UnmarshalHostTx(b, tx); err != nil {
			return nil, fmt.Errorf("unmarshal tx %d: %w", i, err)
		}
		result[i] = tx
	}
	return result, nil
}

// TimeoutReasonToString converts proto enum to wire string.
func TimeoutReasonToString(r types.TimeoutReason) string {
	switch r {
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		return "refused"
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		return "execution"
	default:
		return "unknown"
	}
}

// timeoutVotePayload is the prompt a verify-timeout message carries.
// An execution vote checks status and the mempool, so the prompt stays off
// the wire. A refused vote hashes it against the start diff and challenges
// the executor with it.
func timeoutVotePayload(reason types.TimeoutReason, payload *host.InferencePayload) *PayloadJSON {
	if reason == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
		return nil
	}
	return PayloadToJSON(payload)
}

// PayloadToJSON converts a domain InferencePayload to its JSON wire format.
func PayloadToJSON(p *host.InferencePayload) *PayloadJSON {
	if p == nil {
		return nil
	}
	return &PayloadJSON{
		Prompt:      p.Prompt,
		Model:       p.Model,
		InputLength: p.InputLength,
		MaxTokens:   p.MaxTokens,
		StartedAt:   p.StartedAt,
	}
}

// PayloadFromJSON converts a JSON wire payload back to the domain type.
func PayloadFromJSON(pj *PayloadJSON) *host.InferencePayload {
	if pj == nil {
		return nil
	}
	return &host.InferencePayload{
		Prompt:      pj.Prompt,
		Model:       pj.Model,
		InputLength: pj.InputLength,
		MaxTokens:   pj.MaxTokens,
		StartedAt:   pj.StartedAt,
	}
}

// TimeoutReasonFromString converts wire string to proto enum.
func TimeoutReasonFromString(s string) (types.TimeoutReason, error) {
	switch s {
	case "refused":
		return types.TimeoutReason_TIMEOUT_REASON_REFUSED, nil
	case "execution":
		return types.TimeoutReason_TIMEOUT_REASON_EXECUTION, nil
	default:
		return 0, fmt.Errorf("unknown timeout reason: %s", s)
	}
}

// DevshardReceiptEvent is the first SSE event, sent before execution starts.
type DevshardReceiptEvent struct {
	MempoolChunks     bool   `json:"mempool_chunks,omitempty"`
	StateSig          []byte `json:"state_sig,omitempty"`
	StateHash         []byte `json:"state_hash,omitempty"`
	Nonce             uint64 `json:"nonce"`
	Receipt           []byte `json:"receipt,omitempty"`
	ConfirmedAt       int64  `json:"confirmed_at,omitempty"`
	ObservedHeight    uint64 `json:"observed_height,omitempty"`
	ObservedBlockHash []byte `json:"observed_block_hash,omitempty"`
	ObservedTimeMs    int64  `json:"observed_time_ms,omitempty"`
}

// DevshardMetaEvent is the final SSE event, sent after execution completes.
type DevshardMetaEvent struct {
	Mempool [][]byte `json:"mempool,omitempty"`
	More    bool     `json:"more,omitempty"`
}
