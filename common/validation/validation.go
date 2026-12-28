package validation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"common/completionapi"
	"common/logging"

	"github.com/productscience/inference/api/inference/inference"
	"github.com/productscience/inference/x/inference/types"
	"github.com/shopspring/decimal"
)

const (
	// replayTokenIDLimit is the exclusive token id bound used when the model's vocab size is unknown; it sits above any real vocab.
	replayTokenIDLimit = 9_999_999
	// maxReplayTopTokensPerPosition is the vLLM plugin's per-position top_tokens limit; wider positions are rejected before replay.
	maxReplayTopTokensPerPosition = 64
)

// ErrPayloadUnavailable indicates payloads could not be retrieved after all retries
// and the inference is post-upgrade (no on-chain fallback available).
var ErrPayloadUnavailable = errors.New("payload unavailable after all retries")

// ValidationResult is the interface for all validation outcomes.
type ValidationResult interface {
	GetInferenceId() string

	GetValidationResponseBytes() []byte

	IsSuccessful() bool
}

// BaseValidationResult holds common fields for validation results.
type BaseValidationResult struct {
	InferenceId   string
	ResponseBytes []byte
}

func (r BaseValidationResult) GetInferenceId() string {
	return r.InferenceId
}

func (r BaseValidationResult) GetValidationResponseBytes() []byte {
	return r.ResponseBytes
}

// DifferentLengthValidationResult is returned when logit lengths differ.
type DifferentLengthValidationResult struct {
	BaseValidationResult
}

func (DifferentLengthValidationResult) IsSuccessful() bool {
	return false
}

// DifferentTokensValidationResult is returned when tokens differ.
type DifferentTokensValidationResult struct {
	BaseValidationResult
}

func (DifferentTokensValidationResult) IsSuccessful() bool {
	return false
}

// SimilarityValidationResult holds a cosine similarity value.
type SimilarityValidationResult struct {
	BaseValidationResult
	Value float64
}

// LegacySimilarityThreshold is the historical default pass bar used when no
// per-model threshold is available. Prefer SimilarityPassesThreshold with an
// explicit model threshold from chain/runtime config.
const LegacySimilarityThreshold = 0.99

// SimilarityPassesThreshold reports whether similarity clears the pass bar.
func SimilarityPassesThreshold(similarity, threshold float64) bool {
	return similarity > threshold
}

// DecimalToFloat converts a cosmos LegacyDec encoded as value * 10^exponent.
func DecimalToFloat(value int64, exponent int32) float64 {
	return float64(value) * math.Pow(10, float64(exponent))
}

func (r SimilarityValidationResult) IsSuccessful() bool {
	return SimilarityPassesThreshold(r.Value, LegacySimilarityThreshold)
}

// InvalidInferenceResult represents a validation failure with a reason.
type InvalidInferenceResult struct {
	InferenceId string
	Reason      string
	Error       error
}

func (r InvalidInferenceResult) IsSuccessful() bool {
	return false
}

func (r InvalidInferenceResult) GetInferenceId() string {
	return r.InferenceId
}

func (r InvalidInferenceResult) GetValidationResponseBytes() []byte {
	return []byte{}
}

const emptySentinelToken = "<EMPTY>"

// IsEmptySentinelTokens reports whether the enforced tokens contain only the empty sentinel.
func IsEmptySentinelTokens(et completionapi.EnforcedTokens) bool {
	for _, t := range et.Tokens {
		if t.Token == emptySentinelToken {
			return true
		}
	}
	return false
}

// HasNonNumericTokens reports whether any token ID in the enforced tokens is non-numeric.
func HasNonNumericTokens(et completionapi.EnforcedTokens) bool {
	for _, t := range et.Tokens {
		n, err := strconv.Atoi(t.Token)
		if err != nil || n < 0 {
			return true
		}
		for _, topToken := range t.TopTokens {
			n, err := strconv.Atoi(topToken)
			if err != nil || n < 0 {
				return true
			}
		}
	}
	return false
}

