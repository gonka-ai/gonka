package engine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/scheduler"
	"devshard/host"
	"devshard/transport"
	"devshard/user"
)

const maxUpstreamBodyLogged = 256

// See README.md, "Errors the engine returns".
var (
	ErrStateRootDivergence  = errors.New("post state root divergence")
	ErrLocalRootUnavailable = errors.New("local post state root unavailable")
)

// dispatcher is the engine's only route to a host; an adapter over devshard/user.Session satisfies it. See race.md, "Deadlines".
type dispatcher interface {
	// CatchUp runs onFault at most once, on the caller's goroutine, when the catch-up finds the host unreachable.
	CatchUp(ctx context.Context, nonce scheduler.Prepared, onFault func()) error
	Send(ctx context.Context, nonce scheduler.Prepared, stream io.Writer, onReceipt func()) (Response, error)
}

// Response is one host's reply, forwarded untouched: only the session that produced it can apply the rest.
type Response interface {
	Confirmed() bool
	// ConfirmedAt is the executor's wall clock in seconds when it signed; 0 when not an executor.
	ConfirmedAt() int64
	// ReleaseFinish lets the host's Finish for this nonce into a diff again; the session holds it from the moment the reply lands.
	ReleaseFinish()
	// FinishTx is the host's Finish for this nonce as its reply carried it; nil when the reply carried none.
	FinishTx() []byte
	// ChatFrames is the gateway's view of the executor's frame signatures. The zero check means none were read.
	ChatFrames() host.ChatFrameCheck
}

// chunkFacts is what one SSE chunk carried. See README, "Classification and reassembly".
type chunkFacts struct {
	Content       bool
	ContentSource string

	Error             bool
	ErrorSource       string
	ErrorCode         string
	ErrorType         string
	ErrorMessage      string
	ErrorPayload      string
	CapabilityRefused bool
	Capability        CapabilitySignal

	UsageCompletionTokens int64
	UsagePromptTokens     int64
	LogprobTokens         int64
	TokensBurned          bool
	LogprobsDecoded       bool
	FinishReason          string
	ContentEvents         int
	UnreadablePayloads    int
	ChoiceZeroContent     bool
	Unmeasured            bool
}

// streamClassifier reassembles one attempt's SSE bytes and reports what they contained; Release frees the buffer.
type streamClassifier interface {
	Classify(chunk []byte) chunkFacts
	Flush() chunkFacts
	Release()
}

// AttemptSpec is everything one attempt needs, fixed at construction; Events must be drained until AttemptDone. See rules.md, "1. A committed nonce is always settled".
type AttemptSpec struct {
	Escrow      string
	Model       string
	Participant string
	HostIdx     int
	HostLabel   string
	Role        AttemptRole
	StartReason StartReason
	Suspicious  bool

	Nonce scheduler.Prepared

	Dispatch      dispatcher
	ReleaseSlot   func()
	Classifier    streamClassifier
	Sink          io.Writer
	Now           func() time.Time
	PoCGenerating func() bool

	Events   chan<- AttemptEvent
	Reported <-chan struct{}
}

type AttemptEventKind int

const (
	AttemptDispatched AttemptEventKind = iota
	AttemptCatchUpFaulted
	AttemptReceipt
	AttemptContent
	AttemptChunk
	AttemptUnderFloor
	AttemptSlowOutput
	AttemptRateOK
	AttemptDone
)

type AttemptEvent struct {
	Kind  AttemptEventKind
	Nonce uint64
	At    time.Time

	Outcome   *AttemptOutcome
	Lifecycle Lifecycle
}

