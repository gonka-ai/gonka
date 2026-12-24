package inference

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"common/chain"
	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"

	"github.com/stretchr/testify/require"
)

const (
	nodeRefusal          = `{"error":{"message":"cannot identify image file","type":"BadRequestError","param":null,"code":400}}`
	nodeRefusalWithUsage = `{"error":{"message":"context length exceeded","type":"BadRequestError","param":null,"code":400},"usage":{"prompt_tokens":10,"completion_tokens":0}}`
	nodeUnprocessable    = `{"error":{"message":"bad field","type":"UnprocessableEntityError","param":null,"code":422}}`
	nodeCompletion       = `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"logprobs":{"content":[{"token":"42","logprob":-0.5,"top_logprobs":[{"token":"42","logprob":-0.5}]}]}}],"usage":{"prompt_tokens":7,"completion_tokens":1}}`

	streamedCompletion = "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"

	inlineImage = `{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}`
	linkedImage = `{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}`
)

func promptWithPart(part string) string {
	return `{"model":"m","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"what is it"},` + part + `]}]}`
}

func nodeAnswer(statusCode int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type executedPrompt struct {
	result    *devshardpkg.ExecuteResult
	err       error
	stored    []byte
	forwarded string
	nodeCalls int
}

func executePrompt(t *testing.T, prompt string, vocabularySize int, answer func() *http.Response) executedPrompt {
	t.Helper()
	store := &recordingPayloadStore{}
	toGateway := httptest.NewRecorder()
	executed := executedPrompt{}
	executed.result, executed.err = executeInference(context.Background(),
		devshardpkg.ExecuteRequest{InferenceID: 1, EscrowID: "e", Model: "m", Prompt: []byte(prompt), ResponseWriter: toGateway},
		store, 1,
		func(context.Context, string, []byte) (*http.Response, error) {
			executed.nodeCalls++
			return answer(), nil
		}, fixedChainParams{}, true, fixedVocabularySize(vocabularySize))
	executed.stored = store.responsePayload
	executed.forwarded = toGateway.Body.String()
	return executed
}

func requireZeroCostFinish(t *testing.T, executed executedPrompt) {
	t.Helper()
	require.NoError(t, executed.err)
	require.Zero(t, executed.result.InputTokens)
	require.Zero(t, executed.result.OutputTokens)
	storedHash := sha256.Sum256(executed.stored)
	require.Equal(t, storedHash[:], executed.result.ResponseHash)
	require.Contains(t, executed.forwarded, `"error"`)
	require.Contains(t, receivedSums(executed.forwarded), [32]byte(executed.result.ServedHash))

	recovered, err := resultFromStoredResponse(executed.stored)
	require.NoError(t, err, "a restart rebuilds the same finish from the stored refusal")
	require.Equal(t, executed.result.ResponseHash, recovered.ResponseHash)
	require.Equal(t, executed.result.ServedHash, recovered.ServedHash)
	require.Zero(t, recovered.InputTokens+recovered.OutputTokens)
}

// Test flow:
//  1. Execute a request the ML node refuses with 400 or 422, as JSON or as a stream of one error.
//  2. Assert the finish claims no tokens, also when the error body reports usage.
//  3. Assert the refusal is stored, relayed to the gateway and rebuilt by a recovery.
func TestARequestTheNodeRefusesFinishesAtZeroCost(t *testing.T) {
	for name, answer := range map[string]func() *http.Response{
		"400 without usage": func() *http.Response { return nodeAnswer(http.StatusBadRequest, "application/json", nodeRefusal) },
		"400 with usage": func() *http.Response {
			return nodeAnswer(http.StatusBadRequest, "application/json", nodeRefusalWithUsage)
		},
		"422": func() *http.Response {
			return nodeAnswer(http.StatusUnprocessableEntity, "application/json", nodeUnprocessable)
		},
		"a stream of one 400": func() *http.Response {
			return nodeAnswer(http.StatusOK, "text/event-stream", "data: "+nodeRefusal+"\n\ndata: [DONE]\n\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			executed := executePrompt(t, promptWithPart(inlineImage), 0, answer)
			requireZeroCostFinish(t, executed)
			require.Equal(t, 1, executed.nodeCalls)
		})
	}
}

// Test flow:
//  1. Execute a request the ML node fails for a reason of its own: auth, a missing model, a rate limit, a crash.
//  2. Assert there is no finish, so the host still answers for the inference.
func TestANodeFailureIsNotARefusal(t *testing.T) {
	for _, code := range []string{"401", "404", "429", "500"} {
		t.Run(code, func(t *testing.T) {
			body := `{"error":{"message":"no","type":"Error","param":null,"code":` + code + `}}`
			executed := executePrompt(t, streamingPrompt, 0, func() *http.Response {
				return nodeAnswer(http.StatusOK, "application/json", body)
			})
			require.Error(t, executed.err)
			require.Nil(t, executed.result)
			require.Empty(t, executed.stored)
		})
	}
}

// Test flow:
//  1. Execute requests no host may run: linked media, a cache id, a malformed body, a stop id outside the vocabulary.
//  2. Assert the ML node never sees them and each finishes at zero cost.
func TestARequestNoHostMayRunNeverReachesTheNode(t *testing.T) {
	for name, prompt := range map[string]string{
		"image link":                  promptWithPart(linkedImage),
		"image link as a string":      promptWithPart(`{"type":"image_url","image_url":"http://10.0.0.1/admin"}`),
		"local file":                  promptWithPart(`{"type":"image_url","image_url":{"url":"file:///etc/passwd"}}`),
		"video link":                  promptWithPart(`{"type":"video_url","video_url":{"url":"HTTPS://example.com/cat.mp4"}}`),
		"audio link":                  promptWithPart(`{"type":"audio_url","audio_url":{"url":"http://example.com/cat.mp3"}}`),
		"link behind a leading space": promptWithPart(`{"type":"image_url","image_url":{"url":" http://example.com/cat.png"}}`),
		"link beside another type":    promptWithPart(`{"type":"input_image","image_url":"http://example.com/cat.png"}`),
		"media cache id":              promptWithPart(`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="},"uuid":"another-image"}`),
		"messages is not an array":    `{"model":"m","messages":"hi"}`,
		"another model than signed":   `{"model":"other","messages":[{"role":"user","content":"hi"}]}`,
		"stop id outside vocabulary":  `{"model":"m","stop_token_ids":[1000],"messages":[{"role":"user","content":"hi"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			executed := executePrompt(t, prompt, 1000, func() *http.Response {
				return nodeAnswer(http.StatusOK, "application/json", nodeCompletion)
			})
			require.Zero(t, executed.nodeCalls, "the ML node must not see the request")
			requireZeroCostFinish(t, executed)
		})
	}
}

// Test flow:
//  1. Execute requests with inline media, a null media field and a null cache id.
//  2. Assert each reaches the ML node and finishes with the tokens the node counted.
func TestInlineMediaReachesTheNode(t *testing.T) {
	for name, part := range map[string]string{
		"image":             inlineImage,
		"upper-case scheme": `{"type":"image_url","image_url":{"url":"DATA:image/png;base64,iVBORw0KGgo="}}`,
		"video":             `{"type":"video_url","video_url":{"url":"data:video/mp4;base64,AAAA"}}`,
		"null fields":       `{"type":"text","text":"x","image_url":null,"uuid":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			executed := executePrompt(t, promptWithPart(part), 0, func() *http.Response {
				return nodeAnswer(http.StatusOK, "application/json", nodeCompletion)
			})
			require.NoError(t, executed.err)
			require.Equal(t, 1, executed.nodeCalls)
			require.EqualValues(t, 7, executed.result.InputTokens)
			require.EqualValues(t, 1, executed.result.OutputTokens)
		})
	}
}