// hasUnreplayableTokens reports whether replaying the enforced tokens would crash or be refused by the validator node.
func hasUnreplayableTokens(enforcedTokens completionapi.EnforcedTokens, tokenIDLimit int) bool {
	for _, enforcedToken := range enforcedTokens.Tokens {
		tokenID, err := strconv.Atoi(enforcedToken.Token)
		if err != nil || tokenID >= tokenIDLimit || len(enforcedToken.TopTokens) > maxReplayTopTokensPerPosition {
			return true
		}
	}
	return false
}

// rejectsEnforcedTokens reports whether a vLLM error body blames exactly the enforced_tokens field (the plugin's vocab check).
func rejectsEnforcedTokens(body []byte) bool {
	var errorBody struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &errorBody) == nil && errorBody.Error.Param == "enforced_tokens"
}

var (
	errReplayStreamIncomplete = errors.New("validator replay stream ended without [DONE]")
	errReplayStreamNoUsage    = errors.New("validator replay stream carried no usage")
	errReplayStreamFailed     = errors.New("validator replay stream failed")
)

func replayDataLines(body []byte) ([]string, bool) {
	var lines []string
	for _, raw := range strings.Split(string(body), "\n") {
		line := strings.TrimRight(raw, "\r")
		switch {
		case line == "", strings.HasPrefix(line, completionapi.CommentPrefix):
			continue
		case strings.HasPrefix(line, completionapi.DataField):
			lines = append(lines, line)
		case strings.HasPrefix(line, completionapi.EventField), strings.HasPrefix(line, completionapi.IDField), strings.HasPrefix(line, completionapi.RetryField):
			continue
		case len(lines) == 0:
			return nil, false
		default:
			lines = append(lines, line)
		}
	}
	return lines, len(lines) > 0
}

func replayDataPayload(line string) string {
	payload, isData := completionapi.CutDataPayload(line)
	if !isData {
		return ""
	}
	return payload
}

func replayStreamErrorStatus(code json.RawMessage) int {
	var number float64
	if json.Unmarshal(code, &number) == nil {
		return int(number)
	}
	var text string
	if json.Unmarshal(code, &text) == nil {
		if parsed, err := strconv.Atoi(text); err == nil {
			return parsed
		}
	}
	return 0
}

func NormalizeReplayStream(statusCode int, body []byte) (int, []byte, error) {
	if statusCode != http.StatusOK {
		return statusCode, body, nil
	}
	lines, isStream := replayDataLines(body)
	if !isStream {
		return statusCode, body, nil
	}
	for _, line := range lines {
		var event struct {
			Error  json.RawMessage `json:"error"`
			Object string          `json:"object"`
			Code   json.RawMessage `json:"code"`
		}
		payload := replayDataPayload(line)
		if json.Unmarshal([]byte(payload), &event) != nil {
			continue
		}
		var errorObject json.RawMessage
		var code json.RawMessage
		switch {
		case len(event.Error) > 0 && string(event.Error) != "null":
			errorObject = event.Error
			var nested struct {
				Code json.RawMessage `json:"code"`
			}
			_ = json.Unmarshal(event.Error, &nested)
			code = nested.Code
		case event.Object == "error":
			errorObject = json.RawMessage(payload)
			code = event.Code
		default:
			continue
		}
		errorBody, err := json.Marshal(map[string]json.RawMessage{"error": errorObject})
		if err != nil {
			return 0, nil, err
		}
		if rejectsEnforcedTokens(errorBody) {
			return http.StatusBadRequest, errorBody, nil
		}
		if status := replayStreamErrorStatus(code); status >= 400 && status < 500 {
			return status, errorBody, nil
		}
		return 0, nil, fmt.Errorf("%w: %s", errReplayStreamFailed, payload)
	}
	if !completionapi.IsExactDonePayload(replayDataPayload(lines[len(lines)-1])) {
		return 0, nil, errReplayStreamIncomplete
	}
	if _, err := parseReplayResponse(body); err != nil {
		return 0, nil, err
	}
	return statusCode, body, nil
}

