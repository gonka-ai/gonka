package user

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"devshard/heightsync"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

// See devshard/docs/user-catch-up-and-recovery.md, "Unrecoverable state".
var ErrLocalStateUnrecoverable = errors.New("local session state unrecoverable")

func validateDiffRange(records []types.DiffRecord, from, to uint64) error {
	expected := from
	for _, rec := range records {
		if rec.Nonce != expected {
			return fmt.Errorf("%w: missing nonce %d, next stored nonce is %d",
				ErrLocalStateUnrecoverable, expected, rec.Nonce)
		}
		expected++
	}
	if expected <= to {
		return fmt.Errorf("%w: missing trailing nonces %d..%d",
			ErrLocalStateUnrecoverable, expected, to)
	}
	return nil
}

func unrecoverableRange(scope string, from, to uint64, err error) error {
	var gap *storage.DiffGapError
	if errors.As(err, &gap) {
		return fmt.Errorf("%s %d..%d: %w: %s", scope, from, to, ErrLocalStateUnrecoverable, gap.Error())
	}
	return err
}

const snapshotInterval = 500

// See devshard/docs/user-catch-up-and-recovery.md, "Snapshots".
type sessionSnapshot struct {
	State            *types.EscrowState     `json:"state"`
	HostSyncNonce    map[int]uint64         `json:"host_sync_nonce,omitempty"`
	CommittedEntries map[uint64][]byte      `json:"committed_entries,omitempty"`
	SealedNonces     map[uint64]uint64      `json:"sealed_nonces,omitempty"`
	HeightSyncFloor  *types.FloorIndexProto `json:"height_sync_floor,omitempty"`
}

func decodeSnapshot(data []byte) (*types.EscrowState, map[int]uint64, map[uint64][]byte, map[uint64]uint64, *types.FloorIndexProto, error) {
	var blob sessionSnapshot
	if err := json.Unmarshal(data, &blob); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if blob.State == nil {
		return nil, nil, nil, nil, nil, errors.New("snapshot state missing")
	}
	return blob.State, blob.HostSyncNonce, blob.CommittedEntries, blob.SealedNonces, blob.HeightSyncFloor, nil
}

func restoredHostCursor(cursor map[int]uint64, groupSize int, snapNonce uint64) map[int]uint64 {
	out := make(map[int]uint64, groupSize)
	for h := 0; h < groupSize; h++ {
		out[h] = min(cursor[h], snapNonce)
	}
	return out
}

func minHostSyncNonce(cursor map[int]uint64, groupSize int) uint64 {
	if len(cursor) == 0 || groupSize == 0 {
		return 0
	}
	var minNonce uint64
	sawAny := false
	for h := 0; h < groupSize; h++ {
		v, ok := cursor[h]
		if !ok {
			return 0
		}
		if !sawAny || v < minNonce {
			minNonce = v
			sawAny = true
		}
	}
	return minNonce
}

