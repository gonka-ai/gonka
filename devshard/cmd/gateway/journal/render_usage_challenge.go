package journal

import (
	"devshard/cmd/gateway/internal/logkey"
	"devshard/user"
)

const (
	noChallengeDiff  = 0
	noTokenClaim     = 0
	noChallengeField = ""
)

// UsageChallengeLine carries an observation and the journal labels for its protocol values.
type UsageChallengeLine struct {
	Event      user.UsageChallengeEvent
	Reason     UsageTriggerLabel
	Outcome    UsageOutcomeLabel
	VoteReason UsageVoteReasonLabel
}

// UsageChallengeOpening queues the trigger or disposition of a dispute opening.
func (j *Journal) UsageChallengeOpening(line UsageChallengeLine) {
	j.emitLine(KindEscrowTransition, func(lines logSink) {
		event := line.Event
		fields := []any{logkey.Escrow, event.EscrowID, logkey.Nonce, event.Nonce, logkey.Reason, string(line.Reason), logkey.Action, string(event.Stage)}
		if event.DiffNonce != noChallengeDiff {
			fields = append(fields, logkey.DiffNonce, event.DiffNonce)
		}
		if event.Detail != noChallengeField {
			fields = append(fields, logkey.Outcome, string(event.Detail))
		}
		if event.Stage == user.UsageChallengeTriggered && event.HasEvidence {
			fields = append(fields, logkey.OutputTokens, event.DeclaredOutputTokens, logkey.StreamHashes, event.StreamHashes)
			if event.ClaimedTokens != noTokenClaim {
				fields = append(fields, logkey.ClaimedTokens, event.ClaimedTokens, logkey.TokenBound, event.TokenBound)
			}
		}
		lines.Info("usage challenge opening", fields...)
	})
}

// UsageChallengePoll records signed poll results and terminal dispositions.
func (j *Journal) UsageChallengePoll(line UsageChallengeLine) {
	j.emitLine(KindEscrowTransition, func(lines logSink) {
		event := line.Event
		fields := []any{logkey.Escrow, event.EscrowID, logkey.Nonce, event.Nonce, logkey.Reason, string(line.Reason), logkey.Action, string(event.Stage)}
		if event.DiffNonce != noChallengeDiff {
			fields = append(fields, logkey.DiffNonce, event.DiffNonce)
		}
		outcome, detail := string(line.Outcome), string(event.Detail)
		if outcome == noChallengeField {
			outcome, detail = detail, noChallengeField
		}
		if outcome != noChallengeField {
			fields = append(fields, logkey.Outcome, outcome)
		}
		if line.VoteReason != noChallengeField {
			fields = append(fields, logkey.VoteReason, string(line.VoteReason))
		}
		if detail != noChallengeField {
			fields = append(fields, logkey.Detail, detail)
		}
		if event.Verifier != noChallengeField {
			fields = append(fields, logkey.Host, event.Verifier)
		}
		lines.Info("usage challenge poll", fields...)
	})
}
