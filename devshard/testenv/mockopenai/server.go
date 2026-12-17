package mockopenai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"devshard/testenv/replay"

	"github.com/labstack/echo/v4"
)

// Server serves OpenAI-compatible /v1/chat/completions.
type Server struct {
	echo            *echo.Echo
	replay          *replay.Dataset
	mu              sync.RWMutex
	fault           FaultConfig
	streamGate      chan struct{}
	active          map[uint64]context.CancelFunc
	nextRequest     uint64
	abortedRequests uint64
	capacity        chan struct{}
	workers         chan struct{}
	journal         executionJournal
	stats           struct {
		requestsReceived    atomic.Uint64
		successfulResponses atomic.Uint64
		failedResponses     atomic.Uint64
		timeouts            atomic.Uint64
		replayHits          atomic.Uint64
		replayMisses        atomic.Uint64
	}
}

// NewServer builds the HTTP server.
func NewServer(cfg Config) *Server {
	server, err := NewServerWithError(cfg)
	if err != nil {
		panic(err)
	}
	return server
}

// NewServerWithError builds the HTTP server and loads an optional replay file.
func NewServerWithError(cfg Config) (*Server, error) {
	if err := cfg.Faults.validateUsageFaults(); err != nil {
		return nil, err
	}
	s := &Server{fault: cfg.Faults, active: make(map[uint64]context.CancelFunc)}
	if cfg.ReplayFile != "" {
		dataset, err := replay.LoadFile(cfg.ReplayFile)
		if err != nil {
			return nil, fmt.Errorf("load replay file: %w", err)
		}
		s.replay = dataset
	}
	if cfg.Workers > 0 {
		s.capacity = make(chan struct{}, cfg.Workers+cfg.Queue)
		s.workers = make(chan struct{}, cfg.Workers)
	}
	if s.fault.PauseStream {
		s.streamGate = make(chan struct{})
	}
	e := echo.New()
	e.HideBanner = true
	e.POST("/v1/chat/completions", s.handleChatCompletions)
	e.GET("/healthz", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })
	e.GET("/testenv/stats", s.handleStats)
	e.GET("/testenv/executions", s.handleExecutions)
	e.POST("/v1/chat/completions/render", s.handleRender)
	e.POST("/api/v1/models/status", s.handleModelStatus)
	e.POST("/testenv/fault", s.handleFaultPatch)
	e.POST("/testenv/stream/release", s.handleStreamRelease)
	s.echo = e
	return s, nil
}

// handleModelStatus is the small ML-node management contract real DAPI uses
// before it makes a node available for inference.
func (s *Server) handleModelStatus(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]string{"status": "DOWNLOADED"})
}

func (s *Server) patchFault(p FaultPatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.fault
	p.apply(&next)
	if err := next.validateUsageFaults(); err != nil {
		return err
	}
	if p.AbortActive != nil && *p.AbortActive {
		for _, cancel := range s.active {
			cancel()
		}
		s.abortedRequests += uint64(len(s.active))
	}
	if p.PauseStream != nil {
		if *p.PauseStream {
			s.releaseStreamLocked()
			s.streamGate = make(chan struct{})
		} else {
			s.releaseStreamLocked()
		}
	}
	s.fault = next
	return nil
}

func (s *Server) streamFaults() (FaultConfig, <-chan struct{}, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.fault, s.streamGate, time.Now().UTC()
}

func (s *Server) releaseStreamLocked() {
	if s.streamGate == nil {
		return
	}
	select {
	case <-s.streamGate:
	default:
		close(s.streamGate)
	}
}

func (s *Server) handleStreamRelease(c echo.Context) error {
	s.mu.Lock()
	s.releaseStreamLocked()
	s.fault.PauseStream = false
	s.mu.Unlock()
	return c.JSON(http.StatusOK, map[string]string{"status": "released"})
}

