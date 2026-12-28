package inference

import (
	"crypto/sha256"
	"strings"
	"testing"

	"common/completionapi"
	commonvalidation "common/validation"
	devshardpkg "devshard"

	"github.com/stretchr/testify/require"
)

func validateRequestFor(t *testing.T, prompt, stored []byte) devshardpkg.ValidateRequest {
	t.Helper()
	stripped, err := completionapi.StripForGateway(stored)
	require.NoError(t, err)
	promptHash := sha256.Sum256(prompt)
	responseHash := sha256.Sum256(stored)
	servedHash := sha256.Sum256(stripped)
	return devshardpkg.ValidateRequest{PromptHash: promptHash[:], ResponseHash: responseHash[:], ServedHash: servedHash[:]}
}

// Test flow:
//  1. Execute an inference and build the validate request from its prompt, stored payload and served view.
//  2. Apply the case's mutation: a served hash of another answer, no served hash, or a response hash of another payload.
//  3. Assert the untouched request passes and every mutation fails as an executor payload hash mismatch.
func TestFetchedPayloadHashes(t *testing.T) {
	prompt := []byte(streamingPrompt)
	stored := runServedInference(t, streamingPrompt, "text/event-stream", true, answeredChunks...).stored
	servedAnotherAnswer := runServedInference(t, streamingPrompt, "text/event-stream", true,
		strings.Replace(answeredChunks[0], `"content":"Hi"`, `"content":"Ho"`, 1), answeredChunks[1], answeredChunks[2]).stored

	for _, testCase := range []struct {
		name      string
		mutate    func(*devshardpkg.ValidateRequest)
		wantError bool
	}{
		{name: "both hashes bind the stored payload"},
		{name: "the served hash is not a strip of the stored payload", wantError: true, mutate: func(request *devshardpkg.ValidateRequest) {
			request.ServedHash = validateRequestFor(t, prompt, servedAnotherAnswer).ServedHash
		}},
		{name: "the finish carries no served hash", wantError: true, mutate: func(request *devshardpkg.ValidateRequest) {
			request.ServedHash = nil
		}},
		{name: "the stored payload is not the one finished", wantError: true, mutate: func(request *devshardpkg.ValidateRequest) {
			request.ResponseHash = validateRequestFor(t, prompt, servedAnotherAnswer).ResponseHash
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := validateRequestFor(t, prompt, stored)
			if testCase.mutate != nil {
				testCase.mutate(&request)
			}
			err := verifyFetchedPayloadHashes(request, prompt, stored)
			if !testCase.wantError {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, commonvalidation.ErrHashMismatch)
			require.ErrorIs(t, err, errExecutorPayloadFault)
		})
	}
}

// Test flow:
//  1. Execute a streamed inference with the case's logprobs request and optimization setting, keeping the prompt, the stored payload and the hashes the executor signed.
//  2. Hand the validator the executor's own response_hash and served_hash, not ones recomputed from the payload.
//  3. Assert both hash checks pass, so an unstripped stored payload still re-derives the served_hash its executor signed.
func TestFetchedPayloadHashesPassWhateverTheExecutorForwarded(t *testing.T) {
	for _, testCase := range []struct {
		name                string
		prompt              string
		optimizationEnabled bool
	}{
		{name: "optimization off, gateway did not ask for logprobs", prompt: streamingPrompt},
		{name: "optimization off, gateway asked for logprobs", prompt: streamingPromptAskingLogprobs},
		{name: "optimization on, gateway did not ask for logprobs", prompt: streamingPrompt, optimizationEnabled: true},
		{name: "optimization on, gateway asked for logprobs", prompt: streamingPromptAskingLogprobs, optimizationEnabled: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			inference := runServedInference(t, testCase.prompt, "text/event-stream", testCase.optimizationEnabled, answeredChunks...)
			promptHash := sha256.Sum256([]byte(testCase.prompt))
			request := devshardpkg.ValidateRequest{
				PromptHash:   promptHash[:],
				ResponseHash: inference.result.ResponseHash,
				ServedHash:   inference.result.ServedHash,
			}

			require.NoError(t, verifyFetchedPayloadHashes(request, []byte(testCase.prompt), inference.stored))
		})
	}
}

