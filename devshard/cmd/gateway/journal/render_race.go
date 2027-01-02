package journal

import (
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/internal/logkey"
)

// attemptFinishFields is the widest a finish line gets: the fixed head, every delivery field, and every mark.
const attemptFinishFields = 72

// maxLoggedChatFrameTokenCounts caps chat_frame_token_counts in structured logs
// via a head/tail sample (first 32 + last 32 entries) while chat_frames_signed
// retains the total.
const maxLoggedChatFrameTokenCounts = 64

func boundedTokenCounts(counts []uint64) []uint64 {
	if len(counts) <= maxLoggedChatFrameTokenCounts {
		return counts
	}
	half := maxLoggedChatFrameTokenCounts / 2
	sample := make([]uint64, 0, maxLoggedChatFrameTokenCounts)
	sample = append(sample, counts[:half]...)
	sample = append(sample, counts[len(counts)-half:]...)
	return sample
}

func renderRaceStep(lines logSink, step *engine.RaceStep) {
	switch step.Kind {
	case engine.RaceStepNonceCommitted:
		lines.Info("nonce committed",
			logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Nonce, step.Nonce,
			logkey.Host, logkey.ShortHost(step.Participant), logkey.Slot, step.Slot, logkey.Role, string(step.Role), logkey.Reason, step.Reason,
			logkey.InputBytes, step.InputBytes, logkey.MaxTokens, step.MaxTokens)
	case engine.RaceStepEscalationUnfilled:
		lines.Info("escalation unfilled",
			logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Reason, step.Reason,
			logkey.Attempts, step.Attempts, logkey.Contenders, step.Contenders, logkey.Error, step.Err)
	case engine.RaceStepAttemptCrowned:
		lines.Info("attempt crowned",
			logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Nonce, step.Nonce,
			logkey.Host, logkey.ShortHost(step.Participant), logkey.Reason, step.Reason)
	case engine.RaceStepAttemptFinished:
		renderAttemptFinished(lines, step)
	case engine.RaceStepNonceStranded:
		lines.Warn("nonce stranded",
			logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID,
			logkey.Nonce, step.Nonce, logkey.Host, logkey.ShortHost(step.Participant), logkey.Role, string(step.Role))
	case engine.RaceStepHostBlocked:
		lines.Warn("host blocked for state divergence",
			logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID,
			logkey.Nonce, step.Nonce, logkey.Host, logkey.ShortHost(step.Participant))
	case engine.RaceStepHostRewound:
		lines.Warn("host rewound for state divergence",
			logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID,
			logkey.Nonce, step.Nonce, logkey.Host, logkey.ShortHost(step.Participant),
			logkey.Rewound, step.Rewound)
	case engine.RaceStepFinishLanded:
		lines.Info("served attempt finish landed",
			logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID,
			logkey.Nonce, step.Nonce, logkey.Host, logkey.ShortHost(step.Participant),
			logkey.FinishLagMS, step.FinishLag.Milliseconds())
	default:
		lines.Error("race step the journal has no line for", logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Kind, int(step.Kind))
	}
}

func renderAttemptFinished(lines logSink, step *engine.RaceStep) {
	if !step.HasOutcome {
		fields := []any{logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Nonce, step.Nonce,
			logkey.Host, logkey.ShortHost(step.Participant), logkey.NonceFinished, step.NonceFinished}
		if step.Reason != "" {
			fields = append(fields, logkey.Reason, step.Reason)
		}
		lines.Info("attempt finished with no outcome", fields...)
		return
	}
	fields := appendAttemptMarks(appendAttemptDeliveryFields(attemptFinishHead(step), &step.Outcome), step)
	lines.Info("attempt finished", fields...)
	warnChatFrameCheck(lines, step)
	warnUnreadablePayloads(lines, step)
}

// warnUnreadablePayloads names a host whose signed stream carried data the race could not read.
// One line per attempt, so a stall against a higher signed count has a visible reason.
func warnUnreadablePayloads(lines logSink, step *engine.RaceStep) {
	count := step.Outcome.UnreadablePayloads
	if count == 0 {
		return
	}
	lines.Warn("host sent data the race cannot read",
		logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Nonce, step.Nonce,
		logkey.Host, logkey.ShortHost(step.Participant),
		logkey.UnreadablePayloads, count)
}

func appendAttemptMarks(fields []any, step *engine.RaceStep) []any {
	if step.PhaseAborted {
		fields = append(fields, logkey.PhaseAborted, true)
	}
	if step.Outcome.ReceiptDeadlineMissed {
		fields = append(fields, logkey.MissedReceiptDeadline, true)
	}
	if step.Outcome.FirstTokenDeadlineMissed {
		fields = append(fields, logkey.MissedFirstTokenDeadline, true)
	}
	if !step.Outcome.WrittenOffAt.IsZero() {
		fields = append(fields, logkey.WrittenOff, true)
	}
	return fields
}