func parseReplayResponse(body []byte) (completionapi.CompletionResponse, error) {
	lines, isStream := replayDataLines(body)
	if !isStream {
		return completionapi.NewCompletionResponseFromBytes(body)
	}
	response, err := completionapi.NewCompletionResponseFromLines(lines)
	if err != nil {
		return nil, err
	}
	for _, chunk := range response.(*completionapi.StreamedCompletionResponse).Resp.Data {
		if !chunk.Usage.IsEmpty() {
			return response, nil
		}
	}
	return nil, errReplayStreamNoUsage
}

func validationReplaySeed(inferenceID string) int32 {
	parsed, err := strconv.ParseUint(inferenceID, 10, 64)
	if err != nil {
		return 0
	}
	if parsed > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(parsed)
}

// TokenCountInflated reports whether claimed token usage exceeds validation replay
// by more than the v2 tolerance (3 tokens).
func TokenCountInflated(claimed, validation uint64) bool {
	const tokenCountTolerance uint64 = 3
	return claimed > validation && claimed-validation > tokenCountTolerance
}

// CompareLogitsWithPolicy compares original and validation logits under policy.
func CompareLogitsWithPolicy(
	originalLogits, validationLogits []completionapi.Logprob,
	baseComparisonResult BaseValidationResult,
	policy ScoringPolicy,
	logprobsMode string,
) ValidationResult {
	if mismatch := compareTokens(originalLogits, validationLogits, baseComparisonResult); mismatch != nil {
		return mismatch
	}
	return shortOutputVerdict(originalLogits, validationLogits, policy, logprobsMode, baseComparisonResult)
}

func compareTokens(
	originalLogits []completionapi.Logprob,
	validationLogits []completionapi.Logprob,
	baseComparisonResult BaseValidationResult,
) ValidationResult {
	if len(originalLogits) != len(validationLogits) {
		logging.Warn("Different length of logits", types.Validation, "inferenceId", baseComparisonResult.InferenceId, "originalLogits", originalLogits, "validationLogits", validationLogits, "lengthOriginal", len(originalLogits), "lengthValidation", len(validationLogits))
	}
	if len(validationLogits) < len(originalLogits) {
		logging.Warn("Validation logits are shorter than original logits", types.Validation, "inferenceId", baseComparisonResult.InferenceId, "originalLogits", originalLogits, "validationLogits", validationLogits, "lengthOriginal", len(originalLogits), "lengthValidation", len(validationLogits))
		return &DifferentLengthValidationResult{baseComparisonResult}
	}

	for i := range originalLogits {
		o := originalLogits[i]
		v := validationLogits[i]
		if o.Token != v.Token {
			logging.Error("Different tokens in logits", types.Validation, "inferenceId", baseComparisonResult.InferenceId, "originalLogits", originalLogits, "validationLogits", validationLogits)
			return &DifferentTokensValidationResult{baseComparisonResult}
		}
	}
	return nil
}

// maxPositionTerm is the supremum of a single token's contribution: |a-b|/(1e-6+|a|+|b|)/2 stays
// below 0.5 for finite a,b, so a non-finite (untrusted) executor logprob is scored at this maximum.
const maxPositionTerm = 0.5

