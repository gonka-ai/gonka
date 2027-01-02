package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"devshard/types"
)

// See docs/storage.md, "One backend per escrow".
type HybridStorage struct {
	sqlite   Storage
	pg       Storage
	preferPG bool
	storeDir string

	degradedOwnerOnly bool
	newSessionErr     error

	reconnectStop chan struct{}
	reconnectDone chan struct{}
	fatalErrors   chan error
	fatalStop     chan struct{}
	fatalOnce     sync.Once
	fatalStopOnce sync.Once

	onPromoted []func()
	promoted   bool

	mu sync.RWMutex

	markerMu   sync.Mutex
	pgBoundSet bool
}

type escrowOwner interface {
	HasEscrow(escrowID string) bool
}

type sessionPresence interface {
	HasAnySessions() bool
}

type livePresence interface {
	HasAnySessionsLive() (bool, error)
}

type escrowIDLister interface {
	EscrowIDs() []string
}

type PostgresPromotionWatcher interface {
	OnPostgresPromoted(func())
}

type readinessReporter interface {
	Ready() bool
}

func NewHybridStorage(backend Storage) *HybridStorage {
	h := &HybridStorage{
		sqlite:            backend,
		degradedOwnerOnly: false,
		fatalErrors:       make(chan error, 1),
		fatalStop:         make(chan struct{}),
	}
	h.forwardFatalErrors(backend)
	return h
}

func newHybridRouter(sqlite, pg Storage, preferPG bool, storeDir string) *HybridStorage {
	h := &HybridStorage{
		sqlite:      sqlite,
		pg:          pg,
		preferPG:    preferPG,
		storeDir:    storeDir,
		fatalErrors: make(chan error, 1),
		fatalStop:   make(chan struct{}),
	}
	h.forwardFatalErrors(pg)
	return h
}

func newDegradedSQLiteRouter(sqlite Storage, storeDir string, newSessionErr error) *HybridStorage {
	return &HybridStorage{
		sqlite:            sqlite,
		storeDir:          storeDir,
		degradedOwnerOnly: true,
		newSessionErr:     newSessionErr,
		fatalErrors:       make(chan error, 1),
		fatalStop:         make(chan struct{}),
	}
}

func (h *HybridStorage) backends() []Storage {
	h.mu.RLock()
	sqlite := h.sqlite
	pg := h.pg
	h.mu.RUnlock()

	bs := make([]Storage, 0, 2)
	if sqlite != nil {
		bs = append(bs, sqlite)
	}
	if pg != nil {
		bs = append(bs, pg)
	}
	return bs
}

func (h *HybridStorage) backendFor(escrowID string) (Storage, error) {
	h.mu.RLock()
	sqlite := h.sqlite
	pg := h.pg
	degradedOwnerOnly := h.degradedOwnerOnly
	h.mu.RUnlock()

	if pg == nil {
		if degradedOwnerOnly {
			if owns(sqlite, escrowID) {
				return sqlite, nil
			}
			return nil, nil
		}
		return sqlite, nil
	}
	if sqlite == nil {
		return pg, nil
	}

	sqliteOwns := owns(sqlite, escrowID)
	pgOwns := owns(pg, escrowID)
	switch {
	case sqliteOwns && pgOwns:
		return nil, fmt.Errorf("%w: %s", ErrEscrowBackendConflict, escrowID)
	case sqliteOwns:
		return sqlite, nil
	case pgOwns:
		return pg, nil
	default:
		return nil, nil
	}
}

func (h *HybridStorage) postgresBackend() Storage {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pg
}

func (h *HybridStorage) Ready() bool {
	pg := h.postgresBackend()
	if pg == nil {
		return true
	}
	if r, ok := pg.(readinessReporter); ok {
		return r.Ready()
	}
	return true
}

func (h *HybridStorage) FatalErrors() <-chan error {
	return h.fatalErrors
}

