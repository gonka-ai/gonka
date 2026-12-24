package journal

import (
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/store"
)

// OnDemandValidationFinished writes how an on-demand validation ended. See ../docs/operations.md, "On-demand validation".
func (j *Journal) OnDemandValidationFinished(validation store.OnDemandValidation) {
	j.emitLine(KindOnDemandValidation, func(lines logSink) {
		lines.Info("on-demand validation finished", logkey.Escrow, validation.EscrowID, logkey.Nonce, validation.Nonce,
			logkey.Executor, validation.Executor, logkey.Result, validation.State, logkey.Reason, validation.Reason,
			logkey.ValidatedBy, validation.Host, logkey.VotesValid, validation.VotesValid, logkey.VotesInvalid, validation.VotesInvalid)
	})
}
