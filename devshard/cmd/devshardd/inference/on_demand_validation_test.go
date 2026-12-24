package inference

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"common/completionapi"
	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/transport"
)

const (
	plainErrorAnswer    = `{"error":{"message":"the prompt is too long","type":"BadRequestError","code":400}}`
	plainVLLMError      = `{"object":"error","message":"the prompt is too long","type":"BadRequestError","code":400}`
	streamedErrorAnswer = `{"events":["data: {\"error\":{\"message\":\"the prompt is too long\",\"code\":400}}","data: [DONE]"]}`
	plainEmptyAnswer    = `{"id":"test","object":"chat.completion","choices":[]}`
	streamedEmptyAnswer = `{"events":["data: {\"id\":\"test\",\"choices\":[]}","data: [DONE]"]}`
)

func judgeStored(req devshardpkg.ValidateRequest, prompt, stored, replay string) (*devshardpkg.ValidateResult, error) {
	fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(prompt), []byte(stored), nil
	}
	executeML := func(context.Context, string, string, []byte) (*http.Response, error) {
		return nodeAnswer(http.StatusOK, "application/json", replay), nil
	}
	return newFaultTestValidator(10, true, fetch, executeML, nil).Validate(context.Background(), req)
}

// Test flow:
//  1. Store an error answer that claims no tokens, plain and streamed, and an empty answer without an error.
//  2. Run each as a sampled validation on a host whose node serves the prompt and expect "invalid", which is what every voter says.
//  3. Run each as an on-demand validation and expect no verdict for the errors, but still "invalid" for the empty answer and for an error that claims tokens.
func TestValidator_Validate_OnDemandValidationDoesNotJudgeAnError(t *testing.T) {
	tests := []struct {
		name         string
		stored       string
		outputTokens uint64
		judged       bool
	}{
		{name: "plain error", stored: plainErrorAnswer},
		{name: "plain error in the node's own shape", stored: plainVLLMError},
		{name: "streamed error", stored: streamedErrorAnswer},
		{name: "plain empty answer", stored: plainEmptyAnswer, judged: true},
		{name: "streamed empty answer", stored: streamedEmptyAnswer, judged: true},
		{name: "error that is charged for", stored: streamedErrorAnswer, outputTokens: 5, judged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := faultReq(10)
			req.InputTokens, req.OutputTokens = 0, tt.outputTokens

			sampled, err := judgeStored(req, `{"messages":[]}`, tt.stored, nodeCompletion)
			require.NoError(t, err)
			require.False(t, sampled.Valid)

			req.OnDemand = true
			requested, err := judgeStored(req, `{"messages":[]}`, tt.stored, nodeCompletion)
			if tt.judged {
				require.NoError(t, err)
				require.False(t, requested.Valid)
				return
			}
			require.Nil(t, requested)
			require.ErrorIs(t, err, devshardpkg.ErrValidationSkipped)
		})
	}
}

// Test flow:
//  1. Execute a request that ends in a refusal: a plain 400, a 400 inside a 200 event stream, and a media link the host refuses itself.
//  2. Assert the stored bytes read as an error answer that claims no tokens.
//  3. Send each to an on-demand validation on a host whose node serves the prompt, and expect a plain skip, which holds back no later sampled validation.
func TestValidator_Validate_OnDemandValidationDoesNotJudgeAStoredRefusal(t *testing.T) {
	for name, testCase := range map[string]struct {
		part, contentType, body string
		status                  int
	}{
		"plain":                   {part: inlineImage, status: http.StatusBadRequest, contentType: "application/json", body: nodeRefusal},
		"streamed":                {part: inlineImage, status: http.StatusOK, contentType: "text/event-stream", body: refusalStream},
		"refused by a validation": {part: linkedImage},
	} {
		t.Run(name, func(t *testing.T) {
			prompt := promptWithPart(testCase.part)
			executed := executePrompt(t, prompt, 0, func() *http.Response {
				return nodeAnswer(testCase.status, testCase.contentType, testCase.body)
			})
			require.NoError(t, executed.err)
			req := faultReq(10)
			req.Model, req.OnDemand = "m", true
			req.InputTokens, req.OutputTokens = executed.result.InputTokens, executed.result.OutputTokens
			require.True(t, completionapi.IsErrorAnswer(executed.stored), "stored %s", executed.stored)
			require.True(t, isUnpaidError(req, executed.stored))

			verdict, err := judgeStored(req, prompt, string(executed.stored), nodeCompletion)

			require.Nil(t, verdict)
			require.ErrorIs(t, err, devshardpkg.ErrValidationSkipped)
			require.NotErrorIs(t, err, devshardpkg.ErrValidationNotComparable)
		})
	}
}

