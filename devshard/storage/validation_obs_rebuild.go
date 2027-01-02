package storage

import (
	"errors"
	"fmt"
	"sort"

	"devshard/types"
)

var ErrValidationObsRebuildBusy = errors.New("validation obs rebuild already running")

// See README.md, "Validation observability".
func RunValidationObsRebuild(store Storage, escrowID string, rebuild func() error) error {
	if store == nil {
		return fmt.Errorf("validation obs rebuild: nil store")
	}
	unlock, acquired, err := store.LockValidationObsRebuild(escrowID)
	if err != nil {
		return fmt.Errorf("validation obs rebuild: lock: %w", err)
	}
	if !acquired {
		return ErrValidationObsRebuildBusy
	}
	defer unlock()
	if err := store.SetValidationObsRebuildPending(escrowID, true); err != nil {
		return fmt.Errorf("validation obs rebuild: mark pending: %w", err)
	}
	if err := rebuild(); err != nil {
		return err
	}
	if err := store.SetValidationObsRebuildPending(escrowID, false); err != nil {
		return fmt.Errorf("validation obs rebuild: mark complete: %w", err)
	}
	return nil
}

func ValidationObsEntriesFromTxs(txs []*types.DevshardTx) []ValidationObsEntry {
	entries := make([]ValidationObsEntry, 0, len(txs))
	seen := make(map[ValidationObsEntry]struct{}, len(txs))
	add := func(e ValidationObsEntry) {
		if _, ok := seen[e]; ok {
			return
		}
		seen[e] = struct{}{}
		entries = append(entries, e)
	}
	for _, tx := range txs {
		switch {
		case tx.GetValidation() != nil:
			v := tx.GetValidation()
			add(ValidationObsEntry{InferenceID: v.InferenceId, SlotID: v.ValidatorSlot})
		case tx.GetValidationVote() != nil:
			v := tx.GetValidationVote()
			add(ValidationObsEntry{InferenceID: v.InferenceId, SlotID: v.VoterSlot})
		}
	}
	return entries
}

const validationObsRebuildChunk = 500

func RebuildValidationObsFromDiffs(store Storage, escrowID string, records []types.DiffRecord, sealedInferenceIDs []uint64) error {
	return rebuildValidationObs(store, escrowID, sealedInferenceIDs, func(record func([]types.DiffRecord) error) error {
		return record(records)
	})
}

func RebuildValidationObsFromJournal(store Storage, escrowID string, from, to uint64, sealedInferenceIDs []uint64, onPage func([]types.DiffRecord) error) error {
	return rebuildValidationObs(store, escrowID, sealedInferenceIDs, func(record func([]types.DiffRecord) error) error {
		if from > to {
			return nil
		}
		return ReadDiffPages(store, escrowID, from, to, func(page []types.DiffRecord) error {
			if onPage != nil {
				if err := onPage(page); err != nil {
					return err
				}
			}
			return record(page)
		})
	})
}

func rebuildValidationObs(store Storage, escrowID string, sealedInferenceIDs []uint64, walk func(func([]types.DiffRecord) error) error) error {
	if store == nil {
		return fmt.Errorf("validation obs rebuild: nil store")
	}
	if err := store.ClearValidationObs(escrowID); err != nil {
		return fmt.Errorf("validation obs rebuild: clear: %w", err)
	}
	pending := make([]ValidationObsEntry, 0, validationObsRebuildChunk)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		if err := store.RecordValidationsAppliedOnce(escrowID, pending); err != nil {
			return fmt.Errorf("validation obs rebuild: record: %w", err)
		}
		pending = pending[:0]
		return nil
	}
	if err := walk(func(records []types.DiffRecord) error {
		for _, rec := range records {
			entries := ValidationObsEntriesFromTxs(rec.Txs)
			if len(entries) == 0 {
				continue
			}
			pending = append(pending, entries...)
			if len(pending) >= validationObsRebuildChunk {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}

	ids := append([]uint64(nil), sealedInferenceIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if err := store.DrainInferenceValidationObsBatch(escrowID, ids); err != nil {
		return fmt.Errorf("validation obs rebuild: drain: %w", err)
	}
	return nil
}

func SealedInferenceIDsSorted(sealedNonces map[uint64]uint64) []uint64 {
	if len(sealedNonces) == 0 {
		return nil
	}
	out := make([]uint64, 0, len(sealedNonces))
	for id := range sealedNonces {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
