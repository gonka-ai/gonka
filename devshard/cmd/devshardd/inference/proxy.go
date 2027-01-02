package inference

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"common/completionapi"
	"common/logging"

	"github.com/productscience/inference/x/inference/types"
)

const (
	defaultScannerBufferSize = 64 * 1024

	mlNodeHTTPTimeout = 32 * time.Minute
)

func NewNoRedirectClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// See devshard/docs/devshardd-inference.md#proxy.
func proxyResponse(
	resp *http.Response,
	w http.ResponseWriter,
	excludeContentLength bool,
	responseProcessor completionapi.ResponseProcessor,
	inferenceId string,
) error {
	contentType := resp.Header.Get("Content-Type")
	if !completionapi.IsEventStream(resp) {
		logging.Error("Refusing to proxy non-SSE response", types.Inferences, "status_code", resp.StatusCode, "content_type", contentType, "inference_id", inferenceId)
		return fmt.Errorf("unexpected content type %q for proxied response", contentType)
	}

	for key, values := range resp.Header {
		if excludeContentLength && key == "Content-Length" {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	logging.Debug("Proxying text/event-stream response", types.Inferences, "status_code", resp.StatusCode, "content_type", contentType, "inference_id", inferenceId)
	return proxyTextStreamResponse(resp, w, responseProcessor, inferenceId)
}

func proxyTextStreamResponse(resp *http.Response, w http.ResponseWriter, responseProcessor completionapi.ResponseProcessor, inferenceId string) error {
	w.WriteHeader(resp.StatusCode)

	scanner := bufio.NewScanner(completionapi.NewCappedResponseReader(resp.Body))
	scanner.Buffer(make([]byte, 0, defaultScannerBufferSize), completionapi.MaxSSELineBytes)
	clientGone := false
	eventOpen := false
	flusher, canFlush := w.(http.Flusher)
	isDebugLogged := slog.Default().Enabled(context.Background(), slog.LevelDebug)
	for scanner.Scan() {
		line := scanner.Text()

		if isDebugLogged {
			logging.Debug("Chunk", types.Inferences, "inferenceId", inferenceId, "line", line)
		}

		lineToProxy := line
		if responseProcessor != nil && line != "" {
			var err error
			lineToProxy, err = responseProcessor.ProcessStreamedResponse(line)
			if err != nil {
				logging.Error("Failed to process streamed response line", types.Inferences,
					"inferenceId", inferenceId, "error", err, "line", line,
				)
				if !clientGone {
					if eventOpen {
						_, _ = io.WriteString(w, "\n")
					}
					_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"stream processing failed\"}}\n\n")
					if canFlush {
						flusher.Flush()
					}
				}
				return err
			}
		}

		if isDebugLogged {
			logging.Debug("Chunk to proxy", types.Inferences, "inference_id", inferenceId, "line", lineToProxy)
		}

		if clientGone {
			continue
		}
		if _, err := fmt.Fprintln(w, lineToProxy); err != nil {
			logging.Warn("The caller stopped reading, finishing the inference without it", types.Inferences,
				"inferenceId", inferenceId, "error", err)
			clientGone = true
			continue
		}
		eventOpen = lineToProxy != ""
		if canFlush && line == "" {
			flusher.Flush()
		}
	}
	if canFlush && !clientGone {
		flusher.Flush()
	}

	if err := scanner.Err(); err != nil {
		logging.Error("Error after streaming response", types.Inferences, "inferenceId", inferenceId, "error", err)
		return err
	}
	return nil
}
