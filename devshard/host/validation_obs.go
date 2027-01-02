package host

import (
	"devshard/logging"
	"devshard/storage"
	"devshard/types"
)

const validationObsInFlightCap = 64

func writeValidationObsBatch(store storage.Storage, escrowID string, entries []storage.ValidationObsEntry) {
	if store == nil || len(entries) == 0 {
		return
	}
	if err := store.RecordValidationsAppliedOnce(escrowID, entries); err != nil {
		logging.Debug("record validation obs batch failed",
			"subsystem", "host",
			"escrow_id", escrowID,
			"entries", len(entries),
			"error", err,
		)
	}
}

func (h *Host) recordValidationObsFromAppliedDiff(txs []*types.DevshardTx) {
	if h.store == nil {
		return
	}
	entries := storage.ValidationObsEntriesFromTxs(txs)
	if len(entries) == 0 {
		return
	}
	store := h.store
	escrowID := h.escrowID

	if h.validationObsInFlight.Add(1) > validationObsInFlightCap {
		h.validationObsInFlight.Add(-1)
		logging.Warn("validation obs async cap reached; dropping batch (best-effort, recovery rebuilds from diffs)",
			"subsystem", "host",
			"escrow_id", escrowID,
			"in_flight_cap", validationObsInFlightCap,
			"entries", len(entries),
		)
		return
	}

	go func() {
		defer h.validationObsInFlight.Add(-1)
		writeValidationObsBatch(store, escrowID, entries)
	}()
}