func (h *HybridStorage) forwardFatalErrors(backend Storage) {
	reporter, ok := backend.(interface{ FatalErrors() <-chan error })
	if !ok {
		return
	}
	errors := reporter.FatalErrors()
	if errors == nil {
		return
	}
	go func() {
		select {
		case err := <-errors:
			if err != nil {
				h.fatalOnce.Do(func() {
					select {
					case h.fatalErrors <- err:
					case <-h.fatalStop:
					}
				})
			}
		case <-h.fatalStop:
		}
	}()
}

func (h *HybridStorage) newSessionError() error {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.newSessionErr
}

func owns(b Storage, escrowID string) bool {
	if b == nil {
		return false
	}
	o, ok := b.(escrowOwner)
	if !ok {
		return false
	}
	return o.HasEscrow(escrowID)
}

func (h *HybridStorage) routed(escrowID string) (Storage, error) {
	b, err := h.backendFor(escrowID)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, escrowID)
	}
	return b, nil
}

func (h *HybridStorage) newSessionBackend() Storage {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.preferPG && h.pg != nil {
		return h.pg
	}
	if h.sqlite != nil {
		return h.sqlite
	}
	return h.pg
}

func (h *HybridStorage) CreateSession(params CreateSessionParams) error {
	b, err := h.backendFor(params.EscrowID)
	if err != nil {
		return err
	}
	if b == nil {
		if err := h.newSessionError(); err != nil {
			return fmt.Errorf("%w: escrow %s", err, params.EscrowID)
		}
		b = h.newSessionBackend()
	}

	pg := h.postgresBackend()
	if pg != nil && b == pg && h.storeDir != "" {
		h.markerMu.Lock()
		defer h.markerMu.Unlock()
		if err := h.ensurePGBoundLocked(); err != nil {
			return err
		}
		if err := b.CreateSession(params); err != nil {
			h.maybeClearPGBoundLocked("postgres_create_failed", "escrow_id", params.EscrowID, "create_error", err)
			return err
		}
		return nil
	}

	if err := b.CreateSession(params); err != nil {
		return err
	}
	return nil
}

func (h *HybridStorage) ensurePGBoundLocked() error {
	if h.pgBoundSet {
		return nil
	}
	if err := WritePGBound(h.storeDir); err != nil {
		return fmt.Errorf("write pg-bound: %w", err)
	}
	h.pgBoundSet = true
	return nil
}

// See docs/storage.md, "The `.pg-bound` marker".
func (h *HybridStorage) maybeClearPGBoundLocked(reason string, attrs ...any) {
	pg := h.postgresBackend()
	if pg == nil || h.storeDir == "" || !h.pgBoundSet || pgHasSessions(pg) {
		return
	}
	args := []any{"dir", h.storeDir, "reason", reason}
	args = append(args, attrs...)

	lp, ok := pg.(livePresence)
	if !ok {
		slog.Warn("devshard storage: keeping .pg-bound; backend cannot live-check postgres emptiness", args...)
		return
	}
	has, err := lp.HasAnySessionsLive()
	if err != nil {
		args = append(args, "live_check_error", err)
		slog.Warn("devshard storage: keeping .pg-bound; live postgres emptiness check failed", args...)
		return
	}
	if has {
		return
	}
	if err := os.Remove(PGBoundPath(h.storeDir)); err != nil && !os.IsNotExist(err) {
		args = append(args, "cleanup_error", err)
		slog.Warn("devshard storage: failed to clear .pg-bound after postgres drained", args...)
		return
	}
	h.pgBoundSet = false
	slog.Info("devshard storage: cleared .pg-bound; postgres has no remaining sessions", args...)
}

type storageOpener func(context.Context) (Storage, error)