func positionDistance(
	originalLogprobs []completionapi.TopLogprobs,
	validationLogprobs []completionapi.TopLogprobs,
) (float64, error) {
	if len(originalLogprobs) == 0 || len(validationLogprobs) == 0 {
		return 0.0, fmt.Errorf("empty logprobs provided")
	}
	distance := 0.0

	originalLogprobMap := make(map[string]float64)
	for _, o := range originalLogprobs {
		originalLogprobMap[o.Token] = o.Logprob
	}
	sortedLogprobs := make([]float64, 0, len(originalLogprobMap))
	for _, logprob := range originalLogprobMap {
		sortedLogprobs = append(sortedLogprobs, logprob)
	}

	sort.Float64s(sortedLogprobs)

	var minOriginalLogprob1, minOriginalLogprob2 float64
	if len(sortedLogprobs) >= 2 {
		minOriginalLogprob1 = sortedLogprobs[0]
		minOriginalLogprob2 = sortedLogprobs[1]
	} else if len(sortedLogprobs) == 1 {
		minOriginalLogprob1 = sortedLogprobs[0]
		minOriginalLogprob2 = minOriginalLogprob1 - 100.0
	}

	// Estimate the next logprob value (2 as fine)
	nextOriginalLogprob := minOriginalLogprob1 - (minOriginalLogprob2 - minOriginalLogprob1)

	for _, v := range validationLogprobs {
		originalLogprob, matched := originalLogprobMap[v.Token]
		if !matched {
			originalLogprob = nextOriginalLogprob
		}

		if math.IsInf(originalLogprob, 0) || math.IsNaN(originalLogprob) ||
			math.IsInf(v.Logprob, 0) || math.IsNaN(v.Logprob) {
			distance += maxPositionTerm
			continue
		}

		denom := 1e-6 + math.Abs(v.Logprob) + math.Abs(originalLogprob)
		distance += math.Abs(v.Logprob-originalLogprob) / denom / 2.0
	}

	return distance / float64(len(validationLogprobs)), nil
}

var zero = inference.Decimal{Value: 0, Exponent: 0}

// DecimalFromFloat converts a float64 to an inference.Decimal.
func DecimalFromFloat(f float64) *inference.Decimal {
	d := decimal.NewFromFloat(f)
	return &inference.Decimal{Value: d.CoefficientInt64(), Exponent: d.Exponent()}
}

// ExecuteValidation builds and executes a validation request from stored payloads,
// then compares logits. execute receives the constructed JSON body and should POST
// it to the validator's ML node; the response is compared against the original.
// claimedInputTokens and claimedOutputTokens are what the executor reported; if
// the validator's re-execution uses fewer tokens, validation checks for inflation.
// DeepSeek V4 Flash 0731 permits the known 78/79-token input prefix difference.
// Pass 0 for both to skip the token count check.
// vocabularySize bounds enforced token ids before replay; pass 0 when unknown to use replayTokenIDLimit.
func ExecuteValidation(
	ctx context.Context,
	inferenceID string,
	promptPayload []byte,
	responsePayload []byte,
	execute func(ctx context.Context, body []byte) (*http.Response, error),
	claimedInputTokens, claimedOutputTokens uint64,
	logprobsMode string,
	vocabularySize int,
) (ValidationResult, error) {
	return ExecuteValidationWithPolicy(ctx, inferenceID, promptPayload, responsePayload, execute,
		claimedInputTokens, claimedOutputTokens, logprobsMode, vocabularySize, DefaultShortOutputScoringPolicy)
}