func (s *Server) handleFaultPatch(c echo.Context) error {
	var p FaultPatch
	if err := c.Bind(&p); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if err := s.patchFault(p); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleStats(c echo.Context) error {
	s.mu.RLock()
	active, aborted := len(s.active), s.abortedRequests
	s.mu.RUnlock()
	return c.JSON(http.StatusOK, Stats{
		ActiveRequests: active, AbortedRequests: aborted,
		RequestsReceived:    s.stats.requestsReceived.Load(),
		SuccessfulResponses: s.stats.successfulResponses.Load(),
		FailedResponses:     s.stats.failedResponses.Load(),
		Timeouts:            s.stats.timeouts.Load(),
		ReplayHits:          s.stats.replayHits.Load(),
		ReplayMisses:        s.stats.replayMisses.Load(),
	})
}

func (s *Server) recordFailure(ctx context.Context) {
	if ctx.Err() != nil {
		s.stats.timeouts.Add(1)
		return
	}
	s.stats.failedResponses.Add(1)
}

func (s *Server) handleChatCompletions(c echo.Context) error {
	s.stats.requestsReceived.Add(1)
	ctx, cancel := context.WithCancel(c.Request().Context())
	c.SetRequest(c.Request().WithContext(ctx))
	s.mu.Lock()
	s.nextRequest++
	requestID := s.nextRequest
	s.active[requestID] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.active, requestID)
		s.mu.Unlock()
	}()
	if !s.acquire(c.Request().Context()) {
		s.recordFailure(c.Request().Context())
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "mock-openai capacity exhausted"})
	}
	defer s.release()

	f, streamGate, started := s.streamFaults()
	if f.Hang {
		// net/http notices a caller that hung up only once the body is read; unread, a held
		// request outlives the caller's deadline and keeps its capacity slot after the hang lifts.
		_, _ = io.Copy(io.Discard, c.Request().Body)
		<-c.Request().Context().Done()
		s.stats.timeouts.Add(1)
		return c.Request().Context().Err()
	}
	if f.StreamErrorEnvelope {
		s.stats.failedResponses.Add(1)
		return s.streamErrorEnvelope(c)
	}
	if f.HTTPStatus >= 400 {
		s.stats.failedResponses.Add(1)
		return c.JSON(f.HTTPStatus, OpenAIErrorBody(f.HTTPStatus, "mock-openai fault injection"))
	}

	body, err := readBody(c.Request())
	if err != nil {
		s.recordFailure(c.Request().Context())
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	var req ChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.recordFailure(c.Request().Context())
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if req.Model == "" {
		req.Model = "test-model"
	}

	// Latency delays Validate (non-stream JSON or an enforced-token replay) only.
	// Stream first-token delay is StreamFirstTokenDelay inside streamCompletion;
	// StreamChunkDelay sleeps after each flushed chunk.
	enforcedReplay := isValidationReplay(body)
	replayed := enforcedReplay || hasValidationRequestID(c.Request())
	record := newExecutionRecord(c.Request(), req, replayed, started)
	defer func() { s.journal.add(record) }()
	selection := body
	if record.PromptRequest != absentJournalKey {
		selection = []byte(record.PromptRequest)
	}
	f, fault := f.executionFault(selection, req.Stream, replayed)
	record.Fault = fault
	validate := !req.Stream || enforcedReplay
	if validate {
		f.StreamFirstTokenDelay = 0
		f.StreamChunkDelay = 0
		f.DropFirstChunk = false
		f.PartialStream = false
		f.SSEErrorMessage = ""
		f.PauseStream = false
	}
	if f.Latency > 0 && validate {
		if err := waitForLatency(c.Request().Context(), f.Latency); err != nil {
			s.recordFailure(c.Request().Context())
			return err
		}
	}

	if f.HTTPStatus >= 400 || f.FailureRate > 0 {
		selected := f.FailureRate <= 0 || f.ShouldFail(body)
		if selected {
			status := f.HTTPStatus
			if status < 400 {
				status = http.StatusServiceUnavailable
			}
			s.stats.failedResponses.Add(1)
			return c.JSON(status, map[string]string{"error": "mock-openai fault injection"})
		}
	}

	text := completionText(body)
	if s.replay != nil {
		sample, _, ok := s.replay.Lookup(req.Model, replayMessages(req.Messages))
		if !ok {
			s.stats.replayMisses.Add(1)
			return c.JSON(http.StatusNotFound, map[string]string{"error": "mock-openai replay sample not found"})
		}
		s.stats.replayHits.Add(1)
		text = sample.Response.Content
	}
	if fault == FaultOutputOverclaim && f.OverclaimOutputShortTokens != fullOutputLength {
		tokens := []rune(text)
		text = string(tokens[:min(len(tokens), f.OverclaimOutputShortTokens)])
	}
	if req.Stream {
		err := s.streamCompletion(c, req, text, body, f, streamGate, &record)
		if err != nil || f.PartialStream || f.DropFirstChunk || f.EmptyStream {
			s.recordFailure(c.Request().Context())
			return err
		}
		s.stats.successfulResponses.Add(1)
		return nil
	}
	err = s.jsonCompletion(c, req, text, body, &record)
	if err != nil {
		s.recordFailure(c.Request().Context())
		return err
	}
	s.stats.successfulResponses.Add(1)
	return nil
}

func (s *Server) acquire(ctx context.Context) bool {
	if s.capacity == nil {
		return true
	}
	select {
	case s.capacity <- struct{}{}:
	case <-ctx.Done():
		return false
	default:
		return false
	}
	select {
	case s.workers <- struct{}{}:
		return true
	case <-ctx.Done():
		<-s.capacity
		return false
	}
}