// Test flow:
//  1. Execute a chat with a picture and one without, and send each answer to an on-demand validation.
//  2. Let the validating host's node repeat the answer, then report far fewer tokens than the answer claims.
//  3. Expect "valid" and then "invalid" for both, and the picture in the request the node gets.
func TestValidator_Validate_OnDemandValidationJudgesAPictureLikeText(t *testing.T) {
	const cheaperReplay = `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"logprobs":{"content":[{"token":"42","logprob":-0.5,"top_logprobs":[{"token":"42","logprob":-0.5}]}]}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	for name, part := range map[string]string{"picture": inlineImage, "text": `{"type":"text","text":"a cat"}`} {
		t.Run(name, func(t *testing.T) {
			prompt := promptWithPart(part)
			executed := executePrompt(t, prompt, 0, func() *http.Response {
				return nodeAnswer(http.StatusOK, "application/json", nodeCompletion)
			})
			require.NoError(t, executed.err)
			req := faultReq(10)
			req.Model, req.OnDemand = "m", true
			req.InputTokens, req.OutputTokens = executed.result.InputTokens, executed.result.OutputTokens

			for replay, wantValid := range map[string]bool{nodeCompletion: true, cheaperReplay: false} {
				var sent string
				validator := newFaultTestValidator(10, true,
					func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
						return []byte(prompt), executed.stored, nil
					},
					func(_ context.Context, _, _ string, body []byte) (*http.Response, error) {
						sent = string(body)
						return nodeAnswer(http.StatusOK, "application/json", replay), nil
					}, nil)
				verdict, err := validator.Validate(context.Background(), req)
				require.NoError(t, err)
				require.Equal(t, wantValid, verdict.Valid)
				require.Equal(t, part == inlineImage, strings.Contains(sent, "data:image/png;base64,iVBORw0KGgo="))
			}
		})
	}
}

// Test flow:
//  1. Send a finished video to an on-demand validation, once with an honest claim and once with one token too many, on a host that checks no steps of a video.
//  2. Expect no verdict for the honest one and "invalid" for the false claim, as for a sampled validation.
func TestValidator_Validate_OnDemandValidationJudgesAVideosClaim(t *testing.T) {
	const made = `{"object":"video","model":"m","status":"completed","usage":{"prompt_tokens":0,"completion_tokens":108000}}`
	req := faultReq(10)
	req.Model, req.OnDemand = "m", true
	req.InputTokens, req.OutputTokens = 0, videoCostTokens

	verdict, err := judgeStored(req, videoPrompt, made, nodeCompletion)
	require.Nil(t, verdict)
	require.ErrorIs(t, err, devshardpkg.ErrValidationNotComparable)

	req.OutputTokens++
	verdict, err = judgeStored(req, videoPrompt, made, nodeCompletion)
	require.NoError(t, err)
	require.Equal(t, &devshardpkg.ValidateResult{Reason: falseVideoClaimReason}, verdict)
}

func openPayloadFetchGate() {
	_, stop := transport.WithPayloadFetchCancel(context.Background())
	stop()
}

// Test flow:
//  1. Let the first fetch fail in one way per row and, where a row has one, the second fetch as well. Every row runs on a fake clock.
//  2. Expect an on-demand validation to fetch again only after an unavailable executor, exactly one delay later, and to say "invalid" only when that fetch fails too.
//  3. Expect a wrong hash, and any fault of a sampled validation, to be final at once.
func TestValidator_Validate_OnDemandValidationRetriesAnUnavailableExecutor(t *testing.T) {
	openPayloadFetchGate()
	unavailable := classifyPayloadFetchError(context.Background(), transport.ErrPeerPayloadUnanswered)
	wrongHash := tagExecutorPayloadFault(commonvalidation.ErrHashMismatch)
	tests := []struct {
		name        string
		requested   bool
		faults      []error
		wantFetches int
		wantWait    time.Duration
		wantVerdict bool
	}{
		{name: "one miss", requested: true, faults: []error{unavailable}, wantFetches: 2, wantWait: onDemandRefetchDelay},
		{name: "two misses", requested: true, faults: []error{unavailable, unavailable}, wantFetches: 2, wantWait: onDemandRefetchDelay, wantVerdict: true},
		{name: "wrong hash", requested: true, faults: []error{wrongHash}, wantFetches: 1, wantVerdict: true},
		{name: "wrong hash after a miss", requested: true, faults: []error{unavailable, wrongHash}, wantFetches: 2, wantWait: onDemandRefetchDelay, wantVerdict: true},
		{name: "sampled, one miss", faults: []error{unavailable}, wantFetches: 1, wantVerdict: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fetches := 0
				fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
					fetches++
					if fetches <= len(tt.faults) {
						return nil, nil, tt.faults[fetches-1]
					}
					return []byte(`{"messages":[]}`), []byte(plainErrorAnswer), nil
				}
				req := faultReq(10)
				req.InputTokens, req.OutputTokens = 0, 0
				req.OnDemand = tt.requested
				start := time.Now()
				result, err := newFaultTestValidator(10, true, fetch, nil, nil).Validate(context.Background(), req)

				require.Equal(t, tt.wantFetches, fetches)
				require.Equal(t, tt.wantWait, time.Since(start))
				if tt.wantVerdict {
					require.NoError(t, err)
					require.False(t, result.Valid)
					require.Equal(t, executorPayloadUnavailableReason, result.Reason)
					return
				}
				require.Nil(t, result)
				require.ErrorIs(t, err, devshardpkg.ErrValidationSkipped)
			})
		})
	}
}

// Test flow:
//  1. Let the first fetch of an on-demand validation fail because the executor is unavailable, and cancel the validation during the wait.
//  2. Expect no second fetch and no verdict.
func TestValidator_Validate_OnDemandValidationStopsWaitingWithTheHost(t *testing.T) {
	openPayloadFetchGate()
	synctest.Test(t, func(t *testing.T) {
		fetches := 0
		fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
			fetches++
			return nil, nil, classifyPayloadFetchError(context.Background(), transport.ErrPeerPayloadUnanswered)
		}
		ctx, cancel := context.WithTimeout(context.Background(), onDemandRefetchDelay/2)
		defer cancel()
		req := faultReq(10)
		req.OnDemand = true
		result, err := newFaultTestValidator(10, true, fetch, nil, nil).Validate(ctx, req)
		require.Nil(t, result)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, fetches)
	})
}

// Test flow:
//  1. Classify the ways a payload fetch can fail.
//  2. Expect only a payload that was never delivered to count as an unavailable executor.
func TestClassifyPayloadFetchError_Unavailable(t *testing.T) {
	ctx := context.Background()
	for _, err := range []error{transport.ErrPeerPayloadUnanswered, errors.New("connection refused"), errors.Join(ErrPayloadRateLimited, errPayloadRateLimitRetried)} {
		require.ErrorIs(t, classifyPayloadFetchError(ctx, err), errExecutorUnavailable)
	}
	for _, err := range []error{commonvalidation.ErrPayloadGone, commonvalidation.ErrPayloadTooLarge, transport.ErrPeerNotReady, errPayloadRPCUnavailable} {
		require.NotErrorIs(t, classifyPayloadFetchError(ctx, err), errExecutorUnavailable)
	}
}