// See devshard/docs/user-catch-up-and-recovery.md, "Recovery".
// See devshard/docs/user-catch-up-and-recovery.md, "Restoring a snapshot".
func RecoverSession(
	store storage.Storage,
	signer signing.Signer,
	verifier signing.Verifier,
	escrowID string,
	boundVersion string,
	group []types.SlotAssignment,
	clients []HostClient,
	smOpts ...state.SMOption,
) (*Session, *state.StateMachine, error) {
	meta, err := store.GetSessionMeta(escrowID)
	if err != nil {
		return nil, nil, fmt.Errorf("get session meta: %w", err)
	}

	if len(group) != len(meta.Group) {
		return nil, nil, fmt.Errorf("group size mismatch: caller %d, stored %d", len(group), len(meta.Group))
	}
	for i := range group {
		if group[i].SlotID != meta.Group[i].SlotID || group[i].ValidatorAddress != meta.Group[i].ValidatorAddress {
			return nil, nil, fmt.Errorf("group mismatch at slot %d", i)
		}
	}
	if meta.Version != "" && boundVersion != "" && meta.Version != boundVersion {
		return nil, nil, fmt.Errorf("session version mismatch: stored %s, requested %s", meta.Version, boundVersion)
	}
	recoveredVersion := meta.Version
	if recoveredVersion == "" {
		recoveredVersion = boundVersion
	}
	if recoveredVersion == "" {
		return nil, nil, fmt.Errorf("session version required for escrow %s", escrowID)
	}

	stateOpts := append(smOpts, state.WithVersion(recoveredVersion), state.WithStampWallClock(time.Now))

	sm, err := state.NewStateMachine(
		escrowID, meta.Config, meta.Group, meta.InitialBalance,
		meta.CreatorAddr, verifier, store,
		stateOpts...,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create state machine: %w", err)
	}

	sess, err := NewSession(sm, signer, escrowID, meta.Group, clients, verifier,
		WithStorage(store), WithHeartbeatConfig(sm.HeartbeatConfig()))
	if err != nil {
		return nil, nil, fmt.Errorf("create session: %w", err)
	}

	if meta.LatestNonce == 0 {
		return finishRecover(sess, sm, 1)
	}

	var snapshotCursor map[int]uint64
	snapshotRestored := false
	replayFrom := uint64(1)
	snapNonce, snapData, snapErr := store.LoadSnapshot(escrowID)
	if snapErr == nil && snapNonce > 0 && snapNonce <= meta.LatestNonce {
		snapState, cursor, committedEntries, sealedNonces, floorProto, decodeErr := decodeSnapshot(snapData)
		if decodeErr != nil {
			log.Printf("recover_session escrow=%s snapshot_nonce=%d unmarshal_failed=%v (replaying from 1)", escrowID, snapNonce, decodeErr)
		} else {
			floor, floorErr := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, floorProto)
			if floorErr != nil {
				log.Printf("recover_session escrow=%s snapshot_nonce=%d floor_blob_rejected=%v (rebuilding from diffs)",
					escrowID, snapNonce, floorErr)
				floor = nil
			}
			if restErr := sm.RestoreStateWithFloor(snapState, floor); restErr != nil {
				return nil, nil, fmt.Errorf("restore snapshot nonce %d: %w", snapNonce, restErr)
			}
			recreate := func() error {
				fresh, ferr := state.NewStateMachine(
					escrowID, meta.Config, meta.Group, meta.InitialBalance,
					meta.CreatorAddr, verifier, store,
					stateOpts...,
				)
				if ferr != nil {
					return fmt.Errorf("recreate state machine: %w", ferr)
				}
				freshSess, ferr := NewSession(fresh, signer, escrowID, meta.Group, clients, verifier,
					WithStorage(store), WithHeartbeatConfig(fresh.HeartbeatConfig()))
				if ferr != nil {
					return fmt.Errorf("recreate session: %w", ferr)
				}
				sm = fresh
				sess = freshSess
				return nil
			}
			if commitErr := sm.RestoreCommittedEntries(committedEntries); commitErr != nil {
				log.Printf("recover_session escrow=%s snapshot_nonce=%d committed_entries_rejected=%v (replaying from 1)",
					escrowID, snapNonce, commitErr)
				if recErr := recreate(); recErr != nil {
					return nil, nil, recErr
				}
			} else {
				sm.RestoreSealedNonces(sealedNonces)
				replayFrom = snapNonce + 1
				sess.setNonceLocked(snapNonce)
				snapshotCursor = restoredHostCursor(cursor, len(group), snapNonce)
				snapshotRestored = true
				log.Printf("recover_session escrow=%s snapshot_restored nonce=%d replay_from=%d total=%d skipped=%d host_cursors=%d",
					escrowID, snapNonce, replayFrom, meta.LatestNonce, snapNonce, len(cursor))
			}
		}
	} else if snapErr != nil && !errors.Is(snapErr, storage.ErrSnapshotNotFound) {
		log.Printf("recover_session escrow=%s snapshot_load_error=%v (replaying from 1)", escrowID, snapErr)
	}

	for h, n := range snapshotCursor {
		sess.hostSyncNonce[h] = n
	}

	if snapshotRestored {
		backfillFrom := minHostSyncNonce(sess.hostSyncNonce, len(group)) + 1
		if backfillFrom <= snapNonce {
			var backfilled int
			berr := storage.ReadDiffPages(store, escrowID, backfillFrom, snapNonce, func(page []types.DiffRecord) error {
				for _, rec := range page {
					sess.diffs = append(sess.diffs, rec.Diff)
					for slotID, sig := range rec.Signatures {
						sess.recordSignatureLocked(rec.Nonce, slotID, sig)
					}
				}
				sess.dropDiffPrefixLocked()
				backfilled += len(page)
				return nil
			})
			if berr != nil {
				if uerr := unrecoverableRange("backfill diffs", backfillFrom, snapNonce, berr); uerr != berr {
					return nil, nil, uerr
				}
				return nil, nil, fmt.Errorf("get backfill diffs %d..%d: %w", backfillFrom, snapNonce, berr)
			}
			log.Printf("recover_session escrow=%s diff_backfill from=%d to=%d count=%d",
				escrowID, backfillFrom, snapNonce, backfilled)
		}
	}

	if replayFrom > meta.LatestNonce {
		if err := restoreSignaturesFromStore(sess, store, escrowID, meta.LatestNonce); err != nil {
			return nil, nil, err
		}
		return finishRecover(sess, sm, replayFrom)
	}

	log.Printf("recover_session escrow=%s replaying diffs %d..%d", escrowID, replayFrom, meta.LatestNonce)

	var replayed int
	err = storage.ReadDiffPages(store, escrowID, replayFrom, meta.LatestNonce, func(page []types.DiffRecord) error {
		for _, rec := range page {
			sm.InjectWarmKeys(rec.WarmKeyDelta)
			root, applyErr := sm.ApplyLocalPersistedRecord(rec)
			if applyErr != nil {
				if errors.Is(applyErr, types.ErrInvalidNonce) {
					return fmt.Errorf("%w: replay nonce %d: %w",
						ErrLocalStateUnrecoverable, rec.Nonce, applyErr)
				}
				return fmt.Errorf("replay nonce %d: %w", rec.Nonce, applyErr)
			}
			if len(rec.StateHash) > 0 && len(root) > 0 {
				if !bytes.Equal(root, rec.StateHash) {
					return fmt.Errorf("%w: state root mismatch at nonce %d",
						ErrLocalStateUnrecoverable, rec.Nonce)
				}
			}

			sess.diffs = append(sess.diffs, rec.Diff)
			sess.setNonceLocked(rec.Nonce)

			for slotID, sig := range rec.Signatures {
				sess.recordSignatureLocked(rec.Nonce, slotID, sig)
			}
		}
		sess.dropDiffPrefixLocked()
		replayed += len(page)
		return nil
	})
	if err != nil {
		if uerr := unrecoverableRange("replay diffs", replayFrom, meta.LatestNonce, err); uerr != err {
			return nil, nil, uerr
		}
		return nil, nil, err
	}

	if replayFrom == 1 || uint64(replayed) >= snapshotInterval {
		saveSnapshot(store, sm, escrowID, meta.LatestNonce, sess.hostSyncNonce)
	}

	return finishRecover(sess, sm, replayFrom)
}

