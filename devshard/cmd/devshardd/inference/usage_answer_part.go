package inference

import (
	"encoding/json"
	"errors"
	"fmt"

	"common/completionapi"
)

type usageAnswerPart struct {
	content, reasoning string
	calls              []usageCallFragment
}

type usageCallFragment struct {
	Index    *int   `json:"index"`
	Type     string `json:"type"`
	ID       string `json:"id"`
	Function struct {
		Name      string              `json:"name"`
		Arguments usageArgumentString `json:"arguments"`
	} `json:"function"`
}

type usageArgumentString string

func (arguments *usageArgumentString) UnmarshalJSON(data []byte) error {
	if data[0] != '"' {
		return errors.New("tool arguments must be a string")
	}
	return json.Unmarshal(data, (*string)(arguments))
}

func (fragment usageCallFragment) indexOrPosition(position int) int {
	if fragment.Index != nil {
		return *fragment.Index
	}
	return position
}

func decodeUsageChoice(choice completionapi.Choice, streamed bool) (usageAnswerPart, error) {
	var part usageAnswerPart
	var err error
	if message := choice.Message; message != nil {
		part, err = decodeUsagePart(message.Content, message.Reasoning, message.ReasoningContent, message.ToolCalls)
		if err != nil {
			return usageAnswerPart{}, err
		}
	}
	if !streamed || choice.Delta == nil {
		return part, nil
	}
	delta := choice.Delta
	var content string
	if delta.Content != nil {
		content = *delta.Content
	}
	change, err := decodeUsagePart(content, delta.Reasoning, delta.ReasoningContent, delta.ToolCalls)
	if err != nil {
		return usageAnswerPart{}, err
	}
	if choice.Message != nil && !part.matches(change) {
		return usageAnswerPart{}, errors.New("streamed message and delta disagree")
	}
	return change, nil
}

func (part usageAnswerPart) matches(other usageAnswerPart) bool {
	if part.content != other.content || part.reasoning != other.reasoning || len(part.calls) != len(other.calls) {
		return false
	}
	for i, call := range part.calls {
		candidate := other.calls[i]
		if call.indexOrPosition(i) != candidate.indexOrPosition(i) || call.ID != candidate.ID || call.Type != candidate.Type || call.Function != candidate.Function {
			return false
		}
	}
	return true
}

func decodeUsagePart(content string, reasoning, reasoningContent, calls json.RawMessage) (usageAnswerPart, error) {
	var thought string
	if len(reasoning) != 0 {
		if err := json.Unmarshal(reasoning, &thought); err != nil {
			return usageAnswerPart{}, fmt.Errorf("decode answer reasoning: %w", err)
		}
	}
	if thought == "" && len(reasoningContent) != 0 {
		if err := json.Unmarshal(reasoningContent, &thought); err != nil {
			return usageAnswerPart{}, fmt.Errorf("decode answer reasoning content: %w", err)
		}
	}
	part := usageAnswerPart{content: content, reasoning: thought}
	if len(calls) != 0 {
		if err := json.Unmarshal(calls, &part.calls); err != nil {
			return usageAnswerPart{}, fmt.Errorf("decode answer tool calls: %w", err)
		}
		for _, call := range part.calls {
			if call.Index != nil && *call.Index < 0 {
				return usageAnswerPart{}, errors.New("negative tool call index")
			}
		}
	}
	return part, nil
}
