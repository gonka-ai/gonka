package inference

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"common/chain"
	mlnodeclient "common/nodemanager"
	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/host"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	inlineClip  = `{"type":"video_url","video_url":{"url":"data:video/mp4;base64,AAAA"}}`
	inlineAudio = `{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`

	engineCrash = "Internal Server Error: Traceback of the engine"
)

type nodeReply func() (*http.Response, error)

func replies(statusCode int, body string) nodeReply {
	return func() (*http.Response, error) { return nodeAnswer(statusCode, "application/json", body), nil }
}

func refusesConnection() (*http.Response, error) { return nil, errors.New("connection refused") }

type stubNodes struct {
	nmgen.NodeManagerClient
	replies      []nodeReply
	acquireError codes.Code
	asked        int
	outcomes     []nmgen.ReleaseOutcome
}

func stubNodeID(index int) string { return fmt.Sprintf("node-%d", index) }

func (n *stubNodes) AcquireMLNode(_ context.Context, request *nmgen.AcquireMLNodeRequest, _ ...grpc.CallOption) (*nmgen.AcquireMLNodeResponse, error) {
	for index := range n.replies {
		if id := stubNodeID(index); !slices.Contains(request.ExcludedNodes, id) {
			return &nmgen.AcquireMLNodeResponse{LockId: id, NodeId: id, Endpoint: "http://" + id}, nil
		}
	}
	return nil, status.Error(n.acquireError, "no node")
}

func (n *stubNodes) ReleaseMLNode(_ context.Context, request *nmgen.ReleaseMLNodeRequest, _ ...grpc.CallOption) (*nmgen.ReleaseMLNodeResponse, error) {
	n.outcomes = append(n.outcomes, request.Outcome)
	return &nmgen.ReleaseMLNodeResponse{}, nil
}

func (n *stubNodes) RoundTrip(request *http.Request) (*http.Response, error) {
	n.asked++
	for index, reply := range n.replies {
		if request.URL.Host == stubNodeID(index) {
			return reply()
		}
	}
	return nil, fmt.Errorf("unknown node %s", request.URL.Host)
}

func engineOverNodes(t *testing.T, nodes *stubNodes) (engine *Engine, freeCredits func() int) {
	t.Helper()
	if nodes.acquireError == codes.OK {
		nodes.acquireError = codes.ResourceExhausted
	}
	engine, _, freeCredits = creditTestEngine(t, false, mlnodeclient.ClientForTest(nodes), nil)
	stored := &memoryPayloads{}
	engine.payloadStore, engine.payloadRead = stored, stored
	engine.chainParams, engine.phase = fixedChainParams{}, new(chain.Phase)
	engine.httpClient = &http.Client{Transport: nodes}
	return engine, freeCredits
}

func executeOnEngine(ctx context.Context, engine *Engine, prompt string) executedPrompt {
	toGateway := httptest.NewRecorder()
	executed := executedPrompt{}
	executed.result, executed.err = engine.Execute(ctx,
		devshardpkg.ExecuteRequest{InferenceID: 1, EscrowID: "e", Model: "m", Prompt: []byte(prompt), ResponseWriter: toGateway})
	_, executed.stored, _ = engine.payloadRead.Retrieve(ctx, "e", 1, 0)
	executed.forwarded = toGateway.Body.String()
	return executed
}

