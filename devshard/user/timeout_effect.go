package user

import (
	"fmt"

	"devshard/types"
)

// See devshard/docs/user-timeouts.md, "Outcomes a caller must distinguish".
func (s *Session) timeoutTookEffect(diff types.Diff, nonce uint64) bool {
	if HasMsgTimeout(diff.Txs, nonce) {
		return true
	}
	record, found := s.sm.GetInference(nonce)
	return found && record.Status == types.StatusTimedOut
}

func timeoutSettledError(nonce uint64, reason types.TimeoutReason, applied bool) error {
	if applied {
		return fmt.Errorf("inference %d timed out: %s", nonce, reason)
	}
	return fmt.Errorf("inference %d timed out: %s: %w", nonce, reason, ErrTimeoutNotApplied)
}
