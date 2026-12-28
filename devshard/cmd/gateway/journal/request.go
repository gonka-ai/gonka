package journal

import (
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/filters"
)

// RequestLine is what a finished, throttled, unread, refused or uncached request can no longer be asked, read on the handler goroutine.
type RequestLine struct {
	RequestID     string
	TraceID       string
	Model         string
	APIKeyID      string
	Shape         filters.Shape
	NormalizeTime time.Duration
	EscrowID      string
	ClientStream  bool
	Outcome       engine.RaceOutcome
	Verdict       string
	Bytes         int64
	Terminated    bool
	Elapsed       time.Duration
	RaceErr       error
	DeliverErr    error
	CacheHit      bool
	LimiterReason string
	InputTokens   int64
	OutputTokens  int64
	BodyErr       error
	Status        int
	RefusalReason string
}
