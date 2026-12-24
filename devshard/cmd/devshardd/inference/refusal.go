package inference

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"common/completionapi"
	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/logging"
	"devshard/observability"
)

const (
	contentPartURLSuffix  = "_url"
	contentPartCacheIDKey = "uuid"
	inlineMediaScheme     = "data:"
	refusalErrorType      = "BadRequestError"
)

// errRequestRefused marks a request that every host refuses by the same check, so its executor finishes it at zero cost.
var errRequestRefused = errors.New("request refused")

var errLinkedMedia = errors.New("media must be sent inside the request as a data: URL")

// prepareNodeRequest builds the body the ML node gets. The executor and the validator of a refusal share it, so both reach errRequestRefused on the same requests.
func prepareNodeRequest(prompt []byte, model string, inferenceID uint64, logprobsMode string, vocabularySize func() int) (*completionapi.ModifiedRequest, error) {
	modified, err := completionapi.ModifyRequestBodyWithLogprobsMode(prompt, int32(inferenceID), logprobsMode)
	if err != nil {
		return nil, fmt.Errorf("%w: modify request body: %w", errRequestRefused, err)
	}
	var request map[string]any
	if err := json.Unmarshal(modified.NewBody, &request); err != nil {
		return nil, fmt.Errorf("parse modified request body: %w", err)
	}
	if err := requireSignedModel(request, model); err != nil {
		return nil, fmt.Errorf("%w: %w", errRequestRefused, err)
	}
	if err := requireInlineMedia(request); err != nil {
		return nil, fmt.Errorf("%w: %w", errRequestRefused, err)
	}
	// An out-of-range stop id crashes the node, so the gateway's check is not trusted. Resolved only for a request with stop ids: the lookup can block on the chain.
	if !completionapi.HasStopTokenIDs(request) {
		return modified, nil
	}
	knownVocabularySize := vocabularySize()
	err = completionapi.ValidateStopTokenIDs(request, knownVocabularySize)
	if err != nil && knownVocabularySize > 0 {
		return nil, fmt.Errorf("%w: %w", errRequestRefused, err)
	}
	if err != nil {
		return nil, err
	}
	return modified, nil
}

// requireSignedModel refuses a body that names another model than the one the inference is signed and priced for: the node locked for the signed model does not serve it.
func requireSignedModel(request map[string]any, signedModel string) error {
	model, isNamed := request["model"]
	if !isNamed || model == nil || model == "" || model == signedModel {
		return nil
	}
	return fmt.Errorf("model must be %q, the one the inference is signed for", signedModel)
}

// requireInlineMedia refuses media the ML node would fetch or take from its cache: the host would open a connection the client chose, and a validator could be shown another file.
func requireInlineMedia(request map[string]any) error {
	messages, _ := request["messages"].([]any)
	for messageIndex, rawMessage := range messages {
		message, _ := rawMessage.(map[string]any)
		parts, _ := message["content"].([]any)
		for partIndex, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			for key, value := range part {
				isLink := strings.HasSuffix(key, contentPartURLSuffix) && !isInlineMedia(value)
				if value != nil && (isLink || key == contentPartCacheIDKey) {
					return fmt.Errorf("messages[%d].content[%d].%s: %w", messageIndex, partIndex, key, errLinkedMedia)
				}
			}
		}
	}
	return nil
}

func hasLinkedMedia(prompt []byte) bool {
	var request map[string]any
	return json.Unmarshal(prompt, &request) == nil && requireInlineMedia(request) != nil
}

func isInlineMedia(value any) bool {
	if object, isObject := value.(map[string]any); isObject {
		value = object["url"]
	}
	url, _ := value.(string)
	return len(url) >= len(inlineMediaScheme) && strings.EqualFold(url[:len(inlineMediaScheme)], inlineMediaScheme)
}

