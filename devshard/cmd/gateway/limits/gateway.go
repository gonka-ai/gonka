package limits

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	reasonTooManyConcurrentRequests = "too many concurrent requests"
	reasonTooManyInputTokens        = "too many input tokens in flight"
	reasonTooManyOutputTokens       = "too many output tokens in flight"
	reasonQueueTooDeep              = "queue is deeper than the wait budget can clear"
	admissionOpen                   = ""

	maxQueueHeadPasses       = 64
	queueHeadPatienceDivisor = 2
)

// ErrNoLiveWeight is the refusal for a model whose weight-derived token limit is zero: its hosts carry no capacity right now, which is an outage rather than a quota. ErrQueuedBytesFull is the refusal once the bodies waiting in the queue would pass MaxQueuedBytes. See capacity.md, "The gateway limiter".
var (
	ErrNoLiveWeight    = errors.New("the model's weight-derived token limit is zero")
	ErrQueuedBytesFull = errors.New("the gateway is holding as many queued request bodies as it can")
)

type RateLimitError struct {
	Reason     string
	RetryAfter time.Duration
}

// Label is the stable name a counter and a log line group by; Reason is the sentence a caller reads.
func (e *RateLimitError) Label() string {
	switch {
	case e == nil:
		return ""
	case e.Reason == reasonTooManyConcurrentRequests:
		return RejectionConcurrentRequests
	case e.Reason == reasonTooManyInputTokens:
		return RejectionInputTokens
	case e.Reason == reasonTooManyOutputTokens:
		return RejectionOutputTokens
	case e.Reason == reasonQueueTooDeep:
		return RejectionQueueDepth
	}
	return RejectionUnnamed
}

func (e *RateLimitError) Error() string {
	if e == nil {
		return "rate limit exceeded"
	}
	return fmt.Sprintf("rate limit exceeded: %s", e.Reason)
}

// ModelCapacity must arrive already availability- and block-filtered: Acquire never re-reads the snapshot.
type ModelCapacity struct {
	ScaleFactor                float64
	CurrentWeight              float64
	BaselineWeight             float64
	InputTokensPer10000Weight  float64
	OutputTokensPer10000Weight float64
	HostRoom                   TokenCost
}

func (c ModelCapacity) weightLimited() bool {
	return (c.InputTokensPer10000Weight > 0 || c.OutputTokensPer10000Weight > 0) && c.BaselineWeight > 0
}

// GatewayConfig's ByModel holds each named model's own caps, which replace the network ones for it.
type GatewayConfig struct {
	MaxConcurrent         int64
	MaxInputTokens        int64
	AcquireWait           time.Duration
	AdmissionQueuePerSlot int64
	MaxQueuedBytes        int64
	ByModel               map[string]GatewayConfig
}

func (c GatewayConfig) forModel(model string) GatewayConfig {
	if own, named := c.ByModel[model]; named {
		return own
	}
	return c
}

type modelCounter struct {
	inFlight int64
	tokens   TokenCost
	enforced admission
}

func (c *modelCounter) take(cost TokenCost) {
	c.inFlight++
	c.tokens.Input += cost.Input
	c.tokens.Output += cost.Output
}

func (c *modelCounter) give(cost TokenCost) {
	c.inFlight = max(c.inFlight-1, 0)
	c.tokens.Input = max(c.tokens.Input-cost.Input, 0)
	c.tokens.Output = max(c.tokens.Output-cost.Output, 0)
}

// Cap is one limit and what set it; Limit means nothing when BoundBy is CapUnlimited.
type Cap struct {
	Limit   int64
	BoundBy CapSource
}

// Caps is what a model's next request would be judged against.
type Caps struct {
	Concurrency  Cap
	InputTokens  Cap
	OutputTokens Cap

	NoLiveWeight bool
}

// waiter is one blocked Acquire; its reason is what a timed-out wait reports. See capacity.md, "The queue".
type waiter struct {
	model     string
	cost      TokenCost
	bodyBytes int64
	capacity  ModelCapacity
	reason    string
	ready     chan struct{}
	queuedAt  time.Time
	passedBy  int
}

// GatewayLimiter is the gateway-wide admission limiter, queued in arrival order and passed by what fits; each model records the cap it was last judged against.
type GatewayLimiter struct {
	mu          sync.Mutex
	cfg         GatewayConfig
	models      map[string]*modelCounter
	total       modelCounter
	queue       []*waiter
	queuedBytes int64
	now         func() time.Time
}

// InFlight is what one scope of the limiter currently holds.
type InFlight struct {
	Requests     int64
	InputTokens  int64
	OutputTokens int64
	QueueDepth   int

	QueuedInputTokens  int64
	QueuedOutputTokens int64
}

// Enforced is per model because there is no gateway-wide answer: two models rarely share one cap.
type Enforced struct {
	MaxConcurrentRequests   int64
	MaxInputTokensInFlight  int64
	MaxOutputTokensInFlight int64
}