func (h *HybridStorage) startPostgresReconnect(ctx context.Context, opener storageOpener, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	h.mu.Lock()
	if h.reconnectStop != nil || h.pg != nil || !h.degradedOwnerOnly {
		h.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	h.reconnectStop = stop
	h.reconnectDone = done
	h.mu.Unlock()

	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-t.C:
			}

			pg, err := opener(ctx)
			if err != nil {
				slog.Warn("devshard storage: postgres reconnect failed; staying in degraded sqlite-owned-only mode",
					"dir", h.storeDir, "error", err)
				continue
			}
			if err := waitPostgresIndexReady(ctx, pg); err != nil {
				_ = pg.Close()
				slog.Warn("devshard storage: postgres reconnect index rebuild failed; staying in degraded sqlite-owned-only mode",
					"dir", h.storeDir, "error", err)
				continue
			}
			if err := h.promotePostgres(pg); err != nil {
				_ = pg.Close()
				slog.Warn("devshard storage: postgres reconnect succeeded but promotion failed; staying degraded",
					"dir", h.storeDir, "error", err)
				continue
			}
			return
		}
	}()
}

func (h *HybridStorage) promotePostgres(pg Storage) error {
	if pg == nil {
		return fmt.Errorf("postgres backend is nil")
	}
	if err := h.reconcilePGBoundFor(pg); err != nil {
		return err
	}
	h.mu.Lock()
	if h.pg != nil {
		h.mu.Unlock()
		_ = pg.Close()
		return nil
	}
	h.pg = pg
	h.preferPG = true
	h.degradedOwnerOnly = false
	h.newSessionErr = nil
	h.promoted = true
	hooks := append([]func(){}, h.onPromoted...)
	h.mu.Unlock()
	h.forwardFatalErrors(pg)
	slog.Info("devshard storage: postgres reconnected; leaving degraded sqlite-owned-only mode", "dir", h.storeDir)
	h.logConflictedEscrows("postgres promotion")
	for _, hook := range hooks {
		go hook()
	}
	return nil
}

func (h *HybridStorage) OnPostgresPromoted(fn func()) {
	if fn == nil {
		return
	}
	h.mu.Lock()
	if h.promoted {
		h.mu.Unlock()
		go fn()
		return
	}
	h.onPromoted = append(h.onPromoted, fn)
	h.mu.Unlock()
}

func (h *HybridStorage) maybeClearPGBound(reason string, attrs ...any) {
	h.markerMu.Lock()
	defer h.markerMu.Unlock()
	h.maybeClearPGBoundLocked(reason, attrs...)
}

func (h *HybridStorage) reconcilePGBoundAtBoot() error {
	h.mu.RLock()
	pg := h.pg
	h.mu.RUnlock()
	return h.reconcilePGBoundFor(pg)
}

func (h *HybridStorage) reconcilePGBoundFor(pg Storage) error {
	if pg == nil || h.storeDir == "" {
		return nil
	}
	h.markerMu.Lock()
	defer h.markerMu.Unlock()
	present, err := ReadPGBound(h.storeDir)
	if err != nil {
		return err
	}
	h.pgBoundSet = present
	if pgHasSessions(pg) {
		return h.ensurePGBoundLocked()
	}
	if present {
		if err := os.Remove(PGBoundPath(h.storeDir)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("clear stale pg-bound: %w", err)
		}
		h.pgBoundSet = false
	}
	return nil
}

func pgHasSessions(b Storage) bool {
	c, ok := b.(sessionPresence)
	if !ok {
		return true
	}
	return c.HasAnySessions()
}

func (h *HybridStorage) logConflictedEscrows(phase string) {
	escrowIDs := h.conflictedEscrowIDs()
	if len(escrowIDs) == 0 {
		return
	}
	slog.Error(
		"devshard storage: escrow exists in both sqlite and postgres; quarantining conflicted escrows",
		"dir", h.storeDir,
		"phase", phase,
		"escrow_ids", escrowIDs,
		"remediation", "inspect both backends and remove the stale fork before continuing the escrow",
	)
}

func (h *HybridStorage) conflictedEscrowIDs() []string {
	h.mu.RLock()
	sqlite := h.sqlite
	pg := h.pg
	h.mu.RUnlock()
	return intersectEscrowIDs(sqlite, pg)
}