// attemptState is owned by the attempt's own goroutine alone. See README, "Who owns which state".
type attemptState struct {
	sendTime     time.Time
	receiptTime  time.Time
	firstToken   time.Time
	firstContent time.Time
	completed    time.Time

	contentChunks int64
	streamChunks  int64
	outputBytes   int64

	lastChunk      time.Time
	silentSince    time.Time
	firstChunkHead string
	lastChunkHead  string
	maxChunkGap    time.Duration
	maxGapChunk    int64
	droppedEvents  int64

	usageCompletionTokens int64
	usagePromptTokens     int64
	logprobTokens         int64
	tokensBurned          bool
	logprobsDecoded       bool
	unreadablePayloads    int
	hostTerminated        bool
	finishReason          string
	contentSource         string
	capability            CapabilitySignal
	errorSource           string
	errorCode             string
	errorType             string
	errorMessage          string
	errorPayload          string
	capabilityRefused     bool

	confirmed       bool
	confirmedAt     int64
	chatFrames      host.ChatFrameCheck
	output          outputWindow
	clientHold      time.Duration
	stateDivergent  bool
	localFault      bool
	hostAbsent      bool
	gatewayPressure bool
	terminal        Terminal
	lifecycle       Lifecycle

	upstreamStatus int
	upstreamBody   string

	servedChoiceZeroContent bool
	servedUnmeasured        bool
	servedTokensBurned      bool
	servedError             bool
	provesExecutorError     bool
}

type prefixHolder interface{ releasePrefix() }

type servedStreamBinder interface {
	BindServedStream(ServedStreamFacts, user.UsageChallengeDecision)
}

type attemptStreamBinder interface {
	BindAttemptStream(uint64, user.ServedStreamFacts, user.UsageChallengeDecision)
}

func runAttempt(ctx context.Context, spec AttemptSpec) {
	defer spec.Classifier.Release()
	releaseSlot := sync.OnceFunc(spec.ReleaseSlot)
	defer releaseSlot()

	nonce := spec.Nonce.Nonce()
	catchUpErr := spec.Dispatch.CatchUp(ctx, spec.Nonce, func() {
		spec.emit(AttemptEvent{Kind: AttemptCatchUpFaulted, Nonce: nonce, At: spec.Now()})
	})
	state := &attemptState{sendTime: spec.Now()}
	if sink, ok := spec.Sink.(*attemptSink); ok {
		sink.bindClientHold(spec.Now, func(held time.Duration) { state.clientHold += held })
	}
	startedInInference := spec.PoCGenerating != nil && !spec.PoCGenerating()
	spec.emit(AttemptEvent{Kind: AttemptDispatched, Nonce: nonce, At: state.sendTime})

	var response Response
	err := catchUpErr
	if catchUpErr == nil {
		writer := &attemptWriter{spec: spec, state: state, nonce: nonce}
		response, err = spec.Dispatch.Send(ctx, spec.Nonce, writer, func() {
			if !state.receiptTime.IsZero() {
				return
			}
			state.receiptTime = spec.Now()
			spec.emit(AttemptEvent{Kind: AttemptReceipt, Nonce: nonce, At: state.receiptTime})
		})
	}

	if holder, holds := spec.Sink.(prefixHolder); holds {
		holder.releasePrefix()
	}
	state.completed = spec.Now()
	if response != nil {
		state.confirmed, state.confirmedAt = response.Confirmed(), response.ConfirmedAt()
		state.chatFrames = response.ChatFrames()
	}
	state.classify(ctx, spec, err)
	if err != nil && (response != nil || !state.receiptTime.IsZero()) {
		if reply, ok := response.(interface{ ReceivedStreamTail() []byte }); ok {
			if tail := reply.ReceivedStreamTail(); len(tail) > 0 && !state.hostTerminated {
				state.recordServed(spec.Classifier.Classify(tail))
			}
		}
		state.recordServed(spec.Classifier.Flush())
		state.servedUnmeasured = state.servedUnmeasured || errors.Is(err, transport.ErrSSEEventTooLarge) ||
			errors.Is(err, transport.ErrSSEStreamTooLarge) || errors.Is(err, transport.ErrResponseBodyTooLarge)
	}

	releaseSlot()
	outcome := state.outcome(spec)
	if !state.bindServedStream(spec, response, *outcome, startedInInference) {
		holdFinishForClaim(response, outcome)
	}
	spec.finish(AttemptEvent{
		Kind:      AttemptDone,
		Nonce:     nonce,
		At:        state.completed,
		Outcome:   outcome,
		Lifecycle: state.lifecycle,
	})
}