func (s *Server) release() {
	if s.capacity == nil {
		return
	}
	<-s.workers
	<-s.capacity
}

func (s *Server) jsonCompletion(c echo.Context, req ChatRequest, text string, body []byte, record *ExecutionRecord) error {
	promptTok := promptTokenEstimate(body)
	completionTok := len(text) / 4
	if completionTok < 1 {
		completionTok = 1
	}
	promptTok, completionTok = record.claims(promptTok, completionTok, len(body), utf8.RuneCountInString(text))
	choice := map[string]any{
		"index": 0,
		"message": map[string]any{
			"role":    "assistant",
			"content": text,
		},
		"finish_reason": "stop",
	}
	if req.Logprobs {
		choice["logprobs"] = map[string]any{
			"content": buildLogprobContent(text, req.TopLogprobs),
		}
	} else {
		choice["logprobs"] = nil
	}
	resp := map[string]any{
		"id":      "chatcmpl-mockopenai",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{choice},
		"usage": map[string]any{
			"prompt_tokens":     promptTok,
			"completion_tokens": completionTok,
			"total_tokens":      promptTok + completionTok,
		},
	}
	if err := c.JSON(http.StatusOK, resp); err != nil {
		return err
	}
	record.Produced = uint64(utf8.RuneCountInString(text))
	record.ProducedBytes = uint64(len(text))
	record.recordUsage(uint64(promptTok), uint64(completionTok))
	record.Complete = true
	return nil
}

func (s *Server) streamCompletion(c echo.Context, req ChatRequest, text string, body []byte, f FaultConfig, streamGate <-chan struct{}, record *ExecutionRecord) error {
	jitter := f.NewStreamJitter(body)
	if err := waitForLatency(c.Request().Context(), jitter.FirstToken()); err != nil {
		return err
	}
	c.Response().Header().Set(echo.HeaderContentType, "text/event-stream")
	c.Response().Header().Set("Cache-Control", "no-cache")
	c.Response().Header().Set("Connection", "keep-alive")
	c.Response().WriteHeader(http.StatusOK)

	w := c.Response().Writer
	flusher, _ := w.(http.Flusher)
	created := time.Now().Unix()
	id := "chatcmpl-mockopenai"
	model := req.Model

	writeChunk := func(delta map[string]any, finish *string, logprobs any) error {
		choice := map[string]any{"index": 0, "delta": delta, "logprobs": logprobs}
		if finish != nil {
			choice["finish_reason"] = *finish
		} else {
			choice["finish_reason"] = nil
		}
		chunk := map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []map[string]any{choice},
		}
		if f.EmptyStream && f.EmptyStreamUsage && finish != nil {
			promptTokens := promptTokenEstimate(body)
			chunk["usage"] = map[string]int{
				"prompt_tokens": promptTokens, "completion_tokens": 0, "total_tokens": promptTokens,
			}
		}
		data, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return err
		}
		if content, ok := delta["content"].(string); ok {
			count := utf8.RuneCountInString(content)
			record.Produced += uint64(count)
			record.ProducedBytes += uint64(len(content))
			record.TokensPerChunk = max(record.TokensPerChunk, count)
			if count > 0 {
				record.ContentEvents++
			}
		}
		if f.EmptyStream && f.EmptyStreamUsage && finish != nil {
			record.recordUsage(uint64(promptTokenEstimate(body)), 0)
		}
		if flusher != nil {
			flusher.Flush()
		}
		if d := jitter.Chunk(); d > 0 {
			time.Sleep(d)
		}
		return nil
	}

	if f.EmptyStream {
		stop := "stop"
		if err := writeChunk(map[string]any{"role": "assistant"}, nil, nil); err != nil {
			return err
		}
		if err := writeChunk(map[string]any{}, &stop, nil); err != nil {
			return err
		}
		if f.WideEmptyUsage {
			if _, err := fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":0}}\n\n", WideEmptyPromptTokens); err != nil {
				return err
			}
			record.recordUsage(WideEmptyPromptTokens, 0)
		}
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			return err
		}
		record.Complete = true
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	tokens := []rune(text)
	if len(tokens) == 0 {
		tokens = []rune(" ")
	}
	// vLLM-style streaming error: optional content prefix, then error event + [DONE].
	if msg := strings.TrimSpace(f.SSEErrorMessage); msg != "" {
		// Emit a short content prefix so partial body capture has bytes before the error.
		prefix := tokens
		if len(prefix) > 4 {
			prefix = prefix[:4]
		}
		for _, r := range prefix {
			if err := writeChunk(map[string]any{"content": string(r)}, nil, nil); err != nil {
				return err
			}
		}
		errPayload, err := json.Marshal(OpenAIErrorBody(500, msg))
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", errPayload); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			return err
		}
		record.Complete = true
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	first := true
	paused := false
	contentSent := 0
	const pauseAfterTokens = 2
	const tokensPerDefaultChunk = 1
	for i := 0; i < len(tokens); {
		end := min(i+max(tokensPerDefaultChunk, f.TokensPerChunk), len(tokens))
		if f.PartialStream {
			end = min(end, len(tokens)/2+1)
		}
		// The signed host needs two content events to release the first, so keep the two pre-pause events single-token.
		if !paused && f.PauseStream && streamGate != nil {
			end = min(end, i+tokensPerDefaultChunk)
		}
		if first && f.DropFirstChunk {
			i = end
			first = false
			if f.PartialStream && i == len(tokens)/2+1 {
				return nil
			}
			continue
		}
		first = false
		content := string(tokens[i:end])
		contentSent += end - i
		i = end
		var logprobs any
		if req.Logprobs {
			logprobs = map[string]any{
				"content": buildLogprobContent(content, req.TopLogprobs),
			}
		}
		if err := writeChunk(map[string]any{"content": content}, nil, logprobs); err != nil {
			return err
		}
		// Two tokens: the signed host releases the first only when the second arrives.
		if !paused && f.PauseStream && streamGate != nil && contentSent >= pauseAfterTokens {
			paused = true
			select {
			case <-streamGate:
			case <-c.Request().Context().Done():
				return c.Request().Context().Err()
			}
		}
		if f.PartialStream && i == len(tokens)/2+1 {
			return nil
		}
	}
	if f.PartialStream {
		return nil
	}
	stop := "stop"
	if err := writeChunk(map[string]any{"content": ""}, &stop, nil); err != nil {
		return err
	}
	promptTok := promptTokenEstimate(body)
	completionTok := len(text) / 4
	if completionTok < 1 {
		completionTok = 1
	}
	promptTok, completionTok = record.claims(promptTok, completionTok, len(body), int(record.Produced))
	usageChunk := map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		"usage": map[string]any{
			"prompt_tokens": promptTok, "completion_tokens": completionTok, "total_tokens": promptTok + completionTok,
		},
	}
	ud, _ := json.Marshal(usageChunk)
	if _, err := fmt.Fprintf(w, "data: %s\n\n", ud); err != nil {
		return err
	}
	record.recordUsage(uint64(promptTok), uint64(completionTok))
	if flusher != nil {
		flusher.Flush()
	}
	if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	record.Complete = true
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