// ExecuteValidationWithPolicy is ExecuteValidation under an explicit scoring policy.
func ExecuteValidationWithPolicy(
	ctx context.Context,
	inferenceID string,
	promptPayload []byte,
	responsePayload []byte,
	execute func(ctx context.Context, body []byte) (*http.Response, error),
	claimedInputTokens, claimedOutputTokens uint64,
	logprobsMode string,
	vocabularySize int,
	scoring ScoringPolicy,
) (ValidationResult, error) {
	clientFault := completionapi.IsClientFaultErrorResponse(responsePayload)
	if clientFault {
		if claimedInputTokens > 0 || claimedOutputTokens > 0 {
			logging.Warn("validation failed: client fault response billed tokens", types.Validation,
				"inferenceId", inferenceID, "claimedInput", claimedInputTokens, "claimedOutput", claimedOutputTokens)
			return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "Client fault response billed tokens."}, nil
		}
	}

	if vocabularySize <= 0 && completionapi.RequestNeedsVocabulary(promptPayload) {
		return nil, completionapi.ErrVocabularyUnknown
	}

	if clientFault {
		return replayClientFault(ctx, inferenceID, promptPayload, execute, logprobsMode, vocabularySize)
	}

	var requestMap map[string]interface{}
	modifiedRequest, err := completionapi.ModifyRequestBodyForVocabulary(
		promptPayload,
		validationReplaySeed(inferenceID),
		logprobsMode,
		vocabularySize,
	)
	if err != nil {
		return &InvalidInferenceResult{inferenceID, "Failed to modify promptPayload.", err}, nil
	}
	if err := json.Unmarshal(modifiedRequest.NewBody, &requestMap); err != nil {
		return &InvalidInferenceResult{inferenceID, "Failed to unmarshal promptPayload.", err}, nil
	}

	originalResponse, err := UnmarshalResponsePayload(responsePayload)
	if err != nil {
		return &InvalidInferenceResult{inferenceID, "Failed to unmarshal responsePayload.", err}, nil
	}

	enforcedTokens, err := originalResponse.GetEnforcedTokens()
	if err != nil {
		return &InvalidInferenceResult{inferenceID, "Failed to get enforced tokens.", err}, nil
	}

	isEmptySentinel := IsEmptySentinelTokens(enforcedTokens)

	if !isEmptySentinel && HasNonNumericTokens(enforcedTokens) {
		logging.Warn("Executor response contains non-numeric token strings in logprobs instead of token IDs", types.Validation,
			"inferenceId", inferenceID)
		return &InvalidInferenceResult{inferenceID, "Logprobs contain decoded text instead of numeric token IDs.", nil}, nil
	}

	tokenIDLimit := replayTokenIDLimit
	if vocabularySize > 0 {
		tokenIDLimit = vocabularySize
	}
	if !isEmptySentinel && hasUnreplayableTokens(enforcedTokens, tokenIDLimit) {
		logging.Warn("validation failed: enforced tokens exceed the replay limits, not sent to the validator node", types.Validation,
			"inferenceId", inferenceID)
		return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "Enforced tokens exceed the replay limits."}, nil
	}

	if !isEmptySentinel {
		if maxTokens, err := completionapi.EffectiveMaxTokens(modifiedRequest.NewBody); err == nil && uint64(len(enforcedTokens.Tokens)) > maxTokens {
			logging.Warn("validation failed: more output positions than max_tokens, not sent to the validator node", types.Validation,
				"inferenceId", inferenceID, "positions", len(enforcedTokens.Tokens), "maxTokens", maxTokens)
			return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "More output positions than max_tokens."}, nil
		}
	}

	stopTokenIDs := completionapi.StopTokenIDsOf(requestMap)
	// Runs for the empty-sentinel replay too: both forward stop_token_ids to the node.
	if err := completionapi.ValidateStopTokenIDs(requestMap, vocabularySize); err != nil {
		if vocabularySize > 0 {
			return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "stop_token_ids outside the model vocabulary.", Error: err}, nil
		}
		// Unknown vocab on this validator is not the executor's fault: replay without the ids so
		// the node cannot index out of range, and keep the stop-before-end check below.
		delete(requestMap, "stop_token_ids")
	}

	if isEmptySentinel {
		logging.Info("Detected empty sentinel response; replaying prompt without enforced tokens to verify executor failure", types.Validation,
			"inferenceId", inferenceID)
		delete(requestMap, "enforced_tokens")
	} else {
		requestMap["enforced_tokens"] = enforcedTokens
	}
	requestMap["stream"] = true
	requestMap["stream_options"] = map[string]interface{}{"include_usage": true}
	requestMap["skip_special_tokens"] = false

	requestBody, err := json.Marshal(requestMap)
	if err != nil {
		return nil, err
	}

	resp, err := execute(ctx, requestBody)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBodyBytes, err := io.ReadAll(completionapi.NewCappedResponseReader(resp.Body))
	if err != nil {
		return nil, err
	}
	statusCode, respBodyBytes, err := NormalizeReplayStream(resp.StatusCode, respBodyBytes)
	if err != nil {
		return nil, err
	}

	if statusCode == http.StatusBadRequest && rejectsEnforcedTokens(respBodyBytes) {
		logging.Warn("validation failed: validator node rejected the executor's enforced tokens", types.Validation,
			"inferenceId", inferenceID, "status", statusCode)
		return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "Enforced tokens rejected by validator node."}, nil
	}

	// A 4xx (400/422) from the validator's own re-execution means the validator
	// could not process the executor-supplied request (e.g. the original inference
	// failed on upstream payload rejection, or a validator on an older version
	// cannot re-execute it). Mainnet treats this as autopass (warn + pass), not
	// invalid: absent proof the executor cheated, it is not punished. Keep mainnet
	// semantics and rely on the warn logs to surface any cases worth marking
	// invalid later. Ref: decentralized-api/internal/validation/inference_validation.go (~944).
	if statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity {
		logging.Warn("validator re-execution rejected payload; treating validation as passed (mainnet 4xx autopass)",
			types.Validation, "inferenceId", inferenceID, "status", statusCode)
		return &SimilarityValidationResult{
			BaseValidationResult: BaseValidationResult{InferenceId: inferenceID, ResponseBytes: []byte{}},
			Value:                1.0,
		}, nil
	}

	logging.Debug("responseValidation", types.Validation, "validation", string(respBodyBytes))
	responseValidation, err := parseReplayResponse(respBodyBytes)
	if err != nil {
		logging.Error("Failed to unmarshal responseValidation", types.Validation, "id", inferenceID, "error", err)
		return nil, err
	}

	if isEmptySentinel && statusCode == http.StatusOK {
		logging.Warn("Executor returned error but validator successfully served the prompt", types.Validation,
			"inferenceId", inferenceID)
		return &InvalidInferenceResult{inferenceID, "Executor returned error but prompt is servable.", nil}, nil
	}

	if validationUsage, err := responseValidation.GetUsage(); err == nil {
		inputInflated := TokenCountInflated(claimedInputTokens, validationUsage.PromptTokens)
		suspectedCause := ""
		if inputInflated {
			var exempt bool
			exempt, suspectedCause = handleDeepSeekFormatterException(inferenceID, requestMap, claimedInputTokens, claimedOutputTokens, validationUsage)
			inputInflated = !exempt
		}
		if inputInflated || TokenCountInflated(claimedOutputTokens, validationUsage.CompletionTokens) {
			logging.Warn("validation failed: inflated token counts", types.Validation,
				"inferenceId", inferenceID,
				"claimedInput", claimedInputTokens, "validationInput", validationUsage.PromptTokens,
				"claimedOutput", claimedOutputTokens, "validationOutput", validationUsage.CompletionTokens,
				"suspected_cause", suspectedCause, "resolution", "invalid")
			return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "Inflated token counts."}, nil
		}
	}

	originalLogits := originalResponse.ExtractLogits()
	validationLogits := responseValidation.ExtractLogits()
	baseResult := BaseValidationResult{InferenceId: inferenceID, ResponseBytes: respBodyBytes}
	// CompareLogitsWithPolicy short-circuits to perfect similarity (1.0) when the ORIGINAL
	// logits are empty, so an executor that stored a response with no logprobs
	// would always pass. Reject only the asymmetric case (exactly one side empty):
	// the executor's output cannot be verified against the validator's
	// re-execution.
	//
	// Both-empty intentionally autopasses (unlike mainnet's || fail-closed guard):
	// legitimate reasoning-burn empties (e.g. Kimi-K2.6, finish_reason=length)
	// still match. Keep warn+pass for now and gather logs before deciding whether
	// to fail-close or require an explicit "legitimate empty" shape.
	if (len(originalLogits) == 0) != (len(validationLogits) == 0) {
		logging.Warn("validation failed: logit presence mismatch between original and validation response",
			types.Validation,
			"inferenceId", inferenceID,
			"originalLogits", len(originalLogits),
			"validationLogits", len(validationLogits),
		)
		return &InvalidInferenceResult{
			InferenceId: inferenceID,
			Reason:      "Logit presence mismatch between original and validation response.",
		}, nil
	}
	if len(originalLogits) == 0 {
		logging.Warn("both original and validation logits empty; treating validation as passed (both-empty autopass)",
			types.Validation,
			"inferenceId", inferenceID,
		)
	}

	return shortOutputChecks(inferenceID, requestMap, originalLogits, validationLogits,
		stopTokenIDs, isEmptySentinel, baseResult, scoring, logprobsMode), nil
}