// Test flow:
//  1. Execute requests with a picture, a clip or audio on ML nodes that answer 500 until none is left.
//  2. Assert a finish at zero cost over the host's own error, without the text of the engine, and no validation credit.
//  3. Restart: recover from the store alone and assert the same finish without asking a node.
//  4. Assert neither the stored bytes nor the stream the gateway received proves an error miss.
func TestAFileTheMLNodeFailsOnFinishesAtZeroCost(t *testing.T) {
	plainPrompt := strings.Replace(promptWithPart(inlineImage), `"stream":true,`, "", 1)
	crash := replies(http.StatusInternalServerError, engineCrash)
	for name, testCase := range map[string]struct {
		prompt string
		nodes  stubNodes
	}{
		"a picture and one node":             {promptWithPart(inlineImage), stubNodes{replies: []nodeReply{crash}}},
		"a clip and two nodes":               {promptWithPart(inlineClip), stubNodes{replies: []nodeReply{crash, crash}}},
		"audio and an unreachable manager":   {promptWithPart(inlineAudio), stubNodes{replies: []nodeReply{crash}, acquireError: codes.Unavailable}},
		"a second node refuses connection":   {promptWithPart(inlineAudio), stubNodes{replies: []nodeReply{crash, refusesConnection}}},
		"a request that does not stream":     {plainPrompt, stubNodes{replies: []nodeReply{crash}}},
		"a second node is out of its engine": {promptWithPart(inlineAudio), stubNodes{replies: []nodeReply{crash, replies(http.StatusServiceUnavailable, "")}}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				engine, freeCredits := engineOverNodes(t, &testCase.nodes)
				executed := executeOnEngine(t.Context(), engine, testCase.prompt)

				requireZeroCostFinish(t, executed)
				require.Equal(t, string(engineFailureAnswer), string(executed.stored))
				require.Zero(t, freeCredits())
				require.Len(t, testCase.nodes.outcomes, len(testCase.nodes.replies))
				require.NotContains(t, testCase.nodes.outcomes, nmgen.ReleaseOutcome_SUCCESS)

				askedBeforeRestart := testCase.nodes.asked
				canonicalPrompt, err := devshardpkg.CanonicalizeJSON([]byte(testCase.prompt))
				require.NoError(t, err)
				promptHash := sha256.Sum256(canonicalPrompt)
				recovered, err := engine.Execute(t.Context(), devshardpkg.ExecuteRequest{
					InferenceID: 1, EscrowID: "e", Model: "m", PromptHash: promptHash[:], Recovery: devshardpkg.RecoveryStoredOnly,
				})
				require.NoError(t, err)
				require.Equal(t, executed.result, recovered)
				require.Equal(t, askedBeforeRestart, testCase.nodes.asked)

				isMiss, rejectCause := verifyMiss(t, executed, executed.stored)
				require.False(t, isMiss)
				require.Equal(t, host.ErrorTimeoutRejectNotErrorBody, rejectCause)
				isMiss, _ = verifyMiss(t, executed, receivedEnvelope(t, executed.forwarded))
				require.False(t, isMiss)
			})
		})
	}
}

// Test flow:
//  1. Execute text requests on a node that answers 500, and requests with a file on nodes that are down, silent, cut off or out of time.
//  2. Assert there is no finish and nothing is stored, so the host still answers for the inference.
func TestAFailureThatIsNotTheFilesLeavesNoFinish(t *testing.T) {
	crash := replies(http.StatusInternalServerError, engineCrash)
	cutStream := func() (*http.Response, error) {
		answer := nodeAnswer(http.StatusOK, "text/event-stream", "")
		answer.Body = io.NopCloser(io.MultiReader(strings.NewReader("data: {\"choices\":[]}\n\n"), iotest.ErrReader(io.ErrUnexpectedEOF)))
		return answer, nil
	}
	withImage := promptWithPart(inlineImage)
	for name, testCase := range map[string]struct {
		prompt string
		reply  nodeReply
		budget time.Duration
	}{
		"text and 500":                         {prompt: streamingPrompt, reply: crash},
		"a text part and 500":                  {prompt: promptWithPart(`{"type":"text","text":"image_url"}`), reply: crash},
		"an empty file part and 500":           {prompt: promptWithPart(`{"type":"text","text":"hi","image_url":null}`), reply: crash},
		"a file and 502":                       {prompt: withImage, reply: replies(http.StatusBadGateway, "")},
		"a file and 503":                       {prompt: withImage, reply: replies(http.StatusServiceUnavailable, "")},
		"a file and 504":                       {prompt: withImage, reply: replies(http.StatusGatewayTimeout, "")},
		"a file and a refused connection":      {prompt: withImage, reply: refusesConnection},
		"a file and a cut stream":              {prompt: withImage, reply: cutStream},
		"a file and 500 inside a 200":          {prompt: withImage, reply: replies(http.StatusOK, string(engineFailureAnswer))},
		"a file and 500, then out of time":     {prompt: withImage, reply: crash, budget: time.Second},
		"a file and no answer within the time": {prompt: withImage, budget: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if testCase.budget > 0 {
					budgeted, cancel := context.WithTimeout(ctx, testCase.budget)
					defer cancel()
					ctx = budgeted
				}
				reply := testCase.reply
				if reply == nil {
					reply = func() (*http.Response, error) {
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				engine, freeCredits := engineOverNodes(t, &stubNodes{replies: []nodeReply{reply}})
				executed := executeOnEngine(ctx, engine, testCase.prompt)

				require.Error(t, executed.err)
				require.Nil(t, executed.result)
				require.Empty(t, executed.stored)
				require.Zero(t, freeCredits())
			})
		})
	}
}

// Test flow:
//  1. Execute a request with a picture on a node that answers 500 and then on one that serves it.
//  2. Assert the served answer is what the finish claims, and it earns a validation credit.
func TestAnotherNodeStillServesAFileTheFirstFailedOn(t *testing.T) {
	nodes := &stubNodes{replies: []nodeReply{replies(http.StatusInternalServerError, engineCrash), replies(http.StatusOK, nodeCompletion)}}
	engine, freeCredits := engineOverNodes(t, nodes)

	executed := executeOnEngine(t.Context(), engine, promptWithPart(inlineImage))

	require.NoError(t, executed.err)
	require.EqualValues(t, 1, executed.result.OutputTokens)
	require.Equal(t, 1, freeCredits())
	require.Equal(t, []nmgen.ReleaseOutcome{nmgen.ReleaseOutcome_TRANSPORT_ERROR, nmgen.ReleaseOutcome_SUCCESS}, nodes.outcomes)
}