func restoreSignaturesFromStore(sess *Session, store storage.Storage, escrowID string, nonce uint64) error {
	if store == nil || nonce == 0 {
		return nil
	}
	sigs, err := store.GetSignatures(escrowID, nonce)
	if err != nil {
		return fmt.Errorf("get signatures at nonce %d: %w", nonce, err)
	}
	if len(sigs) == 0 {
		return nil
	}
	for slotID, sig := range sigs {
		sess.recordSignatureLocked(nonce, slotID, sig)
	}
	log.Printf("recover_session escrow=%s signatures_restored nonce=%d slots=%d", escrowID, nonce, len(sigs))
	return nil
}

func finishRecover(sess *Session, sm *state.StateMachine, replayFrom uint64) (*Session, *state.StateMachine, error) {
	if err := sm.RebuildSealedInferenceIndex(); err != nil {
		return nil, nil, fmt.Errorf("rebuild sealed inference index: %w", err)
	}
	sm.WarmUnfinishedHeaders()
	restoreHeartbeatProducer(sess, sm)
	sess.dropDiffPrefixLocked()
	if sess.store == nil {
		return sess, sm, nil
	}
	meta, err := sess.store.GetSessionMeta(sess.escrowID)
	if err != nil {
		return nil, nil, fmt.Errorf("get session meta for validation obs rebuild: %w", err)
	}
	rebuildObs := func() error {
		return storage.RunValidationObsRebuild(sess.store, sess.escrowID, func() error {
			return storage.RebuildValidationObsFromJournal(
				sess.store,
				sess.escrowID,
				1,
				meta.LatestNonce,
				storage.SealedInferenceIDsSorted(sm.ExportSealedNonces()),
				func(page []types.DiffRecord) error {
					noteAppliedTxKeys(sess, page)
					return nil
				},
			)
		})
	}
	if replayFrom == 1 {
		if err := rebuildObs(); err != nil {
			return nil, nil, fmt.Errorf("rebuild validation obs: %w", err)
		}
		return sess, sm, nil
	}
	pending, err := sess.store.ValidationObsRebuildPending(sess.escrowID)
	if err != nil {
		log.Printf("recover_session escrow=%s obs_rebuild_pending_read_failed=%v", sess.escrowID, err)
	} else if pending {
		log.Printf("recover_session escrow=%s obs_rebuild_retry from=1 to=%d", sess.escrowID, meta.LatestNonce)
		retryErr := rebuildObs()
		if retryErr == nil {
			return sess, sm, nil
		}
		log.Printf("recover_session escrow=%s obs_rebuild_retry_failed=%v", sess.escrowID, retryErr)
	}
	if err := restoreAppliedTxKeys(sess, meta.LatestNonce); err != nil {
		return nil, nil, err
	}
	return sess, sm, nil
}