type validatedResponse struct {
	verdict  *devshardpkg.ValidateResult
	err      error
	replayed []byte
}

func validateStored(prompt, stored string, claimedInputTokens uint64, vocabularySize int, answer func() (*http.Response, error)) validatedResponse {
	return validateStoredClaim(prompt, stored, claimedInputTokens, faultReq(10).OutputTokens, vocabularySize, answer)
}

func validateStoredClaim(prompt, stored string, claimedInputTokens, claimedOutputTokens uint64, vocabularySize int, answer func() (*http.Response, error)) validatedResponse {
	validated := validatedResponse{}
	validator := newFaultTestValidator(10, true,
		func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
			return []byte(prompt), []byte(stored), nil
		},
		func(_ context.Context, _, _ string, body []byte) (*http.Response, error) {
			validated.replayed = body
			return answer()
		}, nil)
	validator.vocabularySizes = stubVocabularyResolver{vocabularySize: vocabularySize}
	request := faultReq(10)
	request.Model = "m"
	request.InputTokens, request.OutputTokens = claimedInputTokens, claimedOutputTokens
	validated.verdict, validated.err = validator.Validate(context.Background(), request)
	return validated
}

// Test flow:
//  1. Validate a stored refusal against a validator whose own node refuses, serves, or fails.
//  2. Assert the vote is valid only when this host refuses too, and there is no vote when its node cannot tell.
//  3. Assert a refusal that claims tokens is invalid without a replay.
func TestAValidatorChecksARefusalAgainstItsOwnNode(t *testing.T) {
	streamedRefusal, err := json.Marshal(map[string][]string{"events": {"data: " + nodeRefusal, "data: [DONE]"}})
	require.NoError(t, err)
	const nonStreamingPrompt = `{"model":"m","messages":[{"role":"user","content":[` + inlineImage + `]}]}`

	for name, testCase := range map[string]struct {
		prompt        string
		stored        string
		claimed       uint64
		status        int
		body          string
		nodeErr       error
		wantValid     bool
		wantErr       bool
		wantNoReplay  bool
		vocabularyMax int
	}{
		"own node refuses":                {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 400, body: nodeRefusal, wantValid: true},
		"own node refuses with 422":       {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 422, body: nodeUnprocessable, wantValid: true},
		"own node refuses inside a 200":   {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 200, body: nodeRefusal, wantValid: true},
		"streamed refusal":                {prompt: promptWithPart(inlineImage), stored: string(streamedRefusal), status: 400, body: nodeRefusal, wantValid: true},
		"own node refuses in a stream":    {prompt: promptWithPart(inlineImage), stored: string(streamedRefusal), status: 200, body: "data: " + nodeRefusal + "\n\ndata: [DONE]\n\n", wantValid: true},
		"own node serves":                 {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 200, body: nodeCompletion},
		"own node serves a stream":        {prompt: promptWithPart(inlineImage), stored: string(streamedRefusal), status: 200, body: streamedCompletion},
		"own node breaks off a stream":    {prompt: promptWithPart(inlineImage), stored: string(streamedRefusal), status: 200, body: strings.TrimSuffix(streamedCompletion, "data: [DONE]\n\n"), wantErr: true},
		"own node is overloaded":          {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 200, body: `{"error":{"message":"busy","code":503}}`, wantErr: true},
		"own node limits the rate":        {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 200, body: `{"error":{"message":"slow down","code":429}}`, wantErr: true},
		"own node answers nothing":        {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 200, wantErr: true},
		"another model than signed":       {prompt: `{"model":"other","messages":[]}`, stored: nodeRefusal, wantValid: true, wantNoReplay: true},
		"own node has no such model":      {prompt: nonStreamingPrompt, stored: nodeRefusal, status: 404, body: `{}`, wantErr: true},
		"own node is unavailable":         {prompt: nonStreamingPrompt, stored: nodeRefusal, nodeErr: errors.New("ml node 503"), wantErr: true},
		"refusal claims tokens":           {prompt: nonStreamingPrompt, stored: nodeRefusalWithUsage, claimed: 10, wantNoReplay: true},
		"linked media":                    {prompt: promptWithPart(linkedImage), stored: nodeRefusal, wantValid: true, wantNoReplay: true},
		"malformed body":                  {prompt: `{"messages":"hi"}`, stored: nodeRefusal, wantValid: true, wantNoReplay: true},
		"stop id outside vocabulary":      {prompt: `{"stop_token_ids":[1000],"messages":[]}`, stored: nodeRefusal, vocabularyMax: 1000, wantValid: true, wantNoReplay: true},
		"stop id with unknown vocabulary": {prompt: `{"stop_token_ids":[1000],"messages":[]}`, stored: nodeRefusal, wantErr: true, wantNoReplay: true},
	} {
		t.Run(name, func(t *testing.T) {
			validated := validateStored(testCase.prompt, testCase.stored, testCase.claimed, testCase.vocabularyMax, func() (*http.Response, error) {
				if testCase.nodeErr != nil {
					return nil, testCase.nodeErr
				}
				return nodeAnswer(testCase.status, "application/json", testCase.body), nil
			})
			require.Equal(t, testCase.wantNoReplay, validated.replayed == nil)
			if testCase.wantErr {
				require.Error(t, validated.err)
				require.Nil(t, validated.verdict)
				return
			}
			require.NoError(t, validated.err)
			require.Equal(t, testCase.wantValid, validated.verdict.Valid)
		})
	}
}

