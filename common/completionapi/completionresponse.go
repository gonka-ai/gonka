package completionapi

import (
	"bytes"
	"common/logging"
	"common/utils"
	"encoding/json"
	"errors"
	"strings"

	"github.com/productscience/inference/x/inference/types"
)

type CompletionResponse interface {
	GetModel() (string, error)
	GetInferenceId() (string, error)
	GetUsage() (*Usage, error)
	GetBodyBytes() ([]byte, error)
	GetHash() (string, error)

	// Validation-related methods
	GetEnforcedStr() (string, error)
	GetEnforcedTokens() (EnforcedTokens, error)
	ExtractLogits() []Logprob
}

type JsonCompletionResponse struct {
	Bytes []byte
	Resp  Response
}

func (r *JsonCompletionResponse) GetModel() (string, error) {
	return r.Resp.Model, nil
}

func (r *JsonCompletionResponse) GetInferenceId() (string, error) {
	return r.Resp.ID, nil
}

func (r *JsonCompletionResponse) GetUsage() (*Usage, error) {
	if r.Resp.Usage.IsEmpty() {
		return nil, errors.New("JsonCompletionResponse: no usage found")
	}
	return &r.Resp.Usage, nil
}

func (r *JsonCompletionResponse) GetBodyBytes() ([]byte, error) {
	return r.Bytes, nil
}

func (r *JsonCompletionResponse) GetHash() (string, error) {
	if len(r.Bytes) == 0 {
		return "", errors.New("CompletionResponse: can't compute hash, empty bytes")
	}
	return utils.GenerateSHA256HashBytes(r.Bytes), nil
}

func (r *JsonCompletionResponse) GetEnforcedStr() (string, error) {
	if len(r.Resp.Choices) == 0 {
		return "", errors.New("JsonResponse has no choices")
	}

	if len(r.Resp.Choices) > 1 {
		// TODO: We should learn how to process/validate multiple options completions
		logging.Warn("More than one choice in a non-steamed inference response, defaulting to first one", types.Validation, "choices", r.Resp.Choices)
	}

	choice := r.Resp.Choices[0]
	content := ""
	if choice.Message != nil {
		content = choice.Message.Content
	}
	if content == "" {
		content = choice.Text
	}
	if content == "" {
		logging.Error("Model return empty response", types.Validation, "inference_id", r.Resp.ID)
		return "", errors.New("JsonResponse has no content")
	}

	return content, nil
}

type EnforcedToken struct {
	Token     string   `json:"token"`
	TopTokens []string `json:"top_tokens"`
}

type EnforcedTokens struct {
	Tokens []EnforcedToken `json:"tokens"`
}

func (r *JsonCompletionResponse) GetEnforcedTokens() (EnforcedTokens, error) {
	if len(r.Resp.Choices) == 0 {
		logging.Error("JsonCompletionResponse has no choices for enforced tokens", types.Validation, "inference_id", r.Resp.ID)
		return EnforcedTokens{}, errors.New("JsonCompletionResponse: no choices found")
	}

	if len(r.Resp.Choices) > 1 {
		logging.Warn(
			"More than one choice in a non-streamed inference response for enforced tokens, defaulting to first one",
			types.Validation,
			"inference_id",
			r.Resp.ID,
			"choices",
			r.Resp.Choices,
		)
	}

	var enforcedTokens EnforcedTokens
	for _, c := range r.Resp.Choices[0].Logprobs.Content {
		if c.TopLogprobs == nil {
			continue
		}

		if len(c.TopLogprobs) == 0 {
			logging.Error(
				"Choice has no logprobs content for enforced tokens",
				types.Validation,
				"inference_id",
				r.Resp.ID,
			)
			return EnforcedTokens{}, errors.New("JsonCompletionResponse: choice has no logprobs content")
		}

		var topTokens []string
		for _, topToken := range c.TopLogprobs {
			topTokens = append(topTokens, topToken.Token)
		}
		enforcedTokens.Tokens = append(enforcedTokens.Tokens, EnforcedToken{
			Token:     c.Token,
			TopTokens: topTokens,
		})
	}
	return enforcedTokens, nil
}