// shortOutputChecks enforces a caller min_tokens on the output length and that a requested stop id
// only ends the output, then scores the output under the short-output rule.
func shortOutputChecks(
	inferenceID string,
	requestMap map[string]interface{},
	originalLogits, validationLogits []completionapi.Logprob,
	stopTokenIDs map[string]struct{},
	isEmptySentinel bool,
	baseResult BaseValidationResult,
	scoring ScoringPolicy,
	logprobsMode string,
) ValidationResult {
	if !isEmptySentinel && len(originalLogits) > 0 {
		if minTokens := completionapi.MinTokensOf(requestMap); minTokens > 0 && len(originalLogits) < minTokens {
			logging.Warn("validation failed: output below the requested min_tokens", types.Validation,
				"inferenceId", inferenceID, "outputTokens", len(originalLogits), "minTokens", minTokens)
			return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "Output shorter than the requested min_tokens."}
		}
		if stopTokenBeforeEnd(originalLogits, stopTokenIDs) {
			logging.Warn("validation failed: output continues past a requested stop token", types.Validation, "inferenceId", inferenceID)
			return &InvalidInferenceResult{InferenceId: inferenceID, Reason: "Output continues past a requested stop token."}
		}
	}

	return CompareLogitsWithPolicy(originalLogits, validationLogits, baseResult, scoring.ForRequest(requestMap), logprobsMode)
}

