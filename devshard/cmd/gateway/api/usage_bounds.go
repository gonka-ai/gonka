package api

import (
	"encoding/json"

	"common/completionapi"

	"devshard/types"
	"devshard/user"
)

// servedRequestTerms are what the byte bounds read of the request body sent to the executor.
type servedRequestTerms struct {
	// stopBytes are the bytes of the longest stop string: its tokens are generated and cut.
	stopBytes uint64
	// streamed reports a body that asks the ML node to stream: its answer reaches the gateway as
	// deltas, whatever the client asked for.
	streamed bool
	// textOnly reports every message content as text.
	textOnly bool
}

// requestTextTerms reads the text terms of a request body. A body that does not parse is neither
// text-only nor streamed.
func requestTextTerms(body []byte) servedRequestTerms {
	var request map[string]any
	if json.Unmarshal(body, &request) != nil {
		return servedRequestTerms{}
	}
	streamed, _ := request["stream"].(bool)
	return servedRequestTerms{
		stopBytes: completionapi.LongestStopBytes(request),
		streamed:  streamed,
		textOnly:  completionapi.PromptIsText(request),
	}
}

// servedUsageByteReason compares a signed claim with what the stream's text and the request allow.
// A text token decodes to at least one byte once its character is complete, so the bytes bound the
// tokens even when a sampler spells every character byte by byte; the output bound takes twice that,
// plus the tokens the client never sees. The record's MaxTokens caps it, since an engine stops there,
// and is the only output bound of a model without an allowance. The input bound is twice the
// request's bytes plus the template's own tokens; a request with non-text parts gets none, as an
// image costs more tokens than its bytes.
func servedUsageByteReason(record *types.InferenceRecord, inputTokens, outputTokens uint64, text user.ServedText, terms servedRequestTerms, allowance types.UsageAllowance) user.UsageChallengeComparison {
	if text.Unmeasured {
		return user.UsageChallengeComparison{Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED}
	}
	if !text.Measured {
		return user.UsageChallengeComparison{}
	}
	known := allowance.Known()
	if terms.streamed {
		bound := record.MaxTokens
		if known {
			bound = 2 * (text.Bytes + allowance.ServiceTokens + terms.stopBytes +
				text.ToolCalls*allowance.ToolCallHeader + text.Arguments*allowance.ArgumentHeader)
			if record.MaxTokens > 0 {
				bound = min(bound, record.MaxTokens)
			}
		}
		if bound > 0 && outputTokens > bound {
			return user.UsageChallengeComparison{
				Reason:        types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
				ClaimedTokens: outputTokens, TokenBound: bound,
			}
		}
	}
	if known && terms.textOnly {
		bound := 2 * (record.InputLength + allowance.PromptTemplate)
		if inputTokens > bound {
			return user.UsageChallengeComparison{
				Reason:        types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
				ClaimedTokens: inputTokens, TokenBound: bound,
			}
		}
	}
	return user.UsageChallengeComparison{}
}