func intersectEscrowIDs(a, b Storage) []string {
	if a == nil || b == nil {
		return nil
	}
	aIDs, ok := escrowIDs(a)
	if !ok || len(aIDs) == 0 {
		return nil
	}
	bIDs, ok := escrowIDs(b)
	if !ok || len(bIDs) == 0 {
		return nil
	}
	bSet := make(map[string]struct{}, len(bIDs))
	for _, id := range bIDs {
		bSet[id] = struct{}{}
	}
	var conflicts []string
	for _, id := range aIDs {
		if _, ok := bSet[id]; ok {
			conflicts = append(conflicts, id)
		}
	}
	sort.Strings(conflicts)
	return conflicts
}

func escrowIDs(b Storage) ([]string, bool) {
	l, ok := b.(escrowIDLister)
	if !ok {
		return nil, false
	}
	return l.EscrowIDs(), true
}

func (h *HybridStorage) MarkSettled(escrowID string) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.MarkSettled(escrowID)
}

func (h *HybridStorage) ListActiveSessions() ([]ActiveSession, error) {
	var out []ActiveSession
	seen := make(map[string]struct{})
	for _, b := range h.backends() {
		sessions, err := b.ListActiveSessions()
		if err != nil {
			return nil, err
		}
		for _, sess := range sessions {
			if _, ok := seen[sess.EscrowID]; ok {
				continue
			}
			seen[sess.EscrowID] = struct{}{}
			out = append(out, sess)
		}
	}
	return out, nil
}

func (h *HybridStorage) AppendDiff(escrowID string, rec types.DiffRecord) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.AppendDiff(escrowID, rec)
}

func (h *HybridStorage) AppendDiffBatch(ctx context.Context, escrowID string, recs []types.DiffRecord) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return appendDiffBatchVia(ctx, b, escrowID, recs)
}

func appendDiffBatchVia(ctx context.Context, store Storage, escrowID string, recs []types.DiffRecord) error {
	if w, ok := store.(DiffBatchWriter); ok {
		return w.AppendDiffBatch(ctx, escrowID, recs)
	}
	for _, rec := range recs {
		if err := store.AppendDiff(escrowID, rec); err != nil {
			return err
		}
	}
	return nil
}

func (h *HybridStorage) GetDiffs(escrowID string, fromNonce, toNonce uint64) ([]types.DiffRecord, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	return b.GetDiffs(escrowID, fromNonce, toNonce)
}

func (h *HybridStorage) GetDiffWires(escrowID string, fromNonce, toNonce uint64) ([]types.DiffWire, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	return b.GetDiffWires(escrowID, fromNonce, toNonce)
}

func (h *HybridStorage) DiffSizes(escrowID string, fromNonce, toNonce uint64, limit int) ([]DiffSize, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	return b.DiffSizes(escrowID, fromNonce, toNonce, limit)
}

func (h *HybridStorage) DiffStateHash(escrowID string, nonce uint64) ([]byte, bool, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, false, err
	}
	return b.DiffStateHash(escrowID, nonce)
}

func (h *HybridStorage) AddSignature(escrowID string, nonce uint64, slotID uint32, sig []byte) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.AddSignature(escrowID, nonce, slotID, sig)
}

func (h *HybridStorage) GetSignatures(escrowID string, nonce uint64) (map[uint32][]byte, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	return b.GetSignatures(escrowID, nonce)
}

func (h *HybridStorage) GetSessionMeta(escrowID string) (*SessionMeta, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	return b.GetSessionMeta(escrowID)
}

func (h *HybridStorage) MarkFinalized(escrowID string, nonce uint64) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.MarkFinalized(escrowID, nonce)
}

func (h *HybridStorage) LastFinalized(escrowID string) (uint64, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return 0, err
	}
	return b.LastFinalized(escrowID)
}

func (h *HybridStorage) SaveSnapshot(escrowID string, nonce uint64, data []byte) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.SaveSnapshot(escrowID, nonce, data)
}

func (h *HybridStorage) LoadSnapshot(escrowID string) (uint64, []byte, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return 0, nil, err
	}
	return b.LoadSnapshot(escrowID)
}

func (h *HybridStorage) InsertSealedInference(escrowID string, row InferenceRow) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.InsertSealedInference(escrowID, row)
}

