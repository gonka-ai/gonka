package timeoutclaim

import (
	"devshard/host"
	"devshard/types"
)

// See devshard/docs/gateway-protocol-library.md, "Timeout vote payload".
const UnknownDispatchStart int64 = 0

func Payload(lookUpRecord func(nonce uint64) (types.InferenceRecord, bool), nonce uint64, prompt []byte, startedAt int64) *host.InferencePayload {
	record, live := lookUpRecord(nonce)
	if !live {
		return nil
	}
	if startedAt == UnknownDispatchStart {
		startedAt = record.StartedAt
	}
	return &host.InferencePayload{
		Prompt:      prompt,
		Model:       record.Model,
		InputLength: record.InputLength,
		MaxTokens:   record.MaxTokens,
		StartedAt:   startedAt,
	}
}
