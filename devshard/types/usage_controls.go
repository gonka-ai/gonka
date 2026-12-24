package types

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	// LogitBiasField names the per-token bias map.
	LogitBiasField = "logit_bias"
	// BadWordsField names the list of banned strings.
	BadWordsField             = "bad_words"
	allowedTokenIDsField      = "allowed_token_ids"
	truncatePromptTokensField = "truncate_prompt_tokens"
	includeReasoningField     = "include_reasoning"
)

// VerifyUsageControls rejects prompt options that prevent a verifier from reproducing token counts.
func VerifyUsageControls(prompt []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(prompt, &fields); err != nil {
		return fmt.Errorf("%w: decode prompt controls: %w", ErrPayloadMismatch, err)
	}
	for _, field := range []string{LogitBiasField, BadWordsField, allowedTokenIDsField, truncatePromptTokensField, includeReasoningField} {
		value, present := fields[field]
		if !present {
			continue
		}
		switch field {
		case LogitBiasField:
			var biases map[string]json.RawMessage
			if json.Unmarshal(value, &biases) == nil && len(biases) == 0 {
				continue
			}
		case BadWordsField:
			var words []json.RawMessage
			if json.Unmarshal(value, &words) == nil && len(words) == 0 {
				continue
			}
		case includeReasoningField:
			if !bytes.Equal(value, []byte("false")) {
				continue
			}
		}
		return fmt.Errorf("%w: unsupported token control %s", ErrPayloadMismatch, field)
	}
	return nil
}