func isValidationReplay(body []byte) bool {
	var probe struct {
		EnforcedTokens json.RawMessage `json:"enforced_tokens"`
	}
	return json.Unmarshal(body, &probe) == nil && len(probe.EnforcedTokens) > 0 && string(probe.EnforcedTokens) != "null"
}

func waitForLatency(ctx context.Context, latency time.Duration) error {
	if latency <= 0 {
		return nil
	}
	timer := time.NewTimer(latency)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const engineCoreErrorEvent = `data: {"error":{"code":500,"message":"EngineCore encountered an issue. See stack trace (above) for the root cause.","param":null,"type":"InternalServerError"},"id":"chatcmpl-mockopenai"}`

func (s *Server) streamErrorEnvelope(c echo.Context) error {
	c.Response().Header().Set(echo.HeaderContentType, "text/event-stream")
	c.Response().Header().Set("Cache-Control", "no-cache")
	c.Response().Header().Set("Connection", "keep-alive")
	c.Response().WriteHeader(http.StatusOK)
	w := c.Response().Writer
	flusher, _ := w.(http.Flusher)
	if _, err := fmt.Fprintf(w, "%s\n\n", engineCoreErrorEvent); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return []byte("{}"), nil
	}
	defer r.Body.Close()
	const max = 4 << 20
	lr := http.MaxBytesReader(nil, r.Body, max)
	body, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return []byte("{}"), nil
	}
	return body, nil
}

// Handler returns the root http.Handler (tests).
func (s *Server) Handler() http.Handler {
	if s == nil || s.echo == nil {
		return nil
	}
	return s.echo
}

// Serve listens until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, addr string) error {
	if s == nil || s.echo == nil {
		return nil
	}
	s.echo.Server.BaseContext = func(net.Listener) context.Context { return ctx }
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.echo.Shutdown(shCtx)
	}()
	if err := s.echo.Start(addr); err != nil && err != http.ErrServerClosed {
		return err
	}
	return ctx.Err()
}
