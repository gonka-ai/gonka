package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	stdjson "encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"common/completionapi"
	"devshard"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

func replaySignedAndVerify(t *testing.T, body []byte, schedule *host.ChatFrameSchedule) (string, *host.HostResponse, host.ChatFrameCheck) {
	t.Helper()
	signer := testutil.MustGenerateKey(t)
	var frames []sentFrame
	sink := newRecordingSink(&frames)
	sink.SignFrames(schedule, NewChatFrameSigner(signer, "escrow-1", 1, testPromptHash))
	require.NoError(t, replaySSEBody(sink, body))
	require.NoError(t, sink.Close())

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool {
		return addr == signer.Address()
	})
	gz, err := gzip.NewReader(&frameFeed{frames: frames, verifier: v})
	require.NoError(t, err)
	defer gz.Close()

	cr := &countingReader{r: gz, frames: v}
	var forwarded bytes.Buffer
	res, err := (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, &forwarded, nil)
	require.NoError(t, err)
	v.Close()
	return forwarded.String(), res, v.Check()
}

// Test flow:
//  1. Replay a stored stream of one content event, a finish event, and [DONE].
//  2. Assert the verifier accepts it, the token count is 1, and the forwarded body is the events rather than the stored envelope.
//  3. Replay three content events and a finish event with no [DONE].
//  4. Assert the token count is 3 and the replay appends one [DONE].
//  5. Replay a stored event whose JSON contains blank lines, and a later event that joins a finish line to a meta line.
//  6. Assert each stored event stays one SSE event, the content counts 1, and the joined lines count 0.
//  7. Replay a stored event written without a space after data: whose JSON contains blank lines.
//  8. Assert that event is compacted to one canonical data line and still counts 1.
func TestReplaySSEBody_SerializedStreamedResponse(t *testing.T) {
	t.Run("single_token_with_finish_and_done", func(t *testing.T) {
		stored := []byte(`{"events":["data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}","data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}","data: [DONE]"]}`)

		forwarded, res, check := replaySignedAndVerify(t, stored, nil)

		require.Empty(t, check.Invalid)
		require.GreaterOrEqual(t, check.Signed, uint64(1))
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.NotContains(t, forwarded, `{"events":[`)
		require.Equal(t, 1, strings.Count(forwarded, "[DONE]"))
		require.Contains(t, forwarded, `"content":"hi"`)
		require.Contains(t, forwarded, `"finish_reason":"stop"`)

		stripped, err := completionapi.StripForGateway(stored)
		require.NoError(t, err)
		require.Contains(t, res.ReceivedResponseHashes, sha256.Sum256(stripped))
	})

	t.Run("multi_token_without_done_appends_single_done", func(t *testing.T) {
		stored, err := stdjson.Marshal(completionapi.SerializedStreamedResponse{
			Events: []string{
				`data: {"choices":[{"delta":{"content":"one"}}]}`,
				`data: {"choices":[{"delta":{"content":" two"}}]}`,
				`data: {"choices":[{"delta":{"content":" three"}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
			},
		})
		require.NoError(t, err)

		forwarded, _, check := replaySignedAndVerify(t, stored, &host.ChatFrameSchedule{Join: 2, SignEvery: 2})

		require.Empty(t, check.Invalid)
		require.GreaterOrEqual(t, check.Signed, uint64(1))
		require.Equal(t, uint64(3), check.TokenCount)
		require.Equal(t, uint64(3), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.NotContains(t, forwarded, `{"events":[`)
		require.Equal(t, 1, strings.Count(forwarded, "[DONE]"))
	})

	t.Run("embedded_newlines_in_streamed_event_do_not_split_framing", func(t *testing.T) {
		stored, err := stdjson.Marshal(completionapi.SerializedStreamedResponse{
			Events: []string{
				"data: {\n\n  \"choices\": [\n    {\"delta\": {\"content\": \"hi\"}}\n  ]\n}",
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\r\n\r\ndata: {\"devshard_meta\":{\"mempool\":[]}}",
				"data: [DONE]",
			},
		})
		require.NoError(t, err)

		forwarded, _, check := replaySignedAndVerify(t, stored, nil)

		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.Equal(t, 1, strings.Count(forwarded, "[DONE]"))
		require.Contains(t, forwarded, `"content":"hi"`)
		require.Contains(t, forwarded, `"devshard_meta"`, "embedded newline must not split into a protocol meta event")
		require.Equal(t, 3, strings.Count(forwarded, "\n\n"), "each stored event must remain one SSE event: %q", forwarded)
	})

	t.Run("missing_space_embedded_newlines_compact_to_one_event", func(t *testing.T) {
		stored, err := stdjson.Marshal(completionapi.SerializedStreamedResponse{
			Events: []string{
				"data:{\n\n  \"choices\": [\n    {\"delta\": {\"content\": \"hi\"}}\n  ]\n}",
				"data: [DONE]",
			},
		})
		require.NoError(t, err)

		forwarded, _, check := replaySignedAndVerify(t, stored, nil)

		require.Empty(t, check.Invalid)
		require.False(t, check.TokenCountMismatch)
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.Contains(t, forwarded, `"content":"hi"`)
		require.True(t, strings.HasPrefix(forwarded, completionapi.DataPrefix))
		require.Equal(t, 2, strings.Count(forwarded, "\n\n"), "the compacted event and [DONE] must stay two SSE events: %q", forwarded)
	})
}

// Test flow:
//  1. Replay a pretty-printed completion whose content contains blank lines.
//  2. Assert the replay is one data event and [DONE], the token count is 1, and the compacted payload keeps the content newlines.
//  3. Replay a stored body that is plain text with embedded newlines and no JSON.
//  4. Assert the newlines stay inside one SSE event, and TokenCount and ContentTokens are 0.
//  5. Replay a JSON object whose events array holds null, and a completion that also carries an events field.
//  6. Assert neither body is read as a stored stream envelope, and the completion still counts one token.
func TestReplaySSEBody_PrettyJSONCompactsEmbeddedNewlines(t *testing.T) {
	t.Run("pretty_printed_json_with_blank_lines", func(t *testing.T) {
		pretty := []byte("{\n\n  \"id\": \"chatcmpl-1\",\n  \"object\": \"chat.completion\",\n\n  \"choices\": [\n    {\n      \"index\": 0,\n      \"message\": {\n        \"role\": \"assistant\",\n        \"content\": \"hello\\n\\nworld\"\n      },\n      \"finish_reason\": \"stop\"\n    }\n  ]\n}\n")

		forwarded, res, check := replaySignedAndVerify(t, pretty, nil)

		require.Empty(t, check.Invalid)
		require.GreaterOrEqual(t, check.Signed, uint64(1))
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)

		events := strings.Split(strings.TrimSuffix(forwarded, "\n\n"), "\n\n")
		require.Len(t, events, 2, "must emit exactly one data event and [DONE]: %q", forwarded)
		require.True(t, strings.HasPrefix(events[0], completionapi.DataPrefix))
		require.Equal(t, completionapi.DataPrefix+"[DONE]", events[1])

		payload := strings.TrimPrefix(events[0], completionapi.DataPrefix)
		require.NotContains(t, payload, "\n")
		require.NotContains(t, payload, "\r")

		var decoded struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		require.NoError(t, stdjson.Unmarshal([]byte(payload), &decoded))
		require.Len(t, decoded.Choices, 1)
		require.Equal(t, "hello\n\nworld", decoded.Choices[0].Message.Content)
		require.Equal(t, "stop", decoded.Choices[0].FinishReason)

		stripped, err := completionapi.StripForGateway(pretty)
		require.NoError(t, err)
		require.Contains(t, res.ReceivedResponseHashes, sha256.Sum256(stripped))
	})

	t.Run("non_json_body_with_newlines_sanitized", func(t *testing.T) {
		raw := []byte("line one\r\n\r\nline two\nline three")

		forwarded, _, check := replaySignedAndVerify(t, raw, nil)

		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(0), check.TokenCount)
		require.Equal(t, uint64(0), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		events := strings.Split(strings.TrimSuffix(forwarded, "\n\n"), "\n\n")
		require.Len(t, events, 2, "embedded newlines must not split SSE framing: %q", forwarded)
		require.Contains(t, events[0], "line one")
		require.Contains(t, events[0], "line two")
		require.Contains(t, events[0], "line three")
		require.Equal(t, completionapi.DataPrefix+"[DONE]", events[1])
	})

	t.Run("json_events_null_element_not_mistaken_for_envelope", func(t *testing.T) {
		body := []byte(`{"events":[null]}`)

		forwarded, _, check := replaySignedAndVerify(t, body, nil)

		require.Empty(t, check.Invalid)
		require.Contains(t, forwarded, `data: {"events":[null]}`)
		require.Equal(t, 1, strings.Count(forwarded, "[DONE]"))
	})

	t.Run("json_completion_with_events_field_not_mistaken_for_envelope", func(t *testing.T) {
		body := []byte(`{"events":["x"],"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)

		forwarded, _, check := replaySignedAndVerify(t, body, nil)

		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.Contains(t, forwarded, `"content":"hi"`)
		require.Contains(t, forwarded, `"events":["x"]`)
		require.Equal(t, 1, strings.Count(forwarded, "[DONE]"))
	})
}

func TestStripStoredReplayLogprobs_UsesExactLogprobKeys(t *testing.T) {
	exact := []byte(`{"logprobs":true,"top_logprobs":2}`)
	mixedCase := []byte(`{"Logprobs":true,"Top_logprobs":2}`)
	require.False(t, StripStoredReplayLogprobs(exact, nil), "exact keys ask for logprobs, so replay keeps them")
	require.True(t, StripStoredReplayLogprobs(mixedCase, nil), "a different spelling is not the ask the live request uses")
}

func TestReplaySSEBody_StripsUnrequestedLogprobs(t *testing.T) {
	t.Run("streamed_envelope_strips_logprobs_and_matches_served_hash", func(t *testing.T) {
		stored, err := stdjson.Marshal(completionapi.SerializedStreamedResponse{
			Events: []string{
				`data: {"id":"devshard-escrow-1-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null,"logprobs":{"content":[{"token":"hi","top_logprobs":[{"token":"hi"}]}]}}]}`,
				`data: {"id":"devshard-escrow-1-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`,
				`data: [DONE]`,
			},
		})
		require.NoError(t, err)

		forwarded, res, check := replaySignedAndVerify(t, stored, nil)

		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.NotContains(t, forwarded, `"logprobs"`)
		require.Contains(t, forwarded, `"content":"hi"`)
		require.Equal(t, 1, strings.Count(forwarded, "[DONE]"))

		stripped, err := completionapi.StripForGateway(stored)
		require.NoError(t, err)
		require.Contains(t, res.ReceivedResponseHashes, sha256.Sum256(stripped))
	})

	t.Run("single_json_object_strips_logprobs_and_matches_served_hash", func(t *testing.T) {
		stored := []byte(`{"id":"devshard-escrow-1-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop","logprobs":{"content":[{"token":"hi","logprob":-0.1,"top_logprobs":[{"token":"hi","logprob":-0.1}]}]}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)

		forwarded, res, check := replaySignedAndVerify(t, stored, nil)

		require.Empty(t, check.Invalid)
		require.Equal(t, uint64(1), check.TokenCount)
		require.Equal(t, uint64(1), check.ContentTokens)
		require.False(t, check.TokenCountMismatch)
		require.False(t, check.DoneWithoutFinish)
		require.NotContains(t, forwarded, `"logprobs"`)
		require.Contains(t, forwarded, `"content":"hi"`)

		stripped, err := completionapi.StripForGateway(stored)
		require.NoError(t, err)
		require.Contains(t, res.ReceivedResponseHashes, sha256.Sum256(stripped))
	})
}

func TestReplaySSEBody_ServeInferenceRequestGating(t *testing.T) {
	storedStream, err := stdjson.Marshal(completionapi.SerializedStreamedResponse{
		Events: []string{
			`data: {"id":"devshard-escrow-1-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null,"logprobs":{"content":[{"token":"hi","logprob":-0.2,"top_logprobs":[{"token":"hi","logprob":-0.2}]}]}}]}`,
			`data: {"id":"devshard-escrow-1-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`,
			`data: [DONE]`,
		},
	})
	require.NoError(t, err)
	strippedStream, err := completionapi.StripForGateway(storedStream)
	require.NoError(t, err)

	overrideFalse := false
	for _, tc := range []struct {
		name         string
		prompt       string
		override     *bool
		wantLogprobs bool
		wantHash     [32]byte
	}{
		{
			name:         "default_request_strips_logprobs",
			prompt:       `{"model":"llama","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
			wantLogprobs: false,
			wantHash:     sha256.Sum256(strippedStream),
		},
		{
			name:         "logprobs_requested_preserves_logprobs",
			prompt:       `{"model":"llama","stream":true,"max_tokens":64,"logprobs":true,"top_logprobs":2,"messages":[{"role":"user","content":"hi"}]}`,
			wantLogprobs: true,
			wantHash:     sha256.Sum256(storedStream),
		},
		{
			name:         "logprobs_true_without_top_logprobs_strips_logprobs",
			prompt:       `{"model":"llama","stream":true,"max_tokens":64,"logprobs":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantLogprobs: false,
			wantHash:     sha256.Sum256(strippedStream),
		},
		{
			name:         "override_false_preserves_logprobs",
			prompt:       `{"model":"llama","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
			override:     &overrideFalse,
			wantLogprobs: true,
			wantHash:     sha256.Sum256(storedStream),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stored map[uint64][]byte
			env := setupServerEnvHost(t, []host.HostOption{
				host.WithStoredResponse(func(_ context.Context, _ string, inferenceID, _ uint64) ([]byte, error) {
					return stored[inferenceID], nil
				}),
			})

			promptBytes := []byte(tc.prompt)
			committed, err := devshard.InspectPromptCommitment(promptBytes, true)
			require.NoError(t, err)

			startTx := testutil.StartTx(1)
			startTx.GetStartInference().PromptHash = committed.Hash
			startTx.GetStartInference().InputLength = uint64(len(promptBytes))
			startTx.GetStartInference().MaxTokens = testutil.TestMaxTokens
			diff1 := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{startTx})

			payload := &host.InferencePayload{
				Prompt:      promptBytes,
				Model:       "llama",
				InputLength: uint64(len(promptBytes)),
				MaxTokens:   testutil.TestMaxTokens,
			}

			// First execution completes and stores the streamed response payload.
			firstResp, err := env.server.Host().HandleRequest(context.Background(), host.HostRequest{
				Diffs:   []types.Diff{diff1},
				Nonce:   1,
				Payload: payload,
			})
			require.NoError(t, err)
			require.NotNil(t, firstResp.ExecutionJob)
			_, err = env.server.Host().RunExecution(context.Background(), firstResp.ExecutionJob)
			require.NoError(t, err)
			stored = map[uint64][]byte{1: storedStream}

			// Reconnect through Server.ServeInference with signed ChatFrameSink.
			reqBody, err := HostRequestToJSON(host.HostRequest{
				Diffs:                        []types.Diff{diff1},
				Nonce:                        1,
				Payload:                      payload,
				LogprobsOptimizationOverride: tc.override,
				ChatFrames:                   &host.ChatFrameSchedule{},
			})
			require.NoError(t, err)
			reqBytes, err := stdjson.Marshal(reqBody)
			require.NoError(t, err)

			var frames []sentFrame
			sink := newRecordingSink(&frames)
			err = env.server.ServeInference(context.Background(), InferenceCall{
				SessionID: "escrow-1",
				Sender:    env.userSigner.Address(),
				Body:      reqBytes,
				Sink:      sink,
			})
			require.NoError(t, err)
			require.NoError(t, sink.Close())

			v := NewChatFrameVerifier("escrow-1", 1, committed.Hash, func(addr string) bool {
				return addr == env.hostSigner.Address()
			})
			gz, err := gzip.NewReader(&frameFeed{frames: frames, verifier: v})
			require.NoError(t, err)
			defer gz.Close()

			cr := &countingReader{r: gz, frames: v}
			var forwarded bytes.Buffer
			res, err := (&HTTPClient{}).parseSSEResponse(context.Background(), 1, cr, &forwarded, nil)
			require.NoError(t, err)
			v.Close()

			check := v.Check()
			require.Empty(t, check.Invalid)
			require.GreaterOrEqual(t, check.Signed, uint64(2))
			require.Equal(t, uint64(1), check.TokenCount)
			require.Equal(t, uint64(1), check.ContentTokens)
			require.False(t, check.TokenCountMismatch)
			require.False(t, check.DoneWithoutFinish)
			require.NotContains(t, forwarded.String(), `{"events":[`)
			require.Equal(t, 1, strings.Count(forwarded.String(), "[DONE]"))
			require.Contains(t, forwarded.String(), `"content":"hi"`)
			if tc.wantLogprobs {
				require.Contains(t, forwarded.String(), `"logprobs"`)
			} else {
				require.NotContains(t, forwarded.String(), `"logprobs"`)
			}
			require.Contains(t, res.ReceivedResponseHashes, tc.wantHash)
		})
	}
}