// Test flow:
//  1. Validate a stored refusal of a request that does not stream.
//  2. Assert the replay is the body the executor's node got: a field that is only refused without a stream stays refused.
func TestARefusalIsReplayedAsTheExecutorSentIt(t *testing.T) {
	const prompt = `{"model":"m","stream":false,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`
	sentByExecutor, err := prepareNodeRequest([]byte(prompt), "m", faultReq(10).InferenceID, "", fixedVocabularySize(0))
	require.NoError(t, err)

	validated := validateStored(prompt, nodeRefusal, 0, 0, func() (*http.Response, error) {
		return nodeAnswer(http.StatusBadRequest, "application/json", nodeRefusal), nil
	})

	require.NoError(t, validated.err)
	require.JSONEq(t, string(sentByExecutor.NewBody), string(validated.replayed))
}

// Test flow:
//  1. Validate a served answer to a request with a media link, which every host must refuse.
//  2. Assert the vote is invalid and the validator's node never gets the link.
func TestAValidatorNeverFollowsAMediaLink(t *testing.T) {
	validated := validateStored(promptWithPart(linkedImage), nodeCompletion, 7, 0, func() (*http.Response, error) {
		return nodeAnswer(http.StatusOK, "application/json", nodeCompletion), nil
	})

	require.NoError(t, validated.err)
	require.Nil(t, validated.replayed)
	require.False(t, validated.verdict.Valid)
	require.Equal(t, linkedMediaServedReason, validated.verdict.Reason)
}

// Test flow:
//  1. Execute a request with a media link on an engine, then one the ML node answers.
//  2. Assert only the answered one earns a validation credit.
func TestARequestRefusedWithoutANodeEarnsNoCredit(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, nodeCompletion)
	}))
	defer server.Close()
	nodes := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(context.Context, *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			return &nmgen.AcquireMLNodeResponse{LockId: "lock", NodeId: "node", Endpoint: server.URL}, nil
		},
	})
	engine, _, freeCredits := creditTestEngine(t, false, nodes, nil)
	engine.payloadStore, engine.chainParams, engine.phase = &memoryPayloads{}, fixedChainParams{}, new(chain.Phase)
	execute := func(inferenceID uint64, prompt string) {
		_, err := engine.Execute(context.Background(), devshardpkg.ExecuteRequest{InferenceID: inferenceID, EscrowID: "e", Model: "m", Prompt: []byte(prompt)})
		require.NoError(t, err)
	}

	execute(1, promptWithPart(linkedImage))
	require.Zero(t, hits.Load())
	require.Zero(t, freeCredits())

	execute(2, promptWithPart(inlineImage))
	require.EqualValues(t, 1, hits.Load())
	require.Equal(t, 1, freeCredits())
}
