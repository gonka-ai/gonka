package api

import (
	"encoding/json"

	"common/completionapi"

	"devshard/cmd/gateway/engine"
	"devshard/types"
	"devshard/user"
)

const (
	byteBoundMultiplier = 2
	noOutputLimit       = 0
)

type servedRequestTerms struct {
	stopBytes uint64
	streamed  bool
	textOnly  bool
}

func readRequestTextTerms(body []byte) servedRequestTerms {
	var request map[string]any
	if json.Unmarshal(body, &request) != nil {
		return servedRequestTerms{}
	}
	streamed, _ := request[streamField].(bool)
	return servedRequestTerms{
		stopBytes: completionapi.LongestStopBytes(request),
		streamed:  streamed,
		textOnly:  completionapi.PromptIsText(request),
	}
}

func compareServedUsageBytes(record *types.InferenceRecord, inputTokens, outputTokens uint64, text engine.ServedText, terms servedRequestTerms, allowance types.UsageAllowance) user.UsageChallengeComparison {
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
			bound = byteBoundMultiplier * (text.Bytes + allowance.ServiceTokens + terms.stopBytes +
				text.ToolCalls*allowance.ToolCallHeader + text.Arguments*allowance.ArgumentHeader)
			if record.MaxTokens > noOutputLimit {
				bound = min(bound, record.MaxTokens)
			}
		}
		if bound > noOutputLimit && outputTokens > bound {
			return user.UsageChallengeComparison{
				Reason:        types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
				ClaimedTokens: outputTokens, TokenBound: bound,
			}
		}
	}
	if known && terms.textOnly {
		bound := byteBoundMultiplier * (record.InputLength + allowance.PromptTemplate)
		if inputTokens > bound {
			return user.UsageChallengeComparison{
				Reason:        types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
				ClaimedTokens: inputTokens, TokenBound: bound,
			}
		}
	}
	return user.UsageChallengeComparison{}
}