// Test flow:
//  1. Validate a stored engine failure on a validator whose own nodes fail, refuse, serve, or give no answer.
//  2. Assert the finish stands when the engine fails or refuses here too, and is invalid when a node serves the request.
//  3. Assert there is no vote when the own node is down or sends the error inside a 200.
//  4. Assert an engine failure stored for a text request or for a linked file is invalid: no host finishes those with it.
func TestAValidatorRerunsAnEngineFailure(t *testing.T) {
	crash := replies(http.StatusInternalServerError, engineCrash)
	serves := replies(http.StatusOK, nodeCompletion)
	withAudio := promptWithPart(inlineAudio)
	for name, testCase := range map[string]struct {
		prompt     string
		replies    []nodeReply
		claimed    uint64
		wantValid  bool
		wantReason string
		wantNoVote bool
	}{
		"own node fails":                        {prompt: withAudio, replies: []nodeReply{crash}, wantValid: true},
		"both own nodes fail":                   {prompt: withAudio, replies: []nodeReply{crash, crash}, wantValid: true},
		"own node fails inside a stream":        {prompt: withAudio, replies: []nodeReply{replies(http.StatusOK, "data: "+string(engineFailureAnswer)+"\n\ndata: [DONE]\n\n")}, wantNoVote: true},
		"own node refuses":                      {prompt: withAudio, replies: []nodeReply{replies(http.StatusBadRequest, nodeRefusal)}, wantValid: true},
		"own node serves":                       {prompt: withAudio, replies: []nodeReply{serves}, wantReason: refusalServableReason},
		"second own node serves":                {prompt: withAudio, replies: []nodeReply{crash, serves}, wantReason: refusalServableReason},
		"finish claims tokens":                  {prompt: withAudio, replies: []nodeReply{crash}, claimed: 1, wantReason: refusalClaimsTokensReason},
		"own nodes fail, one has no engine":     {prompt: withAudio, replies: []nodeReply{crash, replies(http.StatusServiceUnavailable, "")}, wantValid: true},
		"own node has no engine":                {prompt: withAudio, replies: []nodeReply{replies(http.StatusServiceUnavailable, "")}, wantNoVote: true},
		"own node refuses the connection":       {prompt: withAudio, replies: []nodeReply{refusesConnection}, wantNoVote: true},
		"own node breaks off its stream":        {prompt: withAudio, replies: []nodeReply{replies(http.StatusOK, "data: {\"choices\":[]}\n\n")}, wantNoVote: true},
		"a text request, and own node fails":    {prompt: streamingPrompt, replies: []nodeReply{crash}},
		"a linked file no host may give a node": {prompt: promptWithPart(linkedImage), replies: []nodeReply{serves}, wantReason: linkedMediaServedReason},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				engine, _ := engineOverNodes(t, &stubNodes{replies: testCase.replies})
				engine.earnValidationCredit(t.Context(), "m")
				validator := newFaultTestValidator(10, true,
					func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
						return []byte(testCase.prompt), engineFailureAnswer, nil
					}, nil, nil)
				validator.engine = engine
				request := faultReq(10)
				request.Model = "m"
				request.InputTokens, request.OutputTokens = testCase.claimed, 0

				verdict, err := validator.Validate(t.Context(), request)

				if testCase.wantNoVote {
					require.Error(t, err)
					require.Nil(t, verdict)
					return
				}
				require.NoError(t, err)
				require.Equal(t, testCase.wantValid, verdict.Valid)
				require.Equal(t, testCase.wantReason, verdict.Reason)
			})
		})
	}
}

// Test flow:
//  1. Execute a request whose node sends an error with code 500 and usage inside a 200, which finishes with that usage.
//  2. Rebuild the finish from the stored bytes and assert it claims the tokens the first one claimed.
func TestARecoveredErrorKeepsTheTokensItsFinishClaimed(t *testing.T) {
	const errorWithUsage = `{"error":{"message":"no","type":"Error","param":null,"code":500},"usage":{"prompt_tokens":10,"completion_tokens":0}}`
	executed := executePrompt(t, streamingPrompt, 0, func() *http.Response {
		return nodeAnswer(http.StatusOK, "application/json", errorWithUsage)
	})
	require.NoError(t, executed.err)

	recovered, err := resultFromStoredResponse(executed.stored)

	require.NoError(t, err)
	require.EqualValues(t, 10, executed.result.InputTokens)
	require.Equal(t, executed.result.InputTokens, recovered.InputTokens)
}