type LimiterSnapshot struct {
	Total                            InFlight
	ByModel                          map[string]InFlight
	EnforcedByModel                  map[string]Enforced
	ConfiguredMaxConcurrentRequests  int64
	ConfiguredMaxInputTokensInFlight int64
	QueuedBytes                      int64
	ConfiguredMaxQueuedBytes         int64
}

func NewGatewayLimiter(cfg GatewayConfig) *GatewayLimiter {
	return &GatewayLimiter{cfg: cfg, models: map[string]*modelCounter{}, now: time.Now}
}

// Reconfigure replaces the caps and sweeps the queue. See capacity.md, "The queue".
func (l *GatewayLimiter) Reconfigure(cfg GatewayConfig) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg = cfg
	l.promoteLocked()
}

func (l *GatewayLimiter) Snapshot() LimiterSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	snapshot := LimiterSnapshot{
		Total:                            InFlight{Requests: l.total.inFlight, InputTokens: l.total.tokens.Input, OutputTokens: l.total.tokens.Output},
		ByModel:                          make(map[string]InFlight, len(l.models)),
		EnforcedByModel:                  make(map[string]Enforced, len(l.models)),
		ConfiguredMaxConcurrentRequests:  l.cfg.MaxConcurrent,
		ConfiguredMaxInputTokensInFlight: l.cfg.MaxInputTokens,
		QueuedBytes:                      l.queuedBytes,
		ConfiguredMaxQueuedBytes:         l.cfg.MaxQueuedBytes,
	}
	for model, counter := range l.models {
		snapshot.ByModel[model] = InFlight{Requests: counter.inFlight, InputTokens: counter.tokens.Input, OutputTokens: counter.tokens.Output}
		snapshot.EnforcedByModel[model] = counter.enforced.enforced()
	}
	for _, blocked := range l.queue {
		queued := snapshot.ByModel[blocked.model]
		queued.QueueDepth++
		queued.QueuedInputTokens += blocked.cost.Input
		queued.QueuedOutputTokens += blocked.cost.Output
		snapshot.ByModel[blocked.model] = queued
		snapshot.Total.QueueDepth++
		snapshot.Total.QueuedInputTokens += blocked.cost.Input
		snapshot.Total.QueuedOutputTokens += blocked.cost.Output
	}
	return snapshot
}

// Caps reads the limits a request for the model would meet now and records nothing in the limiter.
func (l *GatewayLimiter) Caps(model string, capacity ModelCapacity) Caps {
	model = strings.TrimSpace(model)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.admissionFor(model, TokenCost{}, capacity).caps()
}

// AcquireForModel takes one request's input tokens and its reserved output tokens, the same cost a host is later charged.
func (l *GatewayLimiter) AcquireForModel(ctx context.Context, model string, cost TokenCost, bodyBytes int64, capacity ModelCapacity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cost = normalizedCost(cost)
	model = strings.TrimSpace(model)

	l.mu.Lock()
	acquireWait := l.cfg.forModel(model).AcquireWait
	admitted := l.admissionFor(model, cost, capacity)
	counter := l.counterLocked(model)
	counter.enforced = admitted
	if admitted.noLiveWeight {
		l.mu.Unlock()
		return ErrNoLiveWeight
	}
	if reason := admitted.impossible(); reason != "" {
		l.mu.Unlock()
		return &RateLimitError{Reason: reason, RetryAfter: acquireWait}
	}
	// A freed slot goes to the queue under this same lock; a request that fits passes only waiters whose own tokens do not, and a starving head not at all.
	reason := admitted.blockedReason(counter.inFlight, counter.tokens)
	if reason == admissionOpen {
		reason = l.passQueueHeadLocked(model)
	}
	if reason == admissionOpen {
		l.takeLocked(counter, cost)
		l.mu.Unlock()
		return nil
	}
	if acquireWait <= 0 {
		l.mu.Unlock()
		return &RateLimitError{Reason: reason, RetryAfter: acquireWait}
	}

	if l.queueTooDeepLocked(model, admitted) {
		l.mu.Unlock()
		return &RateLimitError{Reason: reasonQueueTooDeep, RetryAfter: acquireWait}
	}

	if l.queuedBytesFullLocked(bodyBytes) {
		l.mu.Unlock()
		return ErrQueuedBytesFull
	}

	blocked := &waiter{model: model, cost: cost, bodyBytes: bodyBytes, capacity: capacity, reason: reason, ready: make(chan struct{}), queuedAt: l.now()}
	l.queue = append(l.queue, blocked)
	l.queuedBytes += bodyBytes
	l.promoteLocked() // capacity may already be free; the queue only enforces order, it is not a delay
	l.mu.Unlock()

	timer := time.NewTimer(acquireWait)
	defer timer.Stop()
	select {
	case <-blocked.ready:
		return nil
	case <-timer.C:
		if !l.dequeue(blocked) {
			return nil // promoted as the deadline fired: the slot is already ours
		}
		return &RateLimitError{Reason: blocked.reason, RetryAfter: acquireWait}
	case <-ctx.Done():
		if !l.dequeue(blocked) {
			l.ReleaseForModel(model, cost) // promoted for a caller that is already gone
		}
		return ctx.Err()
	}
}

