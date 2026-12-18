package timeoutclaim

import (
	"devshard/host"
	"devshard/types"
)

// UnknownDispatchStart is the start second a caller passes when it never learned when the inference was dispatched.
const UnknownDispatchStart int64 = 0

// Payload builds the timeout vote payload of nonce from its live record and the prompt and start time (seconds) it was dispatched with, and returns nil when lookUpRecord finds no live record.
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