func (r *StreamedCompletionResponse) GetEnforcedTokens() (EnforcedTokens, error) {
	if len(r.Resp.Data) == 0 {
		logging.Error("StreamedCompletionResponse has no data for enforced tokens", types.Validation)
		return EnforcedTokens{}, ErrorNoDataAvailableInStreamedResponse
	}

	var enforcedTokens EnforcedTokens
	for _, c := range r.Resp.Data {
		if len(c.Choices) == 0 {
			continue
		}

		if len(c.Choices) > 1 {
			logging.Warn("More than one choice in a streamed inference response for enforced tokens, defaulting to first one", types.Validation, "inference_id", c.ID, "choices", c.Choices)
		}

		for _, choice := range c.Choices {
			if choice.Logprobs.Content == nil {
				continue
			}

			if len(choice.Logprobs.Content) == 0 {
				logging.Error("Choice has no logprobs content for enforced tokens", types.Validation, "inference_id", c.ID)
				return EnforcedTokens{}, errors.New("StreamedCompletionResponse: choice has no logprobs content")
			}

			for _, content := range choice.Logprobs.Content {
				var topTokens []string
				for _, topToken := range content.TopLogprobs {
					topTokens = append(topTokens, topToken.Token)
				}
				enforcedTokens.Tokens = append(enforcedTokens.Tokens, EnforcedToken{
					Token:     content.Token,
					TopTokens: topTokens,
				})
			}
		}
	}

	if len(enforcedTokens.Tokens) == 0 {
		logging.Error("No enforced tokens found in streamed response", types.Validation)
		return EnforcedTokens{}, errors.New("StreamedCompletionResponse: no enforced tokens found")
	}

	return enforcedTokens, nil
}

type StreamedCompletionResponse struct {
	Lines []string
	Resp  StreamedResponse
}

var ErrorNoDataAvailableInStreamedResponse = errors.New("no data available in streamed response")

func (r *StreamedCompletionResponse) GetModel() (string, error) {
	if len(r.Resp.Data) > 0 {
		return r.Resp.Data[0].Model, nil
	} else {
		return "", ErrorNoDataAvailableInStreamedResponse
	}
}

func (r *StreamedCompletionResponse) GetInferenceId() (string, error) {
	if len(r.Resp.Data) > 0 {
		return r.Resp.Data[0].ID, nil
	} else {
		return "", ErrorNoDataAvailableInStreamedResponse
	}
}

func (r *StreamedCompletionResponse) GetUsage() (*Usage, error) {
	backupLength := 0
	if len(r.Resp.Data) > 0 {
		for _, d := range r.Resp.Data {
			if len(d.Choices) != 0 {
				backupLength += len(d.Choices[0].Logprobs.Content)
			}
			if d.Usage.IsEmpty() {
				continue
			}
			return &d.Usage, nil
		}
		usage := &Usage{
			PromptTokens:     0,
			CompletionTokens: uint64(backupLength),
		}
		return usage, nil
	} else {
		return nil, ErrorNoDataAvailableInStreamedResponse
	}
}

func (r *StreamedCompletionResponse) GetBodyBytes() ([]byte, error) {
	serialized := SerializedStreamedResponse{
		Events: r.Lines,
	}
	return json.Marshal(&serialized)
}

func (r *StreamedCompletionResponse) GetHash() (string, error) {
	bodyBytes, err := r.GetBodyBytes()
	if err != nil {
		return "", err
	}
	if len(bodyBytes) == 0 {
		return "", errors.New("StreamedCompletionResponse: can't compute hash, empty bytes")
	}
	return utils.GenerateSHA256HashBytes(bodyBytes), nil
}

