package transport

import (
	"bytes"
	"fmt"

	json "github.com/goccy/go-json"
	"google.golang.org/protobuf/proto"

	"devshard/heightsync"
	"devshard/types"
)

const CurrentInferenceEnvelopeSchemaVersion = 1

type UnwrappedInferenceRequest struct {
	SchemaVersion int
	HeightSync    *heightsync.HeightSyncSection
	Request       InferenceRequest
	WholeBodyJSON bool
}

type UnwrappedInferenceResponse struct {
	SchemaVersion int
	HeightSync    *heightsync.HeightSyncSection
	Response      InferenceResponse
	WholeBodyJSON bool
}

// See devshard/docs/transport-streams.md, "The chat wire body".
func MarshalWrappedInferenceRequest(schemaVersion int, hs *heightsync.HeightSyncSection, req InferenceRequest) ([]byte, error) {
	req, prompt := detachChatPrompt(req)
	inner, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal inference request json: %w", err)
	}
	env := &types.InferenceRequestEnvelope{
		SchemaVersion:        int32(schemaVersion),
		HeightSync:           heightSyncToProto(hs),
		InferenceRequestJson: inner,
		Prompt:               prompt,
	}
	out, err := proto.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("marshal inference request envelope: %w", err)
	}
	return out, nil
}

func MarshalWrappedInferenceResponse(schemaVersion int, hs *heightsync.HeightSyncSection, resp InferenceResponse) ([]byte, error) {
	inner, err := json.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("marshal inference response json: %w", err)
	}
	env := &types.InferenceResponseEnvelope{
		SchemaVersion:         int32(schemaVersion),
		HeightSync:            heightSyncToProto(hs),
		InferenceResponseJson: inner,
	}
	out, err := proto.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("marshal inference response envelope: %w", err)
	}
	return out, nil
}

func UnwrapInferenceRequestBody(raw []byte) (UnwrappedInferenceRequest, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return UnwrappedInferenceRequest{}, fmt.Errorf("empty body")
	}

	if isLikelyJSONObject(raw) {
		if err := rejectDeprecatedJSONEnvelopeKeys(raw); err != nil {
			return UnwrappedInferenceRequest{}, err
		}
		if err := CheckDiffsJSONBody(raw, CatchUpLimits); err != nil {
			return UnwrappedInferenceRequest{}, err
		}
		var req InferenceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return UnwrappedInferenceRequest{}, fmt.Errorf("decode legacy inference request json: %w", err)
		}
		return UnwrappedInferenceRequest{
			SchemaVersion: 0,
			HeightSync:    nil,
			Request:       req,
			WholeBodyJSON: true,
		}, nil
	}

	var env types.InferenceRequestEnvelope
	if err := proto.Unmarshal(raw, &env); err != nil {
		return UnwrappedInferenceRequest{}, fmt.Errorf("decode inference request envelope protobuf: %w", err)
	}
	if len(env.InferenceRequestJson) == 0 {
		return UnwrappedInferenceRequest{}, fmt.Errorf("inference_request_json is empty")
	}
	if err := CheckDiffsJSONBody(env.InferenceRequestJson, CatchUpLimits); err != nil {
		return UnwrappedInferenceRequest{}, err
	}
	var req InferenceRequest
	if err := json.Unmarshal(env.InferenceRequestJson, &req); err != nil {
		return UnwrappedInferenceRequest{}, fmt.Errorf("decode inference request json: %w", err)
	}
	if len(env.Prompt) > 0 {
		if req.Payload == nil {
			req.Payload = &PayloadJSON{}
		}
		req.Payload.Prompt = env.Prompt
	}
	hs, err := heightSyncFromProto(env.HeightSync)
	if err != nil {
		return UnwrappedInferenceRequest{}, err
	}
	return UnwrappedInferenceRequest{
		SchemaVersion: int(env.SchemaVersion),
		HeightSync:    hs,
		Request:       req,
		WholeBodyJSON: false,
	}, nil
}

// See devshard/docs/transport-streams.md, "The chat wire body".
func marshalChatBody(hs *heightsync.HeightSyncSection, ir InferenceRequest) (body []byte, contentType string, err error) {
	promptLen := 0
	if ir.Payload != nil {
		promptLen = len(ir.Payload.Prompt)
	}
	if hs == nil && promptLen == 0 {
		body, err = json.Marshal(ir)
		if err != nil {
			return nil, "", fmt.Errorf("marshal json: %w", err)
		}
		return body, "application/json", nil
	}
	body, err = MarshalWrappedInferenceRequest(CurrentInferenceEnvelopeSchemaVersion, hs, ir)
	if err != nil {
		return nil, "", err
	}
	return body, "application/x-protobuf", nil
}

