package journal

import "devshard/cmd/gateway/internal/logkey"

type UsageChallengeOpeningEvidence struct {
	OutputTokens uint64
	StreamHashes int
}

// UsageChallengeOpening queues the trigger or disposition of a dispute opening.
func (j *Journal) UsageChallengeOpening(escrowID string, nonce, diffNonce uint64, reason, stage, outcome string, evidence *UsageChallengeOpeningEvidence) {
	j.emitLine(KindEscrowTransition, func(lines logSink) {
		fields := []any{logkey.Escrow, escrowID, logkey.Nonce, nonce, logkey.Reason, reason, logkey.Action, stage}
		if diffNonce != 0 {
			fields = append(fields, logkey.DiffNonce, diffNonce)
		}
		if outcome != "" {
			fields = append(fields, logkey.Outcome, outcome)
		}
		if evidence != nil {
			fields = append(fields, logkey.OutputTokens, evidence.OutputTokens, logkey.StreamHashes, evidence.StreamHashes)
		}
		lines.Info("usage challenge opening", fields...)
	})
}

// UsageChallengePoll records signed poll results and terminal dispositions.
func (j *Journal) UsageChallengePoll(escrowID string, nonce, diffNonce uint64, reason, stage, outcome, voteReason, detail, verifier string) {
	j.emitLine(KindEscrowTransition, func(lines logSink) {
		fields := []any{logkey.Escrow, escrowID, logkey.Nonce, nonce, logkey.Reason, reason, logkey.Action, stage}
		if diffNonce != 0 {
			fields = append(fields, logkey.DiffNonce, diffNonce)
		}
		if outcome != "" {
			fields = append(fields, logkey.Outcome, outcome)
		}
		if voteReason != "" {
			fields = append(fields, logkey.VoteReason, voteReason)
		}
		if detail != "" {
			fields = append(fields, logkey.Detail, detail)
		}
		if verifier != "" {
			fields = append(fields, logkey.Host, verifier)
		}
		lines.Info("usage challenge poll", fields...)
	})
}
