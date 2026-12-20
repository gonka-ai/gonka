package transport

import (
	"context"
	"strings"
	"sync"
	"testing"

	"devshard/logging"
)

type countingLogger struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *countingLogger) add(msg string) {
	c.mu.Lock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[msg]++
	c.mu.Unlock()
}

func (c *countingLogger) Info(msg string, _ ...any)  { c.add(msg) }
func (c *countingLogger) Warn(msg string, _ ...any)  { c.add(msg) }
func (c *countingLogger) Error(msg string, _ ...any) {}
func (c *countingLogger) Debug(msg string, _ ...any) {}

func (c *countingLogger) count(msg string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[msg]
}

// Test flow:
//  1. Parse a thousand repeats of a data line with no space, a non-object receipt, an empty receipt object, and a non-object meta line.
//  2. Assert each of sse_data_line_missing_space, sse_devshard_receipt, sse_receipt_unmarshal_failed, and sse_meta_unmarshal_failed is logged once.
func TestParseSSEResponseLogsEachFloodOnce(t *testing.T) {
	logger := &countingLogger{}
	logging.SetLogger(logger)
	t.Cleanup(func() { logging.SetLogger(logging.NewSlogAdapter()) })

	var body strings.Builder
	for range 1000 {
		body.WriteString("data:x\n")
		body.WriteString("data: {\"devshard_receipt\":1}\n")
		body.WriteString("data: {\"devshard_receipt\":{}}\n")
		body.WriteString("data: {\"devshard_meta\":1}\n")
	}
	client := &HTTPClient{escrowID: "escrow-1"}
	_, _ = client.parseSSEResponse(context.Background(), 1, strings.NewReader(body.String()), nil, nil)

	for _, msg := range []string{
		"sse_data_line_missing_space",
		"sse_devshard_receipt",
		"sse_receipt_unmarshal_failed",
		"sse_meta_unmarshal_failed",
	} {
		if got := logger.count(msg); got > 1 {
			t.Errorf("%s logged %d times, want at most 1", msg, got)
		}
		if got := logger.count(msg); got != 1 {
			t.Errorf("%s logged %d times, want 1", msg, got)
		}
	}
}