func (s *attemptState) bindServedStream(spec AttemptSpec, response Response, disposition AttemptOutcome, startedInInference bool) (deferred bool) {
	var bind func(ServedStreamFacts, user.UsageChallengeDecision)
	if reply, ok := response.(servedStreamBinder); ok {
		bind = reply.BindServedStream
	} else if target, ok := spec.Dispatch.(attemptStreamBinder); ok && !s.receiptTime.IsZero() {
		bind = func(facts ServedStreamFacts, decision user.UsageChallengeDecision) {
			target.BindAttemptStream(spec.Nonce.Nonce(), facts.ServedStreamFacts, decision)
		}
	} else {
		return false
	}
	decision := user.UsageChallengeEligible
	switch {
	case s.receiptTime.IsZero():
		decision = user.UsageChallengeNoReceipt
	case startedInInference && spec.PoCGenerating():
		if target, ok := spec.Dispatch.(interface{ NonceFinished(uint64) bool }); ok {
			disposition.NonceFinished = target.NonceFinished(spec.Nonce.Nonce())
		}
		if phaseAborted(disposition, startedInInference, true) {
			decision = user.UsageChallengePhaseAborted
		}
	}
	text := readServedText(spec.Classifier)
	text.Unmeasured = text.Unmeasured || s.servedUnmeasured
	facts := ServedStreamFacts{Text: text, ServedStreamFacts: user.ServedStreamFacts{
		Empty:               !s.servedChoiceZeroContent && !s.servedUnmeasured,
		TokensBurned:        s.servedTokensBurned,
		ProvesExecutorError: s.provesExecutorError,
		StartedAt:           s.sendTime,
		CompletedAt:         s.completed,
	}}
	if sink, ok := spec.Sink.(*attemptSink); ok && response != nil && disposition.Terminal == TerminalLost {
		if sink.bindFoldedReply(spec.Escrow, func(body []byte) {
			defer response.ReleaseFinish()
			facts.Text = measureFoldedText(body, text)
			bind(facts, decision)
		}) {
			return true
		}
	}
	bind(facts, decision)
	return false
}

func holdFinishForClaim(response Response, outcome *AttemptOutcome) {
	if response == nil {
		return
	}
	if outcome.claimsMiss() {
		outcome.MissProof.releaseFinish = response.ReleaseFinish
		outcome.MissProof.finishTx = response.FinishTx()
		return
	}
	response.ReleaseFinish()
}

type attemptWriter struct {
	spec  AttemptSpec
	state *attemptState
	nonce uint64
}

func (w *attemptWriter) Write(chunk []byte) (int, error) {
	now := w.spec.Now()

	w.state.streamChunks++
	w.state.outputBytes += int64(len(chunk))
	w.state.recordChunkGap(now, chunk)
	w.state.hostTerminated = w.state.hostTerminated || filters.HasSSEDone(chunk)
	if w.state.firstToken.IsZero() {
		w.state.firstToken = now
	}

	facts := w.spec.Classifier.Classify(chunk)
	w.state.record(facts)
	if w.state.contentChunks == 0 {
		w.state.keepChunkHeads(chunk)
	}
	if facts.Content && w.state.firstContent.IsZero() {
		w.state.firstContent = now
		w.spec.emit(w.progress(AttemptContent, now))
	}
	// A stop that stands in for content crowns with zero content events.
	// The window still starts, so the silence after it is sampled.
	if facts.Content && w.state.output.origin.IsZero() {
		w.state.output.origin = w.state.hostClock(now)
	}
	wasUnder, wasTripped := w.state.output.underFloor, w.state.output.tripped
	w.state.noteOutputTokens(now, facts.ContentEvents)
	w.emitThroughput(now, wasUnder, wasTripped)
	if facts.Content && !w.spec.offer(w.progress(AttemptChunk, now)) {
		w.state.droppedEvents++
	}

	// Crown-claim wait is coordinator time, not client write-hold: only the sink's
	// client-forward path (winnerWriter.forward / Flush) may charge clientHold.
	written, err := w.spec.Sink.Write(chunk)
	w.state.silentSince = w.spec.Now()
	return written, err
}

// Flush is how the transport's per-line flush reaches the client; without it a winner's bytes sit in the server's buffer.
func (w *attemptWriter) Flush() {
	if flusher, ok := w.spec.Sink.(http.Flusher); ok {
		flusher.Flush()
		w.state.silentSince = w.spec.Now()
	}
}

