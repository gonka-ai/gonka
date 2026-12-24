package inference

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"common/completionapi"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/sseclass"
	"devshard/internal/sseframe"
	"devshard/internal/testutil"
	"devshard/transport"
)

type discardWriter struct {
	header http.Header
	status int
}

func newDiscardWriter() *discardWriter { return &discardWriter{header: http.Header{}} }

func (d *discardWriter) Header() http.Header { return d.header }

func (d *discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func (d *discardWriter) WriteHeader(status int) { d.status = status }

type passthroughProcessor struct{}

func (passthroughProcessor) ProcessJsonResponse(responseBytes []byte) ([]byte, error) {
	return responseBytes, nil
}

func (passthroughProcessor) ProcessStreamedResponse(line string) (string, error) { return line, nil }

func (passthroughProcessor) GetResponseBytes() ([]byte, error) { return nil, nil }

func proxyTestResponse(t *testing.T, handler http.HandlerFunc) *http.Response {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	resp, err := server.Client().Get(server.URL)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestProxyResponse_RejectsNonSSE(t *testing.T) {
	resp := proxyTestResponse(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"original","object":"chat.completion"}`))
	})

	rec := httptest.NewRecorder()
	err := proxyResponse(resp, rec, true, nil, "inf-1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected content type")
	assert.Empty(t, rec.Body.String())
	assert.Empty(t, rec.Header().Get("Content-Type"))
}

func TestProxyResponse_OversizedStreamRejected(t *testing.T) {
	resp := proxyTestResponse(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "text/event-stream")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		line := fmt.Sprintf("data: {\"id\":\"original\",\"pad\":\"%s\"}\n", strings.Repeat("a", 32<<10))
		for written := 0; written <= completionapi.MaxResponseBytes; written += len(line) {
			if _, err := gz.Write([]byte(line)); err != nil {
				return
			}
		}
	})

	err := proxyResponse(resp, newDiscardWriter(), true, passthroughProcessor{}, "inf-1")

	require.Error(t, err)
	assert.ErrorIs(t, err, completionapi.ErrResponseTooLarge)
}

func TestProxyResponse_StreamProxied(t *testing.T) {
	resp := proxyTestResponse(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"id\":\"original\",\"choices\":[]}\n\ndata: [DONE]\n\n"))
	})

	rec := httptest.NewRecorder()
	err := proxyResponse(resp, rec, true, completionapi.NewExecutorResponseProcessor("inf-1", false), "inf-1")

	require.NoError(t, err)
	assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Body.String(), "inf-1")
	assert.Contains(t, rec.Body.String(), "[DONE]")
}

type failAfterProcessor struct {
	calls int
	err   error
}

func (p *failAfterProcessor) ProcessJsonResponse(b []byte) ([]byte, error) { return b, nil }
func (p *failAfterProcessor) GetResponseBytes() ([]byte, error)            { return nil, nil }
func (p *failAfterProcessor) ProcessStreamedResponse(line string) (string, error) {
	p.calls++
	if p.calls > 1 {
		return "", p.err
	}
	return line, nil
}

// Test flow:
//  1. Proxy a text stream whose processor fails after the first content event, once after a finished event and once in the middle of an event.
//  2. Assert the proxy returns the processor error and the signed sink still closes.
//  3. Assert the forwarded SSE keeps the first content, carries a stream-processing error event, and does not include the processor's private error text.
//  4. On the mid-event case, classify the content event and the error event separately and assert the error event is Terminal and does not contain the content.
func TestProxyTextStream_ProcessorErrorStaysInsideSSE(t *testing.T) {
	secret := errors.New("raw-internal-detail-should-not-leak")
	cases := []struct {
		name     string
		body     string
		separate bool
	}{
		{
			name: "after a finished event",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n",
		},
		{
			name: "mid event",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n",
			separate: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var chunks [][]byte
			sink := transport.NewSignedChatFrameSink(func(chunk, _ []byte, _, _ uint64, _ int64, _ []uint64) error {
				chunks = append(chunks, append([]byte(nil), chunk...))
				return nil
			})
			key := testutil.MustGenerateKey(t)
			sink.SignFrames(&host.ChatFrameSchedule{Join: 5, SignEvery: 13}, transport.NewChatFrameSigner(key, "escrow-1", 1, bytes.Repeat([]byte{7}, 32)))

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			err := proxyTextStreamResponse(resp, sink, &failAfterProcessor{err: secret}, "inf-1")
			require.ErrorIs(t, err, secret)
			require.NoError(t, sink.Close())

			var raw bytes.Buffer
			for _, chunk := range chunks {
				raw.Write(chunk)
			}
			gz, err := gzip.NewReader(&raw)
			require.NoError(t, err)
			inflated, err := io.ReadAll(gz)
			require.NoError(t, err)
			require.NoError(t, gz.Close())
			text := string(inflated)
			require.NotContains(t, text, secret.Error())
			require.NotContains(t, text, "Internal Server Error")
			require.Contains(t, text, `data: {"error":{"message":"stream processing failed"}}`)
			require.Contains(t, text, `"content":"a"`)
			if !tc.separate {
				return
			}
			var sawContent, sawError bool
			for rest := inflated; len(rest) > 0; {
				end := sseframe.IndexEventEnd(rest)
				require.Greater(t, end, 0)
				ev := rest[:end]
				rest = rest[end:]
				class := sseclass.Classify(ev)
				if bytes.Contains(ev, []byte(`"content":"a"`)) {
					sawContent = true
					require.Equal(t, sseclass.Content, class.Kind)
				}
				if bytes.Contains(ev, []byte("stream processing failed")) {
					sawError = true
					require.Equal(t, sseclass.Terminal, class.Kind)
					require.True(t, class.Failed)
					require.NotContains(t, string(ev), `"content":"a"`)
				}
			}
			require.True(t, sawContent)
			require.True(t, sawError)
		})
	}
}
