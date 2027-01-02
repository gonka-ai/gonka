package tx

import (
	"context"

	chainbridge "devshard/cmd/devshardd/bridge"
)

// See devshard/docs/devshardd.md#dispute-transactions.
type disputeSubmitter struct {
	mgr *Manager
}

func NewDisputeSubmitter(mgr *Manager) chainbridge.Submitter {
	return &disputeSubmitter{mgr: mgr}
}

func (s *disputeSubmitter) SubmitDisputeState(escrowID uint64, stateRoot []byte, nonce uint64, sigs map[uint32][]byte) error {
	return s.mgr.SubmitDisputeState(context.Background(), escrowID, stateRoot, nonce, sigs)
}
