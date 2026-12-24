package mockopenai

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"strconv"
	"time"

	"devshard/testenv/replay"
)

// WideEmptyPromptTokens fits an unsigned token count but exceeds the signed range.
const WideEmptyPromptTokens uint64 = 10_000_000_000_000_000_000

// Config wires the mock OpenAI HTTP server.
type Config struct {
	Addr       string
	Faults     FaultConfig
	Workers    int
	Queue      int
	ReplayFile string
}

// Stats is the test-only request outcome snapshot exposed by a Mock ML node.
type Stats struct {
	ActiveRequests      int    `json:"active_requests"`
	AbortedRequests     uint64 `json:"aborted_requests"`
	RequestsReceived    uint64 `json:"requests_received"`
	SuccessfulResponses uint64 `json:"successful_responses"`
	FailedResponses     uint64 `json:"failed_responses"`
	Timeouts            uint64 `json:"timeouts"`
	ReplayHits          uint64 `json:"replay_hits"`
	ReplayMisses        uint64 `json:"replay_misses"`
}

// DefaultConfig returns local dev defaults.
func DefaultConfig() Config {
	return Config{
		Addr: ":8088",
		Faults: FaultConfig{
			StreamChunkDelay: 5 * time.Millisecond,
		},
	}
}

// FaultConfig holds runtime fault-injection knobs (env or POST /testenv/fault).
//
// Latency delays Validate only (non-stream JSON or an enforced-token replay). StreamFirstTokenDelay delays
// the first SSE chunk (Execute TTFT). StreamChunkDelay sleeps after each
// flushed chunk, so the first token stays immediate when StreamFirstTokenDelay
// is zero. Do not put Validate latency in front of the first stream chunk.
type FaultConfig struct {
	Latency               time.Duration
	StreamFirstTokenDelay time.Duration
	HTTPStatus            int // 0 = OK
	FailureRate           float64
	Hang                  bool // accept the request and wait for its context to be cancelled
	DropFirstChunk        bool
	PartialStream         bool   // omit final chunk + [DONE]
	SSEErrorMessage       string // if set: HTTP 200 stream with OpenAI/vLLM error event + [DONE]
	StreamChunkDelay      time.Duration
	// PauseStream holds the stream after two content tokens until testenv release.
	// A signed host forwards the first token only when the next one arrives, so
	// pausing after one token never produces a chunk the client can see.
	PauseStream bool
	// StreamErrorEnvelope returns HTTP 200 text/event-stream with an OpenAI
	// error envelope and [DONE], matching vLLM EngineCore failures. Distinct
	// from HTTPStatus >= 400, which is a JSON 5xx with no Finish.
	StreamErrorEnvelope bool
	// EmptyStream answers a stream with a role delta, finish_reason stop and
	// [DONE] but no content, like a backend that accepted and produced nothing.
	EmptyStream bool
	// EmptyStreamUsage includes input usage in the final empty stream chunk.
	EmptyStreamUsage bool
	// WideEmptyUsage appends a usage event outside the signed int64 range.
	WideEmptyUsage bool
	// StreamFirstTokenP99 and StreamChunkP99 turn the fixed delays into
	// lognormal draws with the fixed value as median. Zero or <= median keeps
	// the delay fixed. JitterSeed mixes with the request body per request.
	StreamFirstTokenP99 time.Duration
	StreamChunkP99      time.Duration
	JitterSeed          uint64

	OverclaimOutputRate        float64
	OverclaimInputRate         float64
	EmptyStreamRate            float64
	TokensPerChunk             int
	OverclaimOutputShortTokens int
}

// ShouldFail deterministically selects requests for a configured failure
// rate. The request body includes the load-generator request ID, so a fixed
// scenario seed produces the same failure pattern on every run.
func (f FaultConfig) ShouldFail(body []byte) bool {
	if f.FailureRate <= 0 {
		return false
	}
	if f.FailureRate >= 1 {
		return true
	}
	sum := sha256.Sum256(body)
	sample := binary.BigEndian.Uint64(sum[:8])
	return float64(sample)/float64(^uint64(0)) < f.FailureRate
}

// z99 is the standard normal quantile at 0.99.
const z99 = 2.3263478740408408

// StreamJitter draws per-request stream delays. It is seeded from JitterSeed
// and the request body, so a given request gets the same delays on every run
// regardless of arrival order.
type StreamJitter struct {
	firstToken, firstTokenP99 time.Duration
	chunk, chunkP99           time.Duration
	rng                       *rand.Rand
}

// NewStreamJitter builds the delay source for one request.
func (f FaultConfig) NewStreamJitter(body []byte) *StreamJitter {
	h := fnv.New64a()
	_, _ = h.Write(body)
	return &StreamJitter{
		firstToken:    f.StreamFirstTokenDelay,
		firstTokenP99: f.StreamFirstTokenP99,
		chunk:         f.StreamChunkDelay,
		chunkP99:      f.StreamChunkP99,
		rng:           rand.New(rand.NewPCG(f.JitterSeed, h.Sum64())),
	}
}