func (r *StreamedCompletionResponse) GetEnforcedStr() (string, error) {
	var id = ""
	var stringBuilder strings.Builder
	for _, event := range r.Resp.Data {
		id = event.ID
		if len(event.Choices) == 0 {
			continue
		}

		if len(event.Choices) > 1 {
			// TODO: We should learn how to process/validate multiple options completions
			logging.Warn("More than one choice in a streamed inference response, defaulting to first one", types.Validation, "inferenceId", event.ID, "choices", event.Choices)
		}

		choice := event.Choices[0]
		if choice.Delta != nil && choice.Delta.Content != nil {
			stringBuilder.WriteString(*choice.Delta.Content)
			continue
		}
		if choice.Text != "" {
			stringBuilder.WriteString(choice.Text)
			continue
		}
		if choice.Message != nil && choice.Message.Content != "" {
			stringBuilder.WriteString(choice.Message.Content)
		}
	}

	responseString := stringBuilder.String()
	if responseString == "" {
		logging.Error("Model return empty response", types.Validation, "inference_id", id)
		return "", errors.New("StreamedResponse has no content")
	}

	return responseString, nil
}

func (r *JsonCompletionResponse) ExtractLogits() []Logprob {
	var logits []Logprob
	// Concatenate all logrpobs
	for _, c := range r.Resp.Choices {
		logits = append(logits, c.Logprobs.Content...)
	}
	return logits
}

func (r *StreamedCompletionResponse) ExtractLogits() []Logprob {
	var logits []Logprob
	for _, r := range r.Resp.Data {
		for _, c := range r.Choices {
			logits = append(logits, c.Logprobs.Content...)
		}
	}
	return logits
}

func NewCompletionResponseFromBytes(bytes []byte) (CompletionResponse, error) {
	var response Response
	if err := json.Unmarshal(bytes, &response); err != nil {
		logging.Error("Failed to unmarshal json response into completionapi.Response", types.Inferences, "responseString", string(bytes), "err", err)
		return nil, err
	}

	return &JsonCompletionResponse{
		Bytes: bytes,
		Resp:  response,
	}, nil
}

func NewCompletionResponseFromLines(lines []string) (CompletionResponse, error) {
	data := make([]Response, 0)
	for _, event := range lines {
		line := strings.TrimRight(event, "\r")
		payload, isData := CutDataPayload(line)
		if !isData {
			payload = line
		}
		if isData && IsExactDonePayload(payload) {
			// TODO: should we make sure somehow that [DONE] was indeed received?
			continue
		}
		trimmedEvent := TrimJSONSpace(payload)
		if trimmedEvent == "" {
			continue
		}

		var response Response
		if err := json.Unmarshal([]byte(trimmedEvent), &response); err != nil {
			logging.Error("Failed to unmarshal streamed response line into completionapi.Response", types.Inferences, "event", event, "trimmedEvent", trimmedEvent, "err", err)
			return nil, err
		}
		data = append(data, response)
	}
	streamedResponse := StreamedResponse{
		Data: data,
	}
	return &StreamedCompletionResponse{
		Lines: lines,
		Resp:  streamedResponse,
	}, nil
}

func NewCompletionResponseFromLinesFromResponsePayload(payload []byte) (CompletionResponse, error) {
	// A streamed payload is {"events":[...]} . Peeking at the top-level keys
	// avoids decoding every event string into a map just to notice that key.
	if payloadHasTopLevelEvents(payload) {
		logging.Info("Unmarshaling streamed response", types.Inferences)

		var serialized SerializedStreamedResponse
		if err := json.Unmarshal(payload, &serialized); err != nil {
			logging.Error("Failed to unmarshal response payload into SerializedStreamedResponse", types.Inferences, "err", err)
			return nil, err
		}

		return NewCompletionResponseFromLines(serialized.Events)
	}
	return NewCompletionResponseFromBytes(payload)
}

// payloadHasTopLevelEvents reports whether the top-level object has an
// "events" key. It returns before decoding that value, so the event bodies
// are not copied.
func payloadHasTopLevelEvents(payload []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(payload))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		name, _ := key.(string)
		if name == "events" {
			return true
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	return false
}