func (h *HybridStorage) BulkInsertSealedInferences(escrowID string, rows []InferenceRow) error {
	if len(rows) == 0 {
		return nil
	}
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.BulkInsertSealedInferences(escrowID, rows)
}

func (h *HybridStorage) InsertSealedInferences(escrowID string, rows []InferenceRow) error {
	if len(rows) == 0 {
		return nil
	}
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.InsertSealedInferences(escrowID, rows)
}

func (h *HybridStorage) GetSealedInference(escrowID string, inferenceID uint64) (InferenceRow, bool, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return InferenceRow{}, false, err
	}
	return b.GetSealedInference(escrowID, inferenceID)
}

func (h *HybridStorage) DeleteSealedInferences(escrowID string) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.DeleteSealedInferences(escrowID)
}

func (h *HybridStorage) SealedInferenceIDs(escrowID string) (map[uint64]uint64, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	return b.SealedInferenceIDs(escrowID)
}

func (h *HybridStorage) RecordValidationsAppliedOnce(escrowID string, entries []ValidationObsEntry) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.RecordValidationsAppliedOnce(escrowID, entries)
}

func (h *HybridStorage) DrainInferenceValidationObs(escrowID string, inferenceID uint64) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.DrainInferenceValidationObs(escrowID, inferenceID)
}

func (h *HybridStorage) DrainInferenceValidationObsBatch(escrowID string, inferenceIDs []uint64) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.DrainInferenceValidationObsBatch(escrowID, inferenceIDs)
}

func (h *HybridStorage) GetValidationObservability(escrowID string) ([]SlotValidationObs, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	return b.GetValidationObservability(escrowID)
}

func (h *HybridStorage) PutEscrowCache(info EscrowCacheInfo) error {
	wrote := false
	for _, b := range h.backends() {
		if err := b.PutEscrowCache(info); err != nil {
			slog.Warn("devshard storage: escrow cache put failed",
				"escrow_id", info.EscrowID,
				"epoch_id", info.EpochID,
				"backend", escrowCacheBackendName(b),
				"error", err)
			continue
		}
		wrote = true
	}
	if !wrote && len(h.backends()) == 0 {
		slog.Warn("devshard storage: escrow cache put skipped; no backends",
			"escrow_id", info.EscrowID)
	}
	return nil
}

func (h *HybridStorage) GetEscrowCache(escrowID string) (*EscrowCacheInfo, error) {
	for _, b := range h.backends() {
		info, err := b.GetEscrowCache(escrowID)
		if err == nil {
			return info, nil
		}
		if errors.Is(err, ErrEscrowCacheNotFound) {
			continue
		}
		slog.Warn("devshard storage: escrow cache get failed",
			"escrow_id", escrowID,
			"backend", escrowCacheBackendName(b),
			"error", err)
	}
	return nil, ErrEscrowCacheNotFound
}

func (h *HybridStorage) DeleteEscrowCache(escrowID string) error {
	for _, b := range h.backends() {
		if err := b.DeleteEscrowCache(escrowID); err != nil {
			slog.Warn("devshard storage: escrow cache delete failed",
				"escrow_id", escrowID,
				"backend", escrowCacheBackendName(b),
				"error", err)
		}
	}
	return nil
}

func escrowCacheBackendName(b Storage) string {
	switch b.(type) {
	case *SQLite:
		return "sqlite"
	case *Postgres:
		return "postgres"
	case *Memory:
		return "memory"
	default:
		return fmt.Sprintf("%T", b)
	}
}

func (h *HybridStorage) PruneEpoch(epochID uint64) error {
	for _, b := range h.backends() {
		if err := b.PruneEpoch(epochID); err != nil {
			return err
		}
	}
	h.maybeClearPGBound("prune_epoch", "epoch_id", epochID)
	return nil
}

func (h *HybridStorage) pruneBefore(cutoff uint64) error {
	for _, b := range h.backends() {
		rp, ok := b.(rangePruner)
		if !ok {
			return fmt.Errorf("storage backend does not support range prune")
		}
		if err := rp.pruneBefore(cutoff); err != nil {
			return err
		}
	}
	h.maybeClearPGBound("range_prune", "cutoff", cutoff)
	return nil
}