func (w *attemptWriter) progress(kind AttemptEventKind, at time.Time) AttemptEvent {
	return AttemptEvent{Kind: kind, Nonce: w.nonce, At: at}
}

func (w *attemptWriter) emitThroughput(at time.Time, wasUnder, wasTripped bool) {
	out := &w.state.output
	switch {
	case out.tripped && !wasTripped:
		w.spec.emit(w.progress(AttemptSlowOutput, at))
	case out.underFloor && !wasUnder:
		w.spec.emit(w.progress(AttemptUnderFloor, at))
	case !out.underFloor && wasUnder && !out.tripped:
		w.spec.emit(w.progress(AttemptRateOK, at))
	}
}

// recordChunkGap keeps the longest mid-stream silence; the one before [DONE] is the end, not a quiet host.
func (s *attemptState) recordChunkGap(now time.Time, chunk []byte) {
	previous := s.silentSince
	s.lastChunk, s.silentSince = now, now
	if previous.IsZero() {
		return
	}
	gap := now.Sub(previous)
	if gap <= s.maxChunkGap || filters.HasSSEDone(chunk) {
		return
	}
	s.maxChunkGap, s.maxGapChunk = gap, s.streamChunks
}

// meanChunkGap is the average silence between chunks, which is the inverse of the delivered rate.
func (s *attemptState) meanChunkGap() time.Duration {
	if s.streamChunks < 2 || s.firstToken.IsZero() || !s.lastChunk.After(s.firstToken) {
		return 0
	}
	return s.lastChunk.Sub(s.firstToken) / time.Duration(s.streamChunks-1)
}

func (s *attemptState) record(facts chunkFacts) {
	s.recordServed(facts)
	if facts.Content || facts.Error {
		s.contentChunks++
	}

	if facts.ContentSource != "" && s.contentSource == "" {
		s.contentSource = facts.ContentSource
	}
	if facts.ErrorSource != "" && s.errorSource == "" {
		s.errorSource = facts.ErrorSource
		s.errorCode = facts.ErrorCode
		s.errorType = facts.ErrorType
		s.errorMessage = facts.ErrorMessage
		s.errorPayload = facts.ErrorPayload
		s.capabilityRefused = facts.CapabilityRefused
		s.capability = facts.Capability
	}
	if facts.UsageCompletionTokens > 0 {
		s.usageCompletionTokens = facts.UsageCompletionTokens
	}
	if facts.FinishReason != "" {
		s.finishReason = facts.FinishReason
	}
	if facts.UsagePromptTokens > 0 {
		s.usagePromptTokens = facts.UsagePromptTokens
	}
	s.logprobTokens += facts.LogprobTokens
	s.tokensBurned = s.tokensBurned || facts.TokensBurned
	s.logprobsDecoded = s.logprobsDecoded || facts.LogprobsDecoded
	s.unreadablePayloads += facts.UnreadablePayloads
}

func (s *attemptState) recordServed(facts chunkFacts) {
	s.servedChoiceZeroContent = s.servedChoiceZeroContent || facts.ChoiceZeroContent
	s.servedUnmeasured = s.servedUnmeasured || facts.Unmeasured
	s.servedTokensBurned = s.servedTokensBurned || facts.TokensBurned
	s.servedError = s.servedError || facts.ErrorSource != noErrorSource
}

func (spec AttemptSpec) emit(event AttemptEvent) bool {
	select {
	case spec.Events <- event:
		return true
	case <-spec.Reported:
		return false
	}
}

// finish hands a held Finish to the race, or releases it when no race is left to take it. See ../docs/race.md, "Error misses".
func (spec AttemptSpec) finish(event AttemptEvent) {
	delivered := spec.emit(event)
	if event.Outcome == nil {
		return
	}
	if !delivered {
		event.Outcome.MissProof.releaseHeldFinish()
		return
	}
	select {
	case <-spec.Reported:
		event.Outcome.MissProof.releaseUntakenFinish()
	default:
	}
}

// offer drops progress the coordinator is too busy to take, where emit blocks. See README, "Who owns which state".
func (spec AttemptSpec) offer(event AttemptEvent) bool {
	select {
	case spec.Events <- event:
		return true
	default:
		return false
	}
}