// refuseRequest answers a request the ML node must not see, in the shape of the node's own refusal.
func refuseRequest(req devshardpkg.ExecuteRequest, cause error) (*processedExecutionResponse, error) {
	body, err := json.Marshal(map[string]any{"error": map[string]any{
		"code":    http.StatusBadRequest,
		"message": cause.Error(),
		"param":   nil,
		"type":    refusalErrorType,
	}})
	if err != nil {
		return nil, fmt.Errorf("encode refusal: %w", err)
	}
	return answerWithError(req, body)
}

// answerWithError relays an error of the host's own to the caller and makes it the whole stored response.
func answerWithError(req devshardpkg.ExecuteRequest, body []byte) (*processedExecutionResponse, error) {
	if req.ResponseWriter != nil {
		if err := writeStoredResponse(req.ResponseWriter, body); err != nil {
			logging.Warn("the caller stopped reading an error answer, finishing the inference without it",
				"inference_id", req.InferenceID, "error", err)
		}
	}
	return refusedResponse(body)
}

// refusedResponse is what a finish at zero cost commits to for an error in the plain form.
func refusedResponse(body []byte) (*processedExecutionResponse, error) {
	served, err := completionapi.StripForGateway(body)
	if err != nil {
		return nil, fmt.Errorf("error answer served view: %w", err)
	}
	responseHash, servedHash := sha256.Sum256(body), sha256.Sum256(served)
	return &processedExecutionResponse{responseHash: responseHash[:], servedHash: servedHash[:], responseBody: body}, nil
}

// validateRefusal votes on a stored refusal. It stands when this host refuses the request too, by the shared check or by its own ML node, which gets the body the executor's node got.
func (v *Validator) validateRefusal(ctx context.Context, req devshardpkg.ValidateRequest, epochID uint64, prompt []byte) (*devshardpkg.ValidateResult, error) {
	if req.InputTokens > 0 || req.OutputTokens > 0 {
		return &devshardpkg.ValidateResult{Reason: refusalClaimsTokensReason}, nil
	}
	prepared, err := prepareNodeRequest(prompt, req.Model, req.InferenceID, v.chainParams.LogprobsMode(), func() int {
		return v.vocabularySizes.Resolve(ctx, epochID, req.Model)
	})
	if errors.Is(err, errRequestRefused) {
		return &devshardpkg.ValidateResult{Valid: true}, nil
	}
	if err != nil {
		return nil, observability.Classify(observability.ReasonValidationBuildErr, observability.WhereRuntimeValidate, err)
	}
	resp, err := v.executeMLRequest(ctx, req.Model, req.EscrowID, prepared.NewBody)
	if err != nil {
		return nil, classifyExecuteValidationErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(completionapi.NewCappedResponseReader(resp.Body))
	if err != nil {
		return nil, observability.Classify(observability.ReasonValidationReadErr, observability.WhereRuntimeValidate, err)
	}
	statusCode, body, err := commonvalidation.NormalizeReplayStream(resp.StatusCode, body)
	if err != nil {
		return nil, observability.Classify(observability.ReasonValidationReadErr, observability.WhereRuntimeValidate, err)
	}
	if completionapi.IsRefusalStatus(statusCode) || completionapi.IsRequestRefusal(body) {
		return &devshardpkg.ValidateResult{Valid: true}, nil
	}
	if statusCode == http.StatusOK && hasGeneratedTokens(body) {
		return &devshardpkg.ValidateResult{Reason: refusalServableReason}, nil
	}
	return nil, observability.Classify(observability.ReasonValidateErr, observability.WhereRuntimeValidate,
		fmt.Errorf("check a refusal: the ML node answered %d without a completion", statusCode))
}

// hasGeneratedTokens tells an answer from an error sent with status 200: an overloaded node says nothing about the request.
func hasGeneratedTokens(body []byte) bool {
	response, err := commonvalidation.ParseReplayResponse(body)
	if err != nil {
		return false
	}
	usage, err := response.GetUsage()
	return err == nil && usage.CompletionTokens > 0
}