// dequeue reports whether the waiter was still queued, meaning it never received a slot.
func (l *GatewayLimiter) dequeue(w *waiter) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, queued := range l.queue {
		if queued == w {
			l.queue = append(l.queue[:i], l.queue[i+1:]...)
			l.queuedBytes -= w.bodyBytes
			return true
		}
	}
	return false
}

// promoteLocked skips — rather than stops at — a waiter its own model cannot serve, until that model's head starves. See capacity.md, "The queue".
func (l *GatewayLimiter) promoteLocked() {
	heads := map[string]*waiter{}
	for i := 0; i < len(l.queue); {
		waiting := l.queue[i]
		head, behindHead := heads[waiting.model]
		if behindHead && l.starvingLocked(head) {
			i++
			continue
		}
		admitted := l.admissionFor(waiting.model, waiting.cost, waiting.capacity)
		counter := l.counterLocked(waiting.model)
		counter.enforced = admitted
		if admitted.blockedReason(counter.inFlight, counter.tokens) != admissionOpen {
			if !behindHead {
				heads[waiting.model] = waiting
			}
			i++
			continue
		}
		if behindHead {
			head.passedBy++
		}
		l.queue = append(l.queue[:i], l.queue[i+1:]...)
		l.queuedBytes -= waiting.bodyBytes
		l.takeLocked(counter, waiting.cost)
		close(waiting.ready)
	}
}

// passQueueHeadLocked counts a pass of the model's queue head, or names its cap when the head is starving and may not be passed.
func (l *GatewayLimiter) passQueueHeadLocked(model string) string {
	for _, head := range l.queue {
		if head.model != model {
			continue
		}
		if l.starvingLocked(head) {
			return head.reason
		}
		head.passedBy++
		return admissionOpen
	}
	return admissionOpen
}

// starvingLocked reports a head passed as often as the ceiling allows, or waiting longer than its share of the admission wait.
func (l *GatewayLimiter) starvingLocked(head *waiter) bool {
	patience := l.cfg.forModel(head.model).AcquireWait / queueHeadPatienceDivisor
	return head.passedBy >= maxQueueHeadPasses || !l.now().Before(head.queuedAt.Add(patience))
}

// queueTooDeepLocked reports a queue this request cannot reach the front of in time. See capacity.md, "The wait budget".
func (l *GatewayLimiter) queueTooDeepLocked(model string, admitted admission) bool {
	perSlot := l.cfg.forModel(model).AdmissionQueuePerSlot
	if perSlot <= 0 {
		return false
	}
	var queued int64
	var waiting TokenCost
	for _, blocked := range l.queue {
		if blocked.model == model {
			queued++
			waiting.Input += blocked.cost.Input
			waiting.Output += blocked.cost.Output
		}
	}
	return admitted.queueTooDeep(queued, waiting, perSlot)
}

func (l *GatewayLimiter) queuedBytesFullLocked(bodyBytes int64) bool {
	return l.cfg.MaxQueuedBytes > 0 && l.queuedBytes+bodyBytes > l.cfg.MaxQueuedBytes
}

func (l *GatewayLimiter) takeLocked(counter *modelCounter, cost TokenCost) {
	counter.take(cost)
	l.total.take(cost)
}

// admissionFor treats each model's configured maximum as its own budget. See capacity.md, "The gateway limiter".
func (l *GatewayLimiter) admissionFor(model string, cost TokenCost, capacity ModelCapacity) admission {
	own := l.cfg.forModel(model)
	return newAdmission(own.MaxConcurrent, own.MaxInputTokens, cost, capacity)
}

func (l *GatewayLimiter) ReleaseForModel(model string, cost TokenCost) {
	cost = normalizedCost(cost)
	model = strings.TrimSpace(model)

	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseLocked(model, cost)
	l.promoteLocked()
}

// releaseLocked leaves an idle counter in place so a quiet model reads zero instead of disappearing.
func (l *GatewayLimiter) releaseLocked(model string, cost TokenCost) {
	counter, ok := l.models[model]
	if !ok {
		return
	}
	counter.give(cost)
	l.total.give(cost)
}

func (l *GatewayLimiter) counterLocked(model string) *modelCounter {
	counter, ok := l.models[model]
	if !ok {
		counter = &modelCounter{}
		l.models[model] = counter
	}
	return counter
}

func normalizedCost(cost TokenCost) TokenCost {
	return TokenCost{Input: max(cost.Input, 1), Output: max(cost.Output, 0)}
}