func (h *HybridStorage) ClearValidationObs(escrowID string) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.ClearValidationObs(escrowID)
}

func (h *HybridStorage) SetValidationObsRebuildPending(escrowID string, pending bool) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	return b.SetValidationObsRebuildPending(escrowID, pending)
}

func (h *HybridStorage) ValidationObsRebuildPending(escrowID string) (bool, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return false, err
	}
	return b.ValidationObsRebuildPending(escrowID)
}

func (h *HybridStorage) LockValidationObsRebuild(escrowID string) (func(), bool, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return nil, false, err
	}
	return b.LockValidationObsRebuild(escrowID)
}

func (h *HybridStorage) Acquire(ctx context.Context, escrowID string, inferenceID, epochID uint64, owner LeaseOwner) (bool, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return false, err
	}
	ls, ok := b.(LeaseStore)
	if !ok {
		return false, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.Acquire(ctx, escrowID, inferenceID, epochID, owner)
}

func (h *HybridStorage) DescribeLease(ctx context.Context, escrowID string, inferenceID, epochID uint64) (LeaseInfo, bool, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return LeaseInfo{}, false, err
	}
	ls, ok := b.(LeaseStore)
	if !ok {
		return LeaseInfo{}, false, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.DescribeLease(ctx, escrowID, inferenceID, epochID)
}

func (h *HybridStorage) AcquireOneStale(ctx context.Context, escrowID string, owner LeaseOwner, ttl time.Duration) (uint64, uint64, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return 0, 0, err
	}
	ls, ok := b.(LeaseStore)
	if !ok {
		return 0, 0, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.AcquireOneStale(ctx, escrowID, owner, ttl)
}

func (h *HybridStorage) AcquireOneStaleAmong(ctx context.Context, escrowID string, epochID uint64, inferenceIDs []uint64, owner LeaseOwner, ttl time.Duration) (uint64, uint64, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return 0, 0, err
	}
	ls, ok := b.(LeaseStore)
	if !ok {
		return 0, 0, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.AcquireOneStaleAmong(ctx, escrowID, epochID, inferenceIDs, owner, ttl)
}

func (h *HybridStorage) SetResult(ctx context.Context, escrowID string, inferenceID, epochID uint64, status LeaseStatus, owner LeaseOwner) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	ls, ok := b.(LeaseStore)
	if !ok {
		return fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.SetResult(ctx, escrowID, inferenceID, epochID, status, owner)
}

func (h *HybridStorage) OwnsPendingLease(ctx context.Context, escrowID string, inferenceID, epochID uint64, owner LeaseOwner) (bool, error) {
	b, err := h.routed(escrowID)
	if err != nil {
		return false, err
	}
	ls, ok := b.(LeaseStore)
	if !ok {
		return false, fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.OwnsPendingLease(ctx, escrowID, inferenceID, epochID, owner)
}

func (h *HybridStorage) Release(ctx context.Context, escrowID string, inferenceID, epochID uint64, owner LeaseOwner) error {
	b, err := h.routed(escrowID)
	if err != nil {
		return err
	}
	ls, ok := b.(LeaseStore)
	if !ok {
		return fmt.Errorf("storage backend does not support validation leases")
	}
	return ls.Release(ctx, escrowID, inferenceID, epochID, owner)
}

func (h *HybridStorage) Close() error {
	h.fatalStopOnce.Do(func() { close(h.fatalStop) })
	h.mu.Lock()
	stop := h.reconnectStop
	done := h.reconnectDone
	if stop != nil {
		select {
		case <-stop:
		default:
			close(stop)
		}
		h.reconnectStop = nil
	}
	h.mu.Unlock()
	if done != nil {
		<-done
	}

	var firstErr error
	for _, b := range h.backends() {
		if err := b.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

var _ Storage = (*HybridStorage)(nil)
var _ LeaseStore = (*HybridStorage)(nil)