// FirstToken returns the delay before the first SSE chunk.
func (j *StreamJitter) FirstToken() time.Duration {
	return j.draw(j.firstToken, j.firstTokenP99)
}

// Chunk returns the delay after one flushed SSE chunk.
func (j *StreamJitter) Chunk() time.Duration {
	return j.draw(j.chunk, j.chunkP99)
}

func (j *StreamJitter) draw(median, p99 time.Duration) time.Duration {
	if median <= 0 || p99 <= median {
		return median
	}
	sigma := math.Log(float64(p99)/float64(median)) / z99
	return time.Duration(float64(median) * math.Exp(sigma*j.rng.NormFloat64()))
}

// FaultPatch is the JSON body for POST /testenv/fault.
type FaultPatch struct {
	AbortActive         *bool   `json:"abort_active,omitempty"` // one-shot cancellation; false is a no-op
	LatencyMs           *int    `json:"latency_ms,omitempty"`
	StreamTTFTMs        *int    `json:"stream_ttft_ms,omitempty"`
	HTTPStatus          *int    `json:"http_status,omitempty"`
	DropFirstChunk      *bool   `json:"drop_first_chunk,omitempty"`
	PartialStream       *bool   `json:"partial_stream,omitempty"`
	SSEErrorMessage     *string `json:"sse_error_message,omitempty"`
	StreamChunkDelay    *int    `json:"stream_chunk_delay_ms,omitempty"`
	PauseStream         *bool   `json:"pause_stream,omitempty"`
	StreamErrorEnvelope *bool   `json:"stream_error_envelope,omitempty"`
	Hang                *bool   `json:"hang,omitempty"`
	EmptyStream         *bool   `json:"empty_stream,omitempty"`
	EmptyStreamUsage    *bool   `json:"empty_stream_usage,omitempty"`
	WideEmptyUsage      *bool   `json:"wide_empty_usage,omitempty"`

	OverclaimOutputRate        *float64 `json:"overclaim_output_rate,omitempty"`
	OverclaimInputRate         *float64 `json:"overclaim_input_rate,omitempty"`
	EmptyStreamRate            *float64 `json:"empty_stream_rate,omitempty"`
	TokensPerChunk             *int     `json:"tokens_per_chunk,omitempty"`
	OverclaimOutputShortTokens *int     `json:"overclaim_output_short_tokens,omitempty"`
}

func (p FaultPatch) apply(dst *FaultConfig) {
	if p.OverclaimOutputRate != nil {
		dst.OverclaimOutputRate = *p.OverclaimOutputRate
	}
	if p.OverclaimInputRate != nil {
		dst.OverclaimInputRate = *p.OverclaimInputRate
	}
	if p.EmptyStreamRate != nil {
		dst.EmptyStreamRate = *p.EmptyStreamRate
	}
	if p.TokensPerChunk != nil {
		dst.TokensPerChunk = *p.TokensPerChunk
	}
	if p.OverclaimOutputShortTokens != nil {
		dst.OverclaimOutputShortTokens = *p.OverclaimOutputShortTokens
	}
	if p.LatencyMs != nil {
		dst.Latency = time.Duration(*p.LatencyMs) * time.Millisecond
	}
	if p.StreamTTFTMs != nil {
		dst.StreamFirstTokenDelay = time.Duration(*p.StreamTTFTMs) * time.Millisecond
	}
	if p.HTTPStatus != nil {
		dst.HTTPStatus = *p.HTTPStatus
	}
	if p.DropFirstChunk != nil {
		dst.DropFirstChunk = *p.DropFirstChunk
	}
	if p.PartialStream != nil {
		dst.PartialStream = *p.PartialStream
	}
	if p.SSEErrorMessage != nil {
		dst.SSEErrorMessage = *p.SSEErrorMessage
	}
	if p.StreamChunkDelay != nil {
		dst.StreamChunkDelay = time.Duration(*p.StreamChunkDelay) * time.Millisecond
	}
	if p.PauseStream != nil {
		dst.PauseStream = *p.PauseStream
	}
	if p.StreamErrorEnvelope != nil {
		dst.StreamErrorEnvelope = *p.StreamErrorEnvelope
	}
	if p.Hang != nil {
		dst.Hang = *p.Hang
	}
	if p.EmptyStream != nil {
		dst.EmptyStream = *p.EmptyStream
	}
	if p.EmptyStreamUsage != nil {
		dst.EmptyStreamUsage = *p.EmptyStreamUsage
	}
	if p.WideEmptyUsage != nil {
		dst.WideEmptyUsage = *p.WideEmptyUsage
	}
}