func warnChatFrameCheck(lines logSink, step *engine.RaceStep) {
	check := step.Outcome.ChatFrames
	signed := check.Signed > 0 || check.Invalid != ""
	warnSignature := signed && (check.Invalid != "" || check.TokenCountMismatch)
	if !warnSignature && !check.DoneWithoutFinish {
		return
	}
	head := []any{
		logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Nonce, step.Nonce,
		logkey.Host, logkey.ShortHost(step.Participant),
	}
	if signed && check.Invalid != "" {
		fields := append(append([]any{}, head...),
			logkey.ChatFrames, check.Frames,
			logkey.ChatFramesSigned, check.Signed,
			logkey.ChatFrameTokenCounts, boundedTokenCounts(check.TokenCounts),
			logkey.Error, check.Invalid)
		lines.Warn("chat_frame_signature_invalid", fields...)
	}
	if signed && check.TokenCountMismatch {
		fields := append(append([]any{}, head...),
			logkey.ChatFrameTokenCount, check.TokenCount,
			logkey.ChatFrameContentTokens, check.ContentTokens)
		if check.TokenCountEvent > 0 {
			fields = append(fields,
				logkey.ChatFrameTokenCountEvent, check.TokenCountEvent,
				logkey.ChatFrameTokenCountEventClaimed, check.TokenCountEventClaimed,
				logkey.ChatFrameTokenCountEventActual, check.TokenCountEventActual)
		}
		lines.Warn("chat_frame_token_count", fields...)
	}
	if check.DoneWithoutFinish {
		lines.Warn("done_without_finish", head...)
	}
}

// attemptFinishHead is what every finished attempt reports, in a line reserved for the widest one it can grow into.
func attemptFinishHead(step *engine.RaceStep) []any {
	return append(make([]any, 0, attemptFinishFields),
		logkey.Request, step.RequestID, logkey.Escrow, step.EscrowID, logkey.Nonce, step.Nonce,
		logkey.Host, logkey.ShortHost(step.Participant),
		logkey.Terminal, step.Terminal.String(),
		logkey.NonceFinished, step.NonceFinished, logkey.StateDivergent, step.Outcome.StateDivergent,
		logkey.LocalFault, step.Outcome.LocalFault, logkey.GatewayPressure, step.Outcome.GatewayPressure)
}

// appendEmptyAnswerFields says what an answer the gateway read as empty actually carried. See race.md, "Reading an empty answer back".
func appendEmptyAnswerFields(fields []any, outcome *engine.AttemptOutcome) []any {
	if outcome.LastChunkHead == "" {
		return fields
	}
	fields = append(fields, logkey.LastChunkHead, outcome.LastChunkHead)
	if outcome.FirstChunkHead != "" {
		fields = append(fields, logkey.FirstChunkHead, outcome.FirstChunkHead)
	}
	if reason := engine.LoggedFinishReason(outcome.FinishReason); reason != "" {
		fields = append(fields, logkey.FinishReason, reason)
	}
	if outcome.LogprobTokens > 0 {
		fields = append(fields, logkey.LogprobTokens, outcome.LogprobTokens)
	}
	return fields
}

// appendAttemptDeliveryFields measures every duration from the dispatch, for a winner and a loser alike.
func appendAttemptDeliveryFields(fields []any, outcome *engine.AttemptOutcome) []any {
	fields = append(fields,
		logkey.ContentChunks, outcome.ContentChunks,
		logkey.StreamChunks, outcome.StreamChunks,
		logkey.OutputBytes, outcome.OutputBytes,
		logkey.UsageTokens, outcome.UsageCompletionTokens)
	if outcome.UsagePromptTokens > 0 {
		fields = append(fields, logkey.UsagePromptTokens, outcome.UsagePromptTokens)
	}
	if outcome.MaxChunkGap > 0 {
		fields = append(fields,
			logkey.MaxGapMS, outcome.MaxChunkGap.Milliseconds(),
			logkey.MaxGapAtChunk, outcome.MaxChunkGapAt,
			logkey.MeanGapMS, outcome.MeanChunkGap.Milliseconds())
	}
	if outcome.Stall != engine.StallNone {
		fields = append(fields, logkey.StallCause, string(outcome.Stall))
	}
	if outcome.LongestSilence > 0 {
		fields = append(fields, logkey.LongestSilenceMS, outcome.LongestSilence.Milliseconds())
	}
	fields = append(fields, logkey.ChatFrames, outcome.ChatFrames.Frames, logkey.ChatFramesSigned, outcome.ChatFrames.Signed)
	if len(outcome.ChatFrames.TokenCounts) > 0 {
		fields = append(fields, logkey.ChatFrameTokenCounts, boundedTokenCounts(outcome.ChatFrames.TokenCounts))
	}
	fields = appendEmptyAnswerFields(fields, outcome)
	if outcome.UpstreamStatus != 0 {
		fields = append(fields, logkey.UpstreamStatus, outcome.UpstreamStatus)
		if outcome.UpstreamBody != "" {
			fields = append(fields, logkey.UpstreamBody, outcome.UpstreamBody)
		}
	}
	spans := [...]struct {
		name  string
		until time.Time
	}{
		{logkey.ReceiptMS, outcome.ReceiptTime},
		{logkey.FirstTokenMS, outcome.FirstToken},
		{logkey.FirstContentMS, outcome.FirstContent},
		{logkey.AttemptMS, outcome.Completed},
	}
	for _, span := range spans {
		if outcome.SendTime.IsZero() || span.until.IsZero() {
			continue
		}
		fields = append(fields, span.name, span.until.Sub(outcome.SendTime).Milliseconds())
	}
	return fields
}