func restoreAppliedTxKeys(sess *Session, latest uint64) error {
	err := storage.ReadDiffPages(sess.store, sess.escrowID, 1, latest, func(page []types.DiffRecord) error {
		noteAppliedTxKeys(sess, page)
		return nil
	})
	var gap *storage.DiffGapError
	if errors.As(err, &gap) {
		log.Printf("recover_session escrow=%s applied_tx_keys_partial: %v", sess.escrowID, gap)
		return nil
	}
	if err != nil {
		return fmt.Errorf("restore applied tx keys 1..%d: %w", latest, err)
	}
	return nil
}

func noteAppliedTxKeys(sess *Session, page []types.DiffRecord) {
	if sess == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, rec := range page {
		noteAppliedTxsLocked(sess, rec.Txs)
	}
}

func noteAppliedTxsLocked(sess *Session, txs []*types.DevshardTx) {
	for _, tx := range txs {
		if key := devshardTxKey(tx); key != "" {
			sess.appliedTxKeys[key] = struct{}{}
		}
	}
	if len(sess.appliedTxKeys) > maxAppliedTxKeys {
		clear(sess.appliedTxKeys)
	}
}

// See devshard/docs/user-catch-up-and-recovery.md, "What else is rebuilt".
func restoreHeartbeatProducer(sess *Session, sm *state.StateMachine) {
	if sess == nil || sm == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	defer sess.publishFloorGateLocked()
	if clone := sm.HeightSyncCloneTurnTracker(); clone != nil {
		sess.turnTracker = clone
	}
	if sess.heartbeat == nil {
		return
	}
	if rec := sess.turnTracker.Latest(); rec != nil && rec.State == heightsync.TurnOpen {
		sess.heartbeat.OpenTurn(sess.nowLocked())
		return
	}
	sess.heartbeat.SettleTurn()
}

func saveSnapshot(store storage.Storage, sm *state.StateMachine, escrowID string, nonce uint64, hostSyncNonce map[int]uint64) {
	cursor := make(map[int]uint64, len(hostSyncNonce))
	for k, v := range hostSyncNonce {
		cursor[k] = v
	}
	writeSnapshot(store, escrowID, nonce, sm.ExportState(), cursor, sm.ExportCommittedEntries(), sm.ExportSealedNonces(), sm.ExportHeightSyncFloor())
}

func writeSnapshot(store storage.Storage, escrowID string, nonce uint64, state *types.EscrowState, cursor map[int]uint64, committedEntries map[uint64][]byte, sealedNonces map[uint64]uint64, heightSyncFloor *types.FloorIndexProto) {
	_ = writeSnapshotErr(store, escrowID, nonce, state, cursor, committedEntries, sealedNonces, heightSyncFloor)
}

func writeSnapshotErr(store storage.Storage, escrowID string, nonce uint64, state *types.EscrowState, cursor map[int]uint64, committedEntries map[uint64][]byte, sealedNonces map[uint64]uint64, heightSyncFloor *types.FloorIndexProto) error {
	blob := sessionSnapshot{State: state, HostSyncNonce: cursor, CommittedEntries: committedEntries, SealedNonces: sealedNonces, HeightSyncFloor: heightSyncFloor}
	data, err := json.Marshal(blob)
	if err != nil {
		log.Printf("recover_session escrow=%s snapshot_marshal_failed=%v", escrowID, err)
		return err
	}
	if err := store.SaveSnapshot(escrowID, nonce, data); err != nil {
		log.Printf("recover_session escrow=%s snapshot_save_failed=%v", escrowID, err)
		return err
	}
	log.Printf("recover_session escrow=%s snapshot_saved nonce=%d size_bytes=%d host_cursors=%d",
		escrowID, nonce, len(data), len(cursor))
	return nil
}