var errClientFaultReplayServed = errors.New("client fault replay served output")

type clientFaultReplayProcessor struct {
	completionapi.ResponseProcessor
}

func (p clientFaultReplayProcessor) ProcessStreamedResponse(line string) (string, error) {
	processed, err := p.ResponseProcessor.ProcessStreamedResponse(line)
	if err == nil && completionapi.StreamedLineProvesOutput(line) {
		return processed, errClientFaultReplayServed
	}
	return processed, err
}

func replayClientFault(
	ctx context.Context,
	inferenceID string,
	promptPayload []byte,
	execute func(ctx context.Context, body []byte) (*http.Response, error),
	logprobsMode string,
	vocabularySize int,
) (ValidationResult, error) {
	modifiedRequest, err := completionapi.ModifyRequestBodyForVocabulary(
		promptPayload,
		validationReplaySeed(inferenceID),
		logprobsMode,
		vocabularySize,
	)
	if err != nil {
		return &InvalidInferenceResult{inferenceID, "Failed to modify promptPayload.", err}, nil
	}
	resp, err := execute(ctx, modifiedRequest.NewBody)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	served := &InvalidInferenceResult{InferenceId: inferenceID, Reason: "Executor reported a client fault but the prompt is servable."}
	switch {
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
		_, _ = io.Copy(io.Discard, completionapi.NewCappedResponseReader(resp.Body))
		return confirmedClientFault(inferenceID, resp.StatusCode), nil
	case resp.StatusCode == http.StatusOK && completionapi.IsEventStream(resp):
		processor := completionapi.NewExecutorResponseProcessor(inferenceID, true)
		err := completionapi.ProcessHTTPResponse(resp, clientFaultReplayProcessor{ResponseProcessor: processor})
		if errors.Is(err, errClientFaultReplayServed) {
			logging.Warn("validation failed: executor reported a client fault but the validator served the prompt", types.Validation,
				"inferenceId", inferenceID)
			return served, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read client fault replay: %w", err)
		}
		payload, err := processor.GetResponseBytes()
		if err != nil {
			return nil, fmt.Errorf("read client fault replay: %w", err)
		}
		if completionapi.IsClientFaultErrorResponse(payload) {
			return confirmedClientFault(inferenceID, resp.StatusCode), nil
		}
		return nil, fmt.Errorf("client fault replay: validator stream carried no output")
	case resp.StatusCode == http.StatusOK:
		body, err := io.ReadAll(completionapi.NewCappedResponseReader(resp.Body))
		if err != nil {
			return nil, fmt.Errorf("read client fault replay: %w", err)
		}
		if completionapi.ResponseProvesOutput(body) {
			logging.Warn("validation failed: executor reported a client fault but the validator served the prompt", types.Validation,
				"inferenceId", inferenceID)
			return served, nil
		}
		return nil, fmt.Errorf("client fault replay: validator response carried no output")
	default:
		_, _ = io.Copy(io.Discard, completionapi.NewCappedResponseReader(resp.Body))
		return nil, fmt.Errorf("client fault replay: validator node returned status %d", resp.StatusCode)
	}
}