// OpenAIErrorBody is the nested OpenAI/vLLM error JSON shape.
func OpenAIErrorBody(status int, message string) map[string]any {
	if message == "" {
		message = "mock-openai fault injection"
	}
	typ := "InternalServerError"
	if status >= 400 && status < 500 {
		typ = "BadRequestError"
	}
	return map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    typ,
			"param":   nil,
			"code":    status,
		},
	}
}

// ChatRequest is the subset of OpenAI chat completion we care about.
type ChatRequest struct {
	Model       string          `json:"model"`
	Messages    []ChatMessage   `json:"messages"`
	Stream      bool            `json:"stream"`
	MaxTokens   int             `json:"max_tokens,omitempty"`
	Seed        *int            `json:"seed,omitempty"`
	Logprobs    bool            `json:"logprobs,omitempty"`
	TopLogprobs int             `json:"top_logprobs,omitempty"`
	Raw         json.RawMessage `json:"-"`
}

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func replayMessages(messages []ChatMessage) []replay.Message {
	out := make([]replay.Message, len(messages))
	for i, message := range messages {
		out[i] = replay.Message{Role: message.Role, Content: message.Content}
	}
	return out
}

// completionText derives deterministic assistant text from model + messages.
// stream / stream_options are excluded so a forced-upstream streaming request
// yields the same seed as the equivalent non-streaming request.
//
// The text is cut or padded to max_tokens, one token per rune, so an honest replay never has more
// positions than max_tokens and citest can force aggregate spill / oversize without a real long generation.
func completionText(body []byte) string {
	var req struct {
		Model     string        `json:"model"`
		Messages  []ChatMessage `json:"messages"`
		MaxTokens int           `json:"max_tokens"`
	}
	seed := body
	if err := json.Unmarshal(body, &req); err == nil {
		if canonical, err := json.Marshal(struct {
			Model    string        `json:"model"`
			Messages []ChatMessage `json:"messages"`
		}{Model: req.Model, Messages: req.Messages}); err == nil {
			seed = canonical
		}
	}
	sum := sha256.Sum256(seed)
	base := "mock-openai:" + hex.EncodeToString(sum[:8])
	runes := []rune(base)
	if req.MaxTokens > 0 && req.MaxTokens < len(runes) {
		return string(runes[:req.MaxTokens])
	}
	for len(runes) < req.MaxTokens {
		runes = append(runes, 'x')
	}
	return string(runes)
}

func promptTokenEstimate(body []byte) int {
	return promptTokenEstimateBytes(len(body))
}

func promptTokenEstimateBytes(bodyBytes int) int {
	const bytesPerToken = 4
	const minimumPromptTokens = 1
	if bodyBytes == 0 {
		return minimumPromptTokens
	}
	tokens := bodyBytes / bytesPerToken
	if tokens < minimumPromptTokens {
		return minimumPromptTokens
	}
	return tokens
}

// buildLogprobContent returns OpenAI-shaped logprobs.content entries for text.
// topN mirrors the request's top_logprobs (gateway forces 5 upstream).
//
// "token" is a numeric token ID (decimal string), matching vLLM after
// gm/enforced-str. The position's decoded text lives in "bytes" (UTF-8 code units as
// []int — []byte would JSON-encode as base64 and break completionapi.Response).
// Validators reject decoded-text tokens via HasNonNumericTokens before the
// ML replay; citest SlowMockOpenAI needs that replay so leases stay pending.
func buildLogprobContent(text string, topN int) []map[string]any {
	if topN < 0 {
		topN = 0
	}
	if topN > 20 {
		topN = 20
	}
	var out []map[string]any
	for _, r := range []rune(text) {
		tok := string(r)
		id := mockTokenID(tok)
		entry := map[string]any{
			"token":   id,
			"logprob": -0.1,
			"bytes":   utf8CodeUnits(tok),
		}
		tops := make([]map[string]any, 0, topN)
		for i := 0; i < topN; i++ {
			alt := tok
			if i > 0 {
				alt = tok + string(rune('a'+i-1))
			}
			altID := mockTokenID(alt)
			// vLLM spells an alternative's bytes from its id string, which the compressor checks.
			tops = append(tops, map[string]any{
				"token":   altID,
				"logprob": -0.1 - float64(i),
				"bytes":   utf8CodeUnits(altID),
			})
		}
		entry["top_logprobs"] = tops
		out = append(out, entry)
	}
	return out
}

// mockTokenID maps token text to a stable non-negative decimal id so executor
// and validator logprobs compare equal, and HasNonNumericTokens stays false.
func mockTokenID(s string) string {
	const replayTokenIDLimit = 9_000_000

	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	n := h.Sum32() % replayTokenIDLimit
	if n == 0 {
		n = 1
	}
	return strconv.FormatUint(uint64(n), 10)
}

func utf8CodeUnits(s string) []int {
	b := []byte(s)
	out := make([]int, len(b))
	for i, c := range b {
		out[i] = int(c)
	}
	return out
}
