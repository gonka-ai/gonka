package main

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/e2econfig"
	"devshard/stub"
)

// Test flow:
//  1. Set the stub answer to a body carrying a bareword -Infinity that encoding/json refuses.
//  2. Build the stub engine from the environment.
//  3. Assert it starts and serves that body, hashed as written.
func TestStubInferenceEngineFromEnv_KeepsABodyGoCannotParse(t *testing.T) {
	const body = `{"choices":[{"message":{"content":"stub"},"logprobs":{"content":[{"logprob":-Infinity,"top_logprobs":[]}]}}]}`
	t.Setenv("DEVSHARD_E2E", "1")
	t.Setenv(e2econfig.StubInferenceResponseBodyEnv, body)

	engine, err := stubInferenceEngineFromEnv()
	require.NoError(t, err)

	stubEngine := engine.(*stub.InferenceEngine)
	sum := sha256.Sum256([]byte(body))
	require.Equal(t, []byte(body), stubEngine.ResponseBody)
	require.Equal(t, sum[:], stubEngine.ServedHash)
}

// Test flow:
//  1. Give the E2E host a recorded SSE stream, then an ordinary response with an events field.
//  2. Only the standalone events envelope should use the stream processor.
func TestStubInferenceEngineFromEnv_RecognizesStreamEnvelopes(t *testing.T) {
	t.Setenv("DEVSHARD_E2E", "1")
	t.Setenv(e2econfig.StubInferenceResponseBodyEnv, `{"events":["data: {}","data: [DONE]"]}`)
	engine, err := stubInferenceEngineFromEnv()
	require.NoError(t, err)
	stream, ok := engine.(processedStreamEngine)
	require.True(t, ok)
	require.Equal(t, []string{"data: {}", "data: [DONE]"}, stream.events)

	const body = `{"choices":[{"message":{"content":"stub"}}],"events":["data: [DONE]"]}`
	t.Setenv(e2econfig.StubInferenceResponseBodyEnv, body)
	engine, err = stubInferenceEngineFromEnv()
	require.NoError(t, err)
	plain, ok := engine.(*stub.InferenceEngine)
	require.True(t, ok)
	require.Equal(t, []byte(body), plain.ResponseBody)
}