func detachChatPrompt(req InferenceRequest) (InferenceRequest, []byte) {
	if req.Payload == nil || len(req.Payload.Prompt) == 0 {
		return req, nil
	}
	prompt := req.Payload.Prompt
	cloned := *req.Payload
	cloned.Prompt = nil
	req.Payload = &cloned
	return req, prompt
}

func UnwrapInferenceResponseBody(raw []byte) (UnwrappedInferenceResponse, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return UnwrappedInferenceResponse{}, fmt.Errorf("empty body")
	}

	if isLikelyJSONObject(raw) {
		if err := rejectDeprecatedJSONEnvelopeKeys(raw); err != nil {
			return UnwrappedInferenceResponse{}, err
		}
		var resp InferenceResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			return UnwrappedInferenceResponse{}, fmt.Errorf("decode legacy inference response json: %w", err)
		}
		return UnwrappedInferenceResponse{
			SchemaVersion: 0,
			HeightSync:    nil,
			Response:      resp,
			WholeBodyJSON: true,
		}, nil
	}

	var env types.InferenceResponseEnvelope
	if err := proto.Unmarshal(raw, &env); err != nil {
		return UnwrappedInferenceResponse{}, fmt.Errorf("decode inference response envelope protobuf: %w", err)
	}
	if len(env.InferenceResponseJson) == 0 {
		return UnwrappedInferenceResponse{}, fmt.Errorf("inference_response_json is empty")
	}
	var resp InferenceResponse
	if err := json.Unmarshal(env.InferenceResponseJson, &resp); err != nil {
		return UnwrappedInferenceResponse{}, fmt.Errorf("decode inference response json: %w", err)
	}
	hs, err := heightSyncFromProto(env.HeightSync)
	if err != nil {
		return UnwrappedInferenceResponse{}, err
	}
	return UnwrappedInferenceResponse{
		SchemaVersion: int(env.SchemaVersion),
		HeightSync:    hs,
		Response:      resp,
		WholeBodyJSON: false,
	}, nil
}

func isLikelyJSONObject(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

func rejectDeprecatedJSONEnvelopeKeys(raw []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil
	}
	if _, ok := top["message"]; ok {
		return fmt.Errorf("deprecated JSON inference envelope (top-level \"message\") is not supported; use protobuf InferenceRequestEnvelope / InferenceResponseEnvelope")
	}
	return nil
}

func heightSyncToProto(hs *heightsync.HeightSyncSection) *types.InferenceHeightSyncSection {
	if hs == nil {
		return nil
	}
	pt := types.InferenceHeightSyncProofType_INFERENCE_HEIGHT_SYNC_PROOF_TYPE_UNSPECIFIED
	if hs.ProofType == heightsync.AnchorProofType {
		pt = types.InferenceHeightSyncProofType_INFERENCE_HEIGHT_SYNC_PROOF_TYPE_HEIGHT_ANCHOR_V1
	}
	resp := hs.Direction == "response"
	return &types.InferenceHeightSyncSection{
		ProofType:                 pt,
		MainnetHeight:             hs.MainnetHeight,
		MainnetBlockHashHex:       hs.MainnetBlockHashHex,
		TimestampUnixMs:           hs.TimestampUnixMs,
		Response:                  resp,
		OriginatorSenderId:        hs.OriginatorSenderID,
		OriginatorTimestampUnixMs: hs.OriginatorTimestampMs,
		SenderSignature:           cappedBytes(hs.SenderSignature, heightsync.MaxOriginSignatureBytes),
	}
}

func heightSyncFromProto(hs *types.InferenceHeightSyncSection) (*heightsync.HeightSyncSection, error) {
	if hs == nil {
		return nil, nil
	}
	proof := ""
	switch hs.GetProofType() {
	case types.InferenceHeightSyncProofType_INFERENCE_HEIGHT_SYNC_PROOF_TYPE_HEIGHT_ANCHOR_V1:
		proof = heightsync.AnchorProofType
	}
	dir := "request"
	if hs.GetResponse() {
		dir = "response"
	}
	sec := &heightsync.HeightSyncSection{
		ChainID:               "",
		ProofType:             proof,
		MainnetHeight:         hs.GetMainnetHeight(),
		MainnetBlockHashHex:   hs.GetMainnetBlockHashHex(),
		TimestampUnixMs:       hs.GetTimestampUnixMs(),
		Direction:             dir,
		OriginatorSenderID:    hs.GetOriginatorSenderId(),
		OriginatorTimestampMs: hs.GetOriginatorTimestampUnixMs(),
		SenderSignature:       cappedBytes(hs.GetSenderSignature(), heightsync.MaxOriginSignatureBytes),
	}
	if err := heightsync.CheckSectionWireBounds(sec); err != nil {
		return nil, fmt.Errorf("decode height_sync: %w", err)
	}
	return sec, nil
}

func cappedBytes(b []byte, max int) []byte {
	if len(b) == 0 {
		return nil
	}
	if len(b) > max {
		return nil
	}
	return append([]byte(nil), b...)
}