// Test flow:
//  1. Supply a valid record whose literal field name contains an escaped quote before logprobs.
//  2. Bind the served hash to the bytes an unchecked cut would produce.
//  3. Require the validator to report a served hash mismatch.
func TestFetchedPayloadHashesRejectCutInFieldName(t *testing.T) {
	prompt := []byte(streamingPrompt)
	stored := []byte(`{"events":["data: {\"name\u005c\"logprobs\":{},\"id\":\"x\"}"]}`)
	_, err := completionapi.NewCompletionResponseFromLinesFromResponsePayload(stored)
	require.NoError(t, err)
	request := validateRequestFor(t, prompt, stored)
	cutHash := sha256.Sum256([]byte(`{"events":["data: {\"name\u005c\"id\":\"x\"}"]}`))
	request.ServedHash = cutHash[:]

	err = verifyFetchedPayloadHashes(request, prompt, stored)
	require.ErrorIs(t, err, commonvalidation.ErrHashMismatch)
	require.ErrorIs(t, err, errExecutorPayloadFault)
}

// Test flow:
//  1. Supply a stream and a served hash that preserve the executor's field order.
//  2. Verify the hashes even though the full projection sorts the fields.
func TestFetchedPayloadHashesUseCutView(t *testing.T) {
	prompt := []byte(streamingPrompt)
	stored := []byte(`{"events":["data: {\"model\":\"m\",\"logprobs\":null,\"id\":\"x\"}"]}`)
	request := validateRequestFor(t, prompt, stored)
	cutHash := sha256.Sum256([]byte(`{"events":["data: {\"model\":\"m\",\"id\":\"x\"}"]}`))
	require.NotEqual(t, request.ServedHash, cutHash[:])
	request.ServedHash = cutHash[:]

	require.NoError(t, verifyFetchedPayloadHashes(request, prompt, stored))
}

// Test flow:
//  1. Supply a record whose cut bytes differ from the full projection the served hash was computed over.
//  2. Require the validator to fall back to the full projection.
func TestFetchedPayloadHashesFallBackWhenCutDiffers(t *testing.T) {
	prompt := []byte(streamingPrompt)
	stored := []byte(`{"events":["{\"id\":\"x\",\"logprobs\":null}"]}`)
	cut, ok := completionapi.CutLogprobs(stored)
	require.True(t, ok)
	request := validateRequestFor(t, prompt, stored)
	cutHash := sha256.Sum256(cut)
	require.NotEqual(t, request.ServedHash, cutHash[:])

	require.NoError(t, verifyFetchedPayloadHashes(request, prompt, stored))
}

// Test flow:
//  1. Execute an inference the ML node answers with one JSON body, which the cut does not take.
//  2. Hand the validator the executor's own hashes.
//  3. Require the full projection to accept them.
func TestFetchedPayloadHashesFallBackWhenCutRefuses(t *testing.T) {
	body := `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"logprobs":{"content":[{"token":"Hi","logprob":-0.1,"top_logprobs":[]}]}}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`
	inference := runServedInference(t, streamingPrompt, "application/json", true, body)
	require.Contains(t, string(inference.stored), `"logprobs"`)
	_, ok := completionapi.CutLogprobs(inference.stored)
	require.False(t, ok)
	promptHash := sha256.Sum256([]byte(streamingPrompt))
	request := devshardpkg.ValidateRequest{
		PromptHash:   promptHash[:],
		ResponseHash: inference.result.ResponseHash,
		ServedHash:   inference.result.ServedHash,
	}

	require.NoError(t, verifyFetchedPayloadHashes(request, []byte(streamingPrompt), inference.stored))
}
