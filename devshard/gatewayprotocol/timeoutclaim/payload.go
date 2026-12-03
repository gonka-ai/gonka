package timeoutclaim

import (
	"devshard/host"
	"devshard/types"
)

// Payload builds the timeout vote payload of nonce from its live record and the prompt and start time (seconds) it was dispatched with, and returns nil when lookUpRecord finds no live record.
func Payload(lookUpRecord func(nonce uint64) (types.InferenceRecord, bool), nonce uint64, prompt []byte, startedAt int64) *host.InferencePayload {
	record, live := lookUpRecord(nonce)
	if !live {
		return nil
	}
	if startedAt <= 0 {
		// The caller owes a vote but never knew the dispatch's wall second
		// (the registry lane votes owed refusals with noDispatchStart). The
		// record's committed StartedAt is the honest stamp: verifiers running
		// the carried heightstamp clock decline a payload that names a
		// different instant than the record.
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
