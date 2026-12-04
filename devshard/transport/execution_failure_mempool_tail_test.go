package transport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	devshardpkg "devshard"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/types"
)

type executionFailingEngine struct{ relay []string }

func (e executionFailingEngine) Execute(_ context.Context, req devshardpkg.ExecuteRequest) (*devshardpkg.ExecuteResult, error) {
	for _, chunk := range e.relay {
		if req.ResponseWriter == nil {
			break
		}
		fmt.Fprint(req.ResponseWriter, chunk)
		if f, ok := req.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
	}
	return nil, errors.New("store payloads: disk full")
}

// Test flow:
//  1. Serve a chat to the HTTP client, which asks for mempool chunks on every
//     chat, from a host whose execution fails after the receipt: before any
//     content, in the middle of the content, after a line that only starts
//     like [DONE], or after the content and its [DONE], here split across two
//     writes and ended with CRLF.
//  2. Assert that the stream with no content and the one that reached [DONE]
//     end with the devshard_meta tail their receipt announced: Send returns no
//     error and the tail carries the receipt's ConfirmStart.
//  3. Assert that a stream cut before its [DONE] gets no tail: Send reports it
//     truncated, as on devshard/v7, and the client binds no hashes for it.
func TestSendExecutionFailureAfterChunkedReceiptEndsWithTheTailUnlessCut(t *testing.T) {
	const content = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	for name, tc := range map[string]struct {
		relay     []string
		wantTail  bool
		wantBound bool
	}{
		"fails before content":          {wantTail: true},
		"fails mid content":             {relay: []string{content}},
		"fails after a DONE look-alike": {relay: []string{content + "data: [DONE] \n\n"}},
		"fails after DONE":              {relay: []string{content + "data: [DO", "NE]\r\n\r\n"}, wantTail: true, wantBound: true},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupServerEnvEngine(t, executionFailingEngine{relay: tc.relay}, nil)
			ts := httptest.NewServer(env.echo)
			t.Cleanup(ts.Close)
			cfg := allowRetiredHTTP(DefaultClientConfig())
			cfg.RoutePrefix = testRoutePrefix
			client := NewHTTPClient(ts.URL, "escrow-1", env.userSigner, cfg)

			diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
			resp, err := client.Send(context.Background(), host.HostRequest{
				Diffs: []types.Diff{diff},
				Nonce: 1,
				Payload: &host.InferencePayload{
					Prompt:      testutil.TestPrompt,
					Model:       "llama",
					InputLength: 100,
					MaxTokens:   testutil.TestMaxTokens,
					StartedAt:   1000,
				},
			}, nil, nil)
			require.NotNil(t, resp)
			require.NotNil(t, resp.Receipt)
			require.Equal(t, tc.wantBound, len(resp.ReceivedResponseHashes) > 0, "served binding")
			if !tc.wantTail {
				require.ErrorIs(t, err, ErrSSEStreamTruncated)
				return
			}
			require.NoError(t, err, "Send after a failed execution")
			require.Len(t, resp.Mempool, 1, "the tail carries the receipt's ConfirmStart")
			require.NotNil(t, resp.Mempool[0].GetConfirmStart())
		})
	}
}