func confirmedClientFault(inferenceID string, status int) ValidationResult {
	logging.Info("executor client fault confirmed by validator replay", types.Validation,
		"inferenceId", inferenceID, "status", status)
	return &SimilarityValidationResult{
		BaseValidationResult: BaseValidationResult{InferenceId: inferenceID, ResponseBytes: []byte{}},
		Value:                1.0,
	}
}

func UnmarshalResponsePayload(responsePayload []byte) (completionapi.CompletionResponse, error) {
	resp, err := completionapi.NewCompletionResponseFromLinesFromResponsePayload(responsePayload)
	if err != nil {
		logging.Error("Failed to unmarshal responsePayload", types.Validation, "error", err)
	}
	switch resp.(type) {
	case *completionapi.StreamedCompletionResponse:
		logging.Debug("Unmarshalled responsePayload into StreamedResponse", types.Validation)
	case *completionapi.JsonCompletionResponse:
		logging.Debug("Unmarshalled responsePayload into JsonResponse", types.Validation)
	default:
		logging.Error("Failed to unmarshal responsePayload into StreamedResponse or JsonResponse", types.Validation)
	}
	return resp, err
}

// handleDeepSeekFormatterException checks two known DeepSeek V4 Flash 0731 issues.
// We expect these to be rare and caused by an old MLNode on either the executor
// or validator. These checks do not confirm which MLNode version is running.
//
//   - Extra instruction: old and new formatters can differ by 78 or 79 input tokens.
//     We allow this difference and log the exception. Output counts and logits
//     still go through the normal checks.
//   - Missing history: old formatters can leave out reasoning from earlier messages.
//     We suspect this when the input difference is larger, output counts match,
//     and the request contains earlier assistant reasoning. We log the suspected
//     cause but still reject the inference because the input histories are too
//     different to reliably compare model outputs.
func handleDeepSeekFormatterException(
	inferenceID string,
	request map[string]interface{},
	claimedInput, claimedOutput uint64,
	usage *completionapi.Usage,
) (exempt bool, suspectedCause string) {
	model, _ := request["model"].(string)
	if model != "deepseek-ai/DeepSeek-V4-Flash-0731" || claimedInput <= usage.PromptTokens {
		return false, ""
	}
	delta := claimedInput - usage.PromptTokens
	if delta == 78 || delta == 79 {
		logging.Warn("validation input usage exception applied", types.Validation,
			"inferenceId", inferenceID, "model", model,
			"exception", "deepseek_formatter_prefix", "input_delta", delta,
			"claimedInput", claimedInput, "validationInput", usage.PromptTokens,
			"resolution", "continue_validation")
		return true, ""
	}
	// A heuristic only: different thinking defaults can omit historical reasoning.
	if delta > 79 && claimedOutput == usage.CompletionTokens && hasAssistantReasoning(request) {
		return false, "deepseek_formatter_history"
	}
	return false, ""
}

// hasAssistantReasoning checks for history that thinking and chat modes may render differently.
func hasAssistantReasoning(request map[string]interface{}) bool {
	messages, _ := request["messages"].([]interface{})
	for _, raw := range messages {
		message, _ := raw.(map[string]interface{})
		if message["role"] != "assistant" {
			continue
		}
		reasoning, _ := message["reasoning_content"].(string)
		if reasoning != "" {
			return true
		}
	}
	return false
}
