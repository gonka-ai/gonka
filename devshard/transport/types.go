package transport

import (
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/types"
)

type DiffJSON struct {
	Nonce         uint64 `json:"nonce"`
	Txs           []byte `json:"txs"`
	UserSig       []byte `json:"user_sig"`
	PostStateRoot []byte `json:"post_state_root,omitempty"`
}

type PayloadJSON struct {
	Prompt      []byte `json:"prompt"`
	Model       string `json:"model"`
	InputLength uint64 `json:"input_length"`
	MaxTokens   uint64 `json:"max_tokens"`
	StartedAt   int64  `json:"started_at"`
}

type InferenceRequest struct {
	Diffs                        []DiffJSON              `json:"diffs"`
	Nonce                        uint64                  `json:"nonce"`
	Payload                      *PayloadJSON            `json:"payload,omitempty"`
	Stream                       bool                    `json:"stream,omitempty"`
	ForceHeightSyncAnchor        bool                    `json:"force_height_sync_anchor,omitempty"`
	LogprobsOptimizationOverride *bool                   `json:"logprobs_optimization_override,omitempty"`
	SessionKey                   string                  `json:"session_key,omitempty"`
	ChatFrames                   *host.ChatFrameSchedule `json:"chat_frames,omitempty"`
}

type InferenceResponse struct {
	StateSig          []byte   `json:"state_sig,omitempty"`
	StateHash         []byte   `json:"state_hash,omitempty"`
	Nonce             uint64   `json:"nonce"`
	Receipt           []byte   `json:"receipt,omitempty"`
	ConfirmedAt       int64    `json:"confirmed_at,omitempty"`
	Mempool           [][]byte `json:"mempool,omitempty"`
	ObservedHeight    uint64   `json:"observed_height,omitempty"`
	ObservedBlockHash []byte   `json:"observed_block_hash,omitempty"`
	ObservedTimeMs    int64    `json:"observed_time_ms,omitempty"`
}

type VerifyTimeoutRequest struct {
	InferenceID uint64       `json:"inference_id"`
	Reason      string       `json:"reason"`
	Payload     *PayloadJSON `json:"payload,omitempty"`
	Diffs       []DiffJSON   `json:"diffs,omitempty"`
}

type VerifyErrorMissRequest struct {
	InferenceID     uint64     `json:"inference_id"`
	Diffs           []DiffJSON `json:"diffs,omitempty"`
	FinishTx        []byte     `json:"finish_tx"`
	ResponsePayload []byte     `json:"response_payload"`
}

type VerifyErrorMissResponse struct {
	Accept      bool     `json:"accept"`
	Signature   []byte   `json:"signature,omitempty"`
	VoterSlot   uint32   `json:"voter_slot"`
	Mempool     [][]byte `json:"mempool,omitempty"`
	RejectCause string   `json:"reject_cause,omitempty"`
}

type VerifyTimeoutResponse struct {
	Accept      bool     `json:"accept"`
	Signature   []byte   `json:"signature,omitempty"`
	VoterSlot   uint32   `json:"voter_slot"`
	Mempool     [][]byte `json:"mempool,omitempty"`
	RejectCause string   `json:"reject_cause,omitempty"`
}

type ChallengeReceiptRequest struct {
	InferenceID     uint64       `json:"inference_id"`
	Payload         *PayloadJSON `json:"payload"`
	Diffs           []DiffJSON   `json:"diffs"`
	ProtocolVersion string       `json:"protocol_version,omitempty"`
}

type ChallengeReceiptResponse struct {
	Receipt []byte   `json:"receipt,omitempty"`
	Mempool [][]byte `json:"mempool,omitempty"`
}

type GossipNonceRequest struct {
	Nonce     uint64 `json:"nonce"`
	StateHash []byte `json:"state_hash"`
	StateSig  []byte `json:"state_sig"`
	SlotID    uint32 `json:"slot_id"`
}

type GossipTxsRequest struct {
	Txs [][]byte `json:"txs"`
}

type SignaturesResponse struct {
	Signatures map[uint32][]byte `json:"signatures"`
}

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

func marshalDiffWireTxs(d types.Diff) ([]byte, error) {
	content := &types.DiffContent{Nonce: d.Nonce, Txs: d.Txs}
	txsBytes, err := proto.Marshal(content)
	if err != nil {
		return nil, fmt.Errorf("marshal diff content: %w", err)
	}
	return txsBytes, nil
}

// See devshard/docs/transport-streams.md, "Stored wires and challenge pages".
func DiffWireTxs(nonce uint64, stored []byte) []byte {
	out := make([]byte, 0, 1+protowire.SizeVarint(nonce)+len(stored))
	out = protowire.AppendTag(out, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, nonce)
	return append(out, stored...)
}

func DiffFromJSON(dj DiffJSON) (types.Diff, error) {
	return types.DecodeDiffWire(types.DiffWire{
		Nonce:         dj.Nonce,
		Txs:           dj.Txs,
		UserSig:       dj.UserSig,
		PostStateRoot: dj.PostStateRoot,
	})
}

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
		SessionKey:                   req.SessionKey,
		ChatFrames:                   req.ChatFrames,
	}
	ir.Payload = PayloadToJSON(req.Payload)
	return ir, nil
}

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
		SessionKey:                   ir.SessionKey,
		ChatFrames:                   ir.ChatFrames,
	}
	req.Payload = PayloadFromJSON(ir.Payload)
	return req, nil
}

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

func timeoutVotePayload(reason types.TimeoutReason, payload *host.InferencePayload) *PayloadJSON {
	if reason == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
		return nil
	}
	return PayloadToJSON(payload)
}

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

type DevshardMetaEvent struct {
	Mempool [][]byte `json:"mempool,omitempty"`
	More    bool     `json:"more,omitempty"`
}
