package accounting

import (
	"slices"

	"devshard/types"
)

// FinishApplied reports a record whose Finish the escrow's log holds. See README.md, "Boundaries".
func FinishApplied(status types.InferenceStatus) bool {
	switch status {
	case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
		return true
	}
	return false
}

// UnfinishedNonces lists the dispatched nonces the ledger still holds open or may still revise to finished. See README.md, "Boundaries".
func (b *Book) UnfinishedNonces(escrowID string) []uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	escrow, known := b.escrows[escrowID]
	if !known {
		return nil
	}
	var unfinished []uint64
	for nonce, record := range escrow.nonces {
		if record.sent && !record.finished && revisable(record) {
			unfinished = append(unfinished, nonce)
		}
	}
	slices.Sort(unfinished)
	return unfinished
}

// MarkFinished records nonces whose Finish the escrow's log holds but which no sweep read live.
func (b *Book) MarkFinished(escrowID string, nonces []uint64) error {
	if len(nonces) == 0 {
		return nil
	}
	return b.withEscrow(escrowID, func(escrow *escrowLedger) error {
		for _, nonce := range nonces {
			escrow.markFinished(nonce)
		}
		return nil
	})
}

func (e *escrowLedger) markFinished(nonce uint64) bool {
	record, known := e.nonces[nonce]
	if !known || record.finished {
		return false
	}
	record.finished = true
	e.reclassify(nonce, record)
	return true
}
