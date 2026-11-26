package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"devshard/types"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// ChatEvidenceSnapshot is one attempt's captured frames. Violations are the
// spans a later checker can send. LastSpan is the newest closed span, including
// one that was not a violation. RaceID is set by the gateway book so a restarted
// process can find the other attempts of the same race.
type ChatEvidenceSnapshot struct {
	Tail       *types.ChatFrameEvidence
	Complete   bool
	Violations []*types.ChatFrameSpanEvidence
	// CountSpans are intermediate signed-count proofs. They stay off the
	// evidence row and off the log: a voter receives one over RPC.
	CountSpans []*types.ChatFrameSpanEvidence
	// FalseEnd is the end_of_stream signature whose chunks contain neither
	// [DONE] nor a terminal error. It stays off the evidence row. The gateway
	// queues it from the live snapshot.
	FalseEnd *types.ChatFrameSpanEvidence
	LastSpan *types.ChatFrameSpanEvidence
	Overflow string
	RaceID   uint64
	// Prefix is the hashed SSE from the start of the stream when it fits in
	// MaxSignedErrorProofBytes. A longer prefix is omitted.
	Prefix []byte
	// ErrorSpan opens the chunk that contains the terminal error. prev is
	// the previous signed frame, so the chain starts at the receipt when
	// that frame was signed first. Nil when the stream has no signed error.
	ErrorSpan *types.ChatFrameSpanEvidence
}

// ChallengeEvidence is one attempt row.
type ChallengeEvidence struct {
	EscrowID       string
	InferenceID    uint64
	Executor       string
	Tail           *types.ChatFrameEvidence
	StreamComplete bool
	Violations     []*types.ChatFrameSpanEvidence
	UpdatedAt      time.Time
	Discarded      bool
}

// ChallengeEvidenceStore keeps attempt rows. The first put creates the row.
// Later puts replace the tail and the complete flag and append violations.
// The winner of a race is a separate record. The first SetWinner for that race
// is the one later lookups return.
type ChallengeEvidenceStore interface {
	Get(ctx context.Context, escrowID string, inferenceID uint64, executor string) (ChallengeEvidence, bool, error)
	Apply(ctx context.Context, escrowID string, inferenceID uint64, executor string, snap ChatEvidenceSnapshot) error
	Discard(ctx context.Context, escrowID string, inferenceID uint64, executor string) error
	PruneBefore(ctx context.Context, cutoff time.Time) error
	// LiveExecutor is the executor of the non-discarded row for this attempt.
	LiveExecutor(ctx context.Context, escrowID string, inferenceID uint64, race uint64) (string, bool, error)
	// SetWinner records the winner of a race. A repeat leaves the first record.
	SetWinner(ctx context.Context, escrowID string, race uint64, inferenceID uint64, executor string) error
	// RaceWinner returns the kept attempt. ok is false when no winner is stored.
	RaceWinner(ctx context.Context, escrowID string, race uint64) (inferenceID uint64, executor string, ok bool, err error)
	// WinnerExecutor returns the executor when this inference is the recorded winner.
	WinnerExecutor(ctx context.Context, escrowID string, inferenceID uint64) (string, bool, error)
	// DiscardOthers marks every other attempt of the race discarded.
	DiscardOthers(ctx context.Context, escrowID string, race uint64, keepInference uint64) error
	// Live returns the non-discarded attempt rows for one escrow.
	Live(ctx context.Context, escrowID string) ([]ChallengeEvidence, error)
}

type evidenceRow struct {
	Tail       []byte   `json:"tail,omitempty"`
	Complete   bool     `json:"complete"`
	Violations [][]byte `json:"violations,omitempty"`
	UpdatedAt  int64    `json:"updated_at"`
	Discarded  bool     `json:"discarded"`
	RaceID     uint64   `json:"race_id,omitempty"`
}

func snapshotRow(prev evidenceRow, snap ChatEvidenceSnapshot, now time.Time) (evidenceRow, error) {
	row := prev
	row.Complete = snap.Complete
	row.UpdatedAt = now.UnixNano()
	if snap.RaceID != 0 {
		row.RaceID = snap.RaceID
	}
	if snap.Tail != nil {
		raw, err := proto.Marshal(snap.Tail)
		if err != nil {
			return evidenceRow{}, err
		}
		row.Tail = raw
	}
	for _, v := range snap.Violations {
		if v == nil || v.GetCur() == nil {
			continue
		}
		if violationStored(row.Violations, v.GetCur().GetContentHash()) {
			continue
		}
		raw, err := proto.Marshal(v)
		if err != nil {
			return evidenceRow{}, err
		}
		row.Violations = append(row.Violations, raw)
	}
	return row, nil
}

func violationStored(raws [][]byte, hash []byte) bool {
	for _, raw := range raws {
		span := &types.ChatFrameSpanEvidence{}
		if err := proto.Unmarshal(raw, span); err != nil || span.GetCur() == nil {
			continue
		}
		if string(span.GetCur().GetContentHash()) == string(hash) {
			return true
		}
	}
	return false
}

func rowEvidence(escrowID string, inferenceID uint64, executor string, row evidenceRow) (ChallengeEvidence, error) {
	out := ChallengeEvidence{
		EscrowID:       escrowID,
		InferenceID:    inferenceID,
		Executor:       executor,
		StreamComplete: row.Complete,
		UpdatedAt:      time.Unix(0, row.UpdatedAt),
		Discarded:      row.Discarded,
	}
	if len(row.Tail) > 0 {
		out.Tail = &types.ChatFrameEvidence{}
		if err := proto.Unmarshal(row.Tail, out.Tail); err != nil {
			return ChallengeEvidence{}, err
		}
	}
	for _, raw := range row.Violations {
		span := &types.ChatFrameSpanEvidence{}
		if err := proto.Unmarshal(raw, span); err != nil {
			return ChallengeEvidence{}, err
		}
		out.Violations = append(out.Violations, span)
	}
	return out, nil
}

type evidenceKey struct {
	escrow   string
	id       uint64
	executor string
}

type raceWinner struct {
	inference uint64
	executor  string
}

// MemoryChallengeEvidenceStore keeps attempt rows in this process.
type MemoryChallengeEvidenceStore struct {
	mu      sync.Mutex
	rows    map[evidenceKey]evidenceRow
	winners map[string]map[uint64]raceWinner // escrow -> race -> winner
	now     func() time.Time
}

// NewMemoryChallengeEvidenceStore returns an empty store.
func NewMemoryChallengeEvidenceStore() *MemoryChallengeEvidenceStore {
	return &MemoryChallengeEvidenceStore{
		rows:    make(map[evidenceKey]evidenceRow),
		winners: make(map[string]map[uint64]raceWinner),
		now:     time.Now,
	}
}

func (s *MemoryChallengeEvidenceStore) Get(_ context.Context, escrowID string, inferenceID uint64, executor string) (ChallengeEvidence, bool, error) {
	if s == nil {
		return ChallengeEvidence{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[evidenceKey{escrowID, inferenceID, executor}]
	if !ok || row.Discarded {
		return ChallengeEvidence{}, false, nil
	}
	ev, err := rowEvidence(escrowID, inferenceID, executor, row)
	return ev, err == nil, err
}

func (s *MemoryChallengeEvidenceStore) Apply(_ context.Context, escrowID string, inferenceID uint64, executor string, snap ChatEvidenceSnapshot) error {
	if s == nil {
		return fmt.Errorf("nil challenge evidence store")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = make(map[evidenceKey]evidenceRow)
	}
	key := evidenceKey{escrowID, inferenceID, executor}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	row, err := snapshotRow(s.rows[key], snap, now)
	if err != nil {
		return err
	}
	s.rows[key] = row
	return nil
}

func (s *MemoryChallengeEvidenceStore) Discard(_ context.Context, escrowID string, inferenceID uint64, executor string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := evidenceKey{escrowID, inferenceID, executor}
	row, ok := s.rows[key]
	if !ok {
		return nil
	}
	row.Discarded = true
	s.rows[key] = row
	return nil
}

func (s *MemoryChallengeEvidenceStore) PruneBefore(_ context.Context, cutoff time.Time) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if time.Unix(0, row.UpdatedAt).Before(cutoff) {
			delete(s.rows, key)
			s.dropWinnerLocked(key.escrow, row.RaceID, key.id)
		}
	}
	return nil
}

func (s *MemoryChallengeEvidenceStore) LiveExecutor(_ context.Context, escrowID string, inferenceID uint64, race uint64) (string, bool, error) {
	if s == nil {
		return "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return oneLiveExecutor(s.rows, escrowID, inferenceID, race)
}

func (s *MemoryChallengeEvidenceStore) SetWinner(_ context.Context, escrowID string, race uint64, inferenceID uint64, executor string) error {
	if s == nil {
		return fmt.Errorf("nil challenge evidence store")
	}
	if executor == "" || race == 0 {
		return fmt.Errorf("challenge evidence winner requires a race and an executor")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.winners == nil {
		s.winners = make(map[string]map[uint64]raceWinner)
	}
	byRace := s.winners[escrowID]
	if byRace == nil {
		byRace = make(map[uint64]raceWinner)
		s.winners[escrowID] = byRace
	}
	if _, ok := byRace[race]; ok {
		return nil
	}
	byRace[race] = raceWinner{inference: inferenceID, executor: executor}
	return nil
}

func (s *MemoryChallengeEvidenceStore) RaceWinner(_ context.Context, escrowID string, race uint64) (uint64, string, bool, error) {
	if s == nil {
		return 0, "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	byRace := s.winners[escrowID]
	got, ok := byRace[race]
	if !ok || got.executor == "" {
		return 0, "", false, nil
	}
	return got.inference, got.executor, true, nil
}

func (s *MemoryChallengeEvidenceStore) WinnerExecutor(_ context.Context, escrowID string, inferenceID uint64) (string, bool, error) {
	if s == nil {
		return "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exec, ok := winnerExecutorLocked(s.rows, s.winners, escrowID, inferenceID)
	return exec, ok, nil
}

func (s *MemoryChallengeEvidenceStore) DiscardOthers(_ context.Context, escrowID string, race uint64, keepInference uint64) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if key.escrow != escrowID || row.RaceID != race || key.id == keepInference || row.Discarded {
			continue
		}
		row.Discarded = true
		s.rows[key] = row
	}
	return nil
}

func (s *MemoryChallengeEvidenceStore) Live(_ context.Context, escrowID string) ([]ChallengeEvidence, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ChallengeEvidence
	for key, row := range s.rows {
		if key.escrow != escrowID || row.Discarded {
			continue
		}
		ev, err := rowEvidence(key.escrow, key.id, key.executor, row)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, nil
}

func (s *MemoryChallengeEvidenceStore) dropWinnerLocked(escrowID string, race uint64, inferenceID uint64) {
	byRace := s.winners[escrowID]
	got, ok := byRace[race]
	if !ok || got.inference != inferenceID {
		return
	}
	delete(byRace, race)
}

func oneLiveExecutor(rows map[evidenceKey]evidenceRow, escrowID string, inferenceID uint64, race uint64) (string, bool, error) {
	var found string
	var n int
	for key, row := range rows {
		if key.escrow != escrowID || key.id != inferenceID || row.Discarded || row.RaceID != race {
			continue
		}
		n++
		found = key.executor
	}
	if n == 0 {
		return "", false, nil
	}
	if n > 1 {
		return "", false, fmt.Errorf("multiple evidence rows for escrow %s inference %d", escrowID, inferenceID)
	}
	return found, true, nil
}

func winnerExecutorLocked(rows map[evidenceKey]evidenceRow, winners map[string]map[uint64]raceWinner, escrowID string, inferenceID uint64) (string, bool) {
	byRace := winners[escrowID]
	if len(byRace) == 0 {
		return "", false
	}
	seen := make(map[uint64]struct{})
	for key, row := range rows {
		if key.escrow != escrowID || key.id != inferenceID || row.RaceID == 0 {
			continue
		}
		if _, ok := seen[row.RaceID]; ok {
			continue
		}
		seen[row.RaceID] = struct{}{}
		got, ok := byRace[row.RaceID]
		if ok && got.inference == inferenceID && got.executor != "" {
			return got.executor, true
		}
	}
	return "", false
}

const sqliteEvidenceSchema = `
CREATE TABLE IF NOT EXISTS challenge_evidence (
	escrow_id TEXT NOT NULL,
	inference_id INTEGER NOT NULL,
	executor TEXT NOT NULL,
	row_json BLOB NOT NULL,
	row_version INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0,
	race_id INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (escrow_id, inference_id, executor)
)`

const postgresEvidenceSchema = `
CREATE TABLE IF NOT EXISTS challenge_evidence (
	escrow_id TEXT NOT NULL,
	inference_id BIGINT NOT NULL,
	executor TEXT NOT NULL,
	row_json BYTEA NOT NULL,
	row_version BIGINT NOT NULL DEFAULT 0,
	updated_at BIGINT NOT NULL DEFAULT 0,
	race_id BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (escrow_id, inference_id, executor)
)`

const evidenceWriteAttempts = 8

// evidenceReadBarrier runs after a SQL evidence row is read and before it is
// written. Tests use it to force two writers to observe the same version.
var evidenceReadBarrier func()

const sqliteEvidenceWinnerSchema = `
CREATE TABLE IF NOT EXISTS challenge_evidence_winners (
	escrow_id TEXT NOT NULL,
	race_id INTEGER NOT NULL,
	inference_id INTEGER NOT NULL,
	executor TEXT NOT NULL,
	PRIMARY KEY (escrow_id, race_id)
)`

const postgresEvidenceWinnerSchema = `
CREATE TABLE IF NOT EXISTS challenge_evidence_winners (
	escrow_id TEXT NOT NULL,
	race_id BIGINT NOT NULL,
	inference_id BIGINT NOT NULL,
	executor TEXT NOT NULL,
	PRIMARY KEY (escrow_id, race_id)
)`

// SQLChallengeEvidenceStore is the SQLite and Postgres evidence store.
type SQLChallengeEvidenceStore struct {
	db           *sql.DB
	dollar       bool
	schema       string
	winnerSchema string
	loc          string
}

// NewSQLiteChallengeEvidenceStore opens or creates path.
func NewSQLiteChallengeEvidenceStore(path string) (*SQLChallengeEvidenceStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open challenge evidence store: %w", err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=FULL",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pragma %s: %w", pragma, err)
		}
	}
	store := &SQLChallengeEvidenceStore{db: db, schema: sqliteEvidenceSchema, winnerSchema: sqliteEvidenceWinnerSchema, loc: path}
	if err := store.ensure(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// NewPostgresChallengeEvidenceStore opens dsn.
func NewPostgresChallengeEvidenceStore(ctx context.Context, dsn string) (*SQLChallengeEvidenceStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open challenge evidence store: %w", err)
	}
	store := &SQLChallengeEvidenceStore{db: db, dollar: true, schema: postgresEvidenceSchema, winnerSchema: postgresEvidenceWinnerSchema, loc: dsn}
	if err := store.ensure(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the database.
func (s *SQLChallengeEvidenceStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *SQLChallengeEvidenceStore) ensure(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, s.schema); err != nil {
		return fmt.Errorf("create challenge_evidence: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, s.winnerSchema); err != nil {
		return fmt.Errorf("create challenge_evidence_winners: %w", err)
	}
	hasVersion, err := s.hasColumn(ctx, "row_version")
	if err != nil {
		return err
	}
	if !hasVersion {
		alter := `ALTER TABLE challenge_evidence ADD COLUMN row_version INTEGER NOT NULL DEFAULT 0`
		if s.dollar {
			alter = `ALTER TABLE challenge_evidence ADD COLUMN row_version BIGINT NOT NULL DEFAULT 0`
		}
		if _, err := s.db.ExecContext(ctx, alter); err != nil {
			return fmt.Errorf("add challenge_evidence.row_version: %w", err)
		}
	}
	hasUpdated, err := s.hasColumn(ctx, "updated_at")
	if err != nil {
		return err
	}
	if !hasUpdated {
		alter := `ALTER TABLE challenge_evidence ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0`
		if s.dollar {
			alter = `ALTER TABLE challenge_evidence ADD COLUMN updated_at BIGINT NOT NULL DEFAULT 0`
		}
		if _, err := s.db.ExecContext(ctx, alter); err != nil {
			return fmt.Errorf("add challenge_evidence.updated_at: %w", err)
		}
	}
	if err := s.backfillUpdatedAt(ctx); err != nil {
		return err
	}
	hasRace, err := s.hasColumn(ctx, "race_id")
	if err != nil {
		return err
	}
	if !hasRace {
		alter := `ALTER TABLE challenge_evidence ADD COLUMN race_id INTEGER NOT NULL DEFAULT 0`
		if s.dollar {
			alter = `ALTER TABLE challenge_evidence ADD COLUMN race_id BIGINT NOT NULL DEFAULT 0`
		}
		if _, err := s.db.ExecContext(ctx, alter); err != nil {
			return fmt.Errorf("add challenge_evidence.race_id: %w", err)
		}
		if err := s.backfillRaceID(ctx); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS challenge_evidence_updated_at ON challenge_evidence (updated_at)`); err != nil {
		return fmt.Errorf("create challenge_evidence_updated_at: %w", err)
	}
	return nil
}

func (s *SQLChallengeEvidenceStore) hasColumn(ctx context.Context, name string) (bool, error) {
	switch name {
	case "row_version", "updated_at", "race_id":
	default:
		return false, fmt.Errorf("unknown challenge_evidence column %q", name)
	}
	q := fmt.Sprintf(`SELECT 1 FROM pragma_table_info('challenge_evidence') WHERE name = '%s'`, name)
	if s.dollar {
		q = fmt.Sprintf(`SELECT 1 FROM information_schema.columns WHERE table_name = 'challenge_evidence' AND column_name = '%s'`, name)
	}
	var one int
	err := s.db.QueryRowContext(ctx, q).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// backfillUpdatedAt copies updated_at out of row_json for rows the migration
// left at zero. A row whose JSON has no timestamp is stamped now, so the
// upgrade prune does not delete it.
func (s *SQLChallengeEvidenceStore) backfillUpdatedAt(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT escrow_id, inference_id, executor, row_json FROM challenge_evidence WHERE updated_at = 0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		escrow, executor string
		id               uint64
		at               int64
	}
	var pending []item
	for rows.Next() {
		var it item
		var raw []byte
		if err := rows.Scan(&it.escrow, &it.id, &it.executor, &raw); err != nil {
			return err
		}
		var row evidenceRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		it.at = row.UpdatedAt
		if it.at == 0 {
			it.at = time.Now().UnixNano()
		}
		pending = append(pending, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, it := range pending {
		q := fmt.Sprintf(`UPDATE challenge_evidence SET updated_at = %s WHERE escrow_id = %s AND inference_id = %s AND executor = %s AND updated_at = 0`, s.ph(1), s.ph(2), s.ph(3), s.ph(4))
		if _, err := s.db.ExecContext(ctx, q, it.at, it.escrow, it.id, it.executor); err != nil {
			return fmt.Errorf("backfill challenge_evidence.updated_at: %w", err)
		}
	}
	return nil
}

// backfillRaceID copies race_id out of row_json for rows the migration left
// at zero. It runs only when the column was just added.
func (s *SQLChallengeEvidenceStore) backfillRaceID(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT escrow_id, inference_id, executor, row_json FROM challenge_evidence`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		escrow, executor string
		id, race         uint64
	}
	var pending []item
	for rows.Next() {
		var it item
		var raw []byte
		if err := rows.Scan(&it.escrow, &it.id, &it.executor, &raw); err != nil {
			return err
		}
		var row evidenceRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		it.race = row.RaceID
		pending = append(pending, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, it := range pending {
		if it.race == 0 {
			continue
		}
		q := fmt.Sprintf(`UPDATE challenge_evidence SET race_id = %s WHERE escrow_id = %s AND inference_id = %s AND executor = %s AND race_id = 0`, s.ph(1), s.ph(2), s.ph(3), s.ph(4))
		if _, err := s.db.ExecContext(ctx, q, it.race, it.escrow, it.id, it.executor); err != nil {
			return fmt.Errorf("backfill challenge_evidence.race_id: %w", err)
		}
	}
	return nil
}

func (s *SQLChallengeEvidenceStore) Get(ctx context.Context, escrowID string, inferenceID uint64, executor string) (ChallengeEvidence, bool, error) {
	row, ok, err := s.load(ctx, escrowID, inferenceID, executor)
	if err != nil || !ok || row.Discarded {
		return ChallengeEvidence{}, false, err
	}
	ev, err := rowEvidence(escrowID, inferenceID, executor, row)
	return ev, err == nil, err
}

func (s *SQLChallengeEvidenceStore) Apply(ctx context.Context, escrowID string, inferenceID uint64, executor string, snap ChatEvidenceSnapshot) error {
	return s.rewrite(ctx, escrowID, inferenceID, executor, func(prev evidenceRow, _ bool) (evidenceRow, bool, error) {
		row, err := snapshotRow(prev, snap, time.Now())
		if err != nil {
			return evidenceRow{}, false, err
		}
		return row, true, nil
	})
}

func (s *SQLChallengeEvidenceStore) Discard(ctx context.Context, escrowID string, inferenceID uint64, executor string) error {
	return s.rewrite(ctx, escrowID, inferenceID, executor, func(prev evidenceRow, ok bool) (evidenceRow, bool, error) {
		if !ok {
			return evidenceRow{}, false, nil
		}
		prev.Discarded = true
		return prev, true, nil
	})
}

// rewrite reads the evidence row, changes it, and writes it back when the
// version it read is still current. A lost race retries against the new row.
func (s *SQLChallengeEvidenceStore) rewrite(ctx context.Context, escrowID string, inferenceID uint64, executor string, change func(evidenceRow, bool) (evidenceRow, bool, error)) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("nil challenge evidence store")
	}
	var last error
	for try := 0; try < evidenceWriteAttempts; try++ {
		done, err := s.rewriteOnce(ctx, escrowID, inferenceID, executor, change)
		if err == nil && done {
			return nil
		}
		if err != nil && !evidenceWriteRetryable(err) {
			return err
		}
		if evidenceBusy(err) {
			time.Sleep(time.Duration(try+1) * time.Millisecond)
		}
		last = err
	}
	if last == nil {
		last = fmt.Errorf("challenge evidence write lost the version race")
	}
	return last
}

func (s *SQLChallengeEvidenceStore) rewriteOnce(ctx context.Context, escrowID string, inferenceID uint64, executor string, change func(evidenceRow, bool) (evidenceRow, bool, error)) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	raw, version, ok, err := s.loadLocked(ctx, tx, escrowID, inferenceID, executor)
	if err != nil {
		return false, err
	}
	var prev evidenceRow
	if ok {
		if err := json.Unmarshal(raw, &prev); err != nil {
			return false, err
		}
	}
	if evidenceReadBarrier != nil {
		evidenceReadBarrier()
	}
	next, write, err := change(prev, ok)
	if err != nil || !write {
		if err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	if !ok {
		q := fmt.Sprintf(`INSERT INTO challenge_evidence (escrow_id, inference_id, executor, row_json, row_version, updated_at, race_id) VALUES (%s, %s, %s, %s, 1, %s, %s)`, s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6))
		if _, err := tx.ExecContext(ctx, q, escrowID, inferenceID, executor, encoded, next.UpdatedAt, next.RaceID); err != nil {
			if evidenceUniqueViolation(err) {
				return false, nil
			}
			return false, err
		}
	} else {
		q := fmt.Sprintf(`UPDATE challenge_evidence SET row_json = %s, row_version = row_version + 1, updated_at = %s, race_id = %s WHERE escrow_id = %s AND inference_id = %s AND executor = %s AND row_version = %s`, s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7))
		res, err := tx.ExecContext(ctx, q, encoded, next.UpdatedAt, next.RaceID, escrowID, inferenceID, executor, version)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		if n == 0 {
			return false, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLChallengeEvidenceStore) loadLocked(ctx context.Context, tx *sql.Tx, escrowID string, inferenceID uint64, executor string) ([]byte, int64, bool, error) {
	q := fmt.Sprintf(`SELECT row_json, row_version FROM challenge_evidence WHERE escrow_id = %s AND inference_id = %s AND executor = %s`, s.ph(1), s.ph(2), s.ph(3))
	if s.dollar {
		q += ` FOR UPDATE`
	}
	var raw []byte
	var version int64
	err := tx.QueryRowContext(ctx, q, escrowID, inferenceID, executor).Scan(&raw, &version)
	if err == sql.ErrNoRows {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	return raw, version, true, nil
}

func evidenceUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "duplicate key") || strings.Contains(msg, "23505")
}

func evidenceWriteRetryable(err error) bool {
	return evidenceBusy(err) || evidenceUniqueViolation(err)
}

func evidenceBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "could not serialize")
}

func (s *SQLChallengeEvidenceStore) PruneBefore(ctx context.Context, cutoff time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	at := cutoff.UnixNano()
	w := fmt.Sprintf(`DELETE FROM challenge_evidence_winners WHERE EXISTS (
		SELECT 1 FROM challenge_evidence AS e
		WHERE e.escrow_id = challenge_evidence_winners.escrow_id
		  AND e.inference_id = challenge_evidence_winners.inference_id
		  AND e.race_id = challenge_evidence_winners.race_id
		  AND e.updated_at < %s)`, s.ph(1))
	if _, err := tx.ExecContext(ctx, w, at); err != nil {
		return err
	}
	d := fmt.Sprintf(`DELETE FROM challenge_evidence WHERE updated_at < %s`, s.ph(1))
	if _, err := tx.ExecContext(ctx, d, at); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLChallengeEvidenceStore) LiveExecutor(ctx context.Context, escrowID string, inferenceID uint64, race uint64) (string, bool, error) {
	rows, err := s.rowsForInference(ctx, escrowID, inferenceID)
	if err != nil {
		return "", false, err
	}
	return oneLiveExecutor(rows, escrowID, inferenceID, race)
}

func (s *SQLChallengeEvidenceStore) SetWinner(ctx context.Context, escrowID string, race uint64, inferenceID uint64, executor string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("nil challenge evidence store")
	}
	if executor == "" || race == 0 {
		return fmt.Errorf("challenge evidence winner requires a race and an executor")
	}
	q := fmt.Sprintf(`INSERT INTO challenge_evidence_winners (escrow_id, race_id, inference_id, executor) VALUES (%s, %s, %s, %s) ON CONFLICT (escrow_id, race_id) DO NOTHING`, s.ph(1), s.ph(2), s.ph(3), s.ph(4))
	_, err := s.db.ExecContext(ctx, q, escrowID, race, inferenceID, executor)
	return err
}

func (s *SQLChallengeEvidenceStore) RaceWinner(ctx context.Context, escrowID string, race uint64) (uint64, string, bool, error) {
	if s == nil || s.db == nil {
		return 0, "", false, nil
	}
	q := fmt.Sprintf(`SELECT inference_id, executor FROM challenge_evidence_winners WHERE escrow_id = %s AND race_id = %s`, s.ph(1), s.ph(2))
	var inferenceID uint64
	var executor string
	err := s.db.QueryRowContext(ctx, q, escrowID, race).Scan(&inferenceID, &executor)
	if err == sql.ErrNoRows || (err == nil && executor == "") {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return inferenceID, executor, true, nil
}

func (s *SQLChallengeEvidenceStore) WinnerExecutor(ctx context.Context, escrowID string, inferenceID uint64) (string, bool, error) {
	if s == nil || s.db == nil {
		return "", false, nil
	}
	rows, err := s.rowsForInference(ctx, escrowID, inferenceID)
	if err != nil {
		return "", false, err
	}
	seen := make(map[uint64]struct{})
	for _, row := range rows {
		if row.RaceID == 0 {
			continue
		}
		if _, ok := seen[row.RaceID]; ok {
			continue
		}
		seen[row.RaceID] = struct{}{}
		kept, exec, ok, err := s.RaceWinner(ctx, escrowID, row.RaceID)
		if err != nil {
			return "", false, err
		}
		if ok && kept == inferenceID && exec != "" {
			return exec, true, nil
		}
	}
	return "", false, nil
}

func (s *SQLChallengeEvidenceStore) DiscardOthers(ctx context.Context, escrowID string, race uint64, keepInference uint64) error {
	if s == nil || s.db == nil {
		return nil
	}
	q := fmt.Sprintf(`SELECT inference_id, executor, row_json FROM challenge_evidence WHERE escrow_id = %s`, s.ph(1))
	rows, err := s.db.QueryContext(ctx, q, escrowID)
	if err != nil {
		return err
	}
	type item struct {
		id       uint64
		executor string
	}
	var drop []item
	for rows.Next() {
		var it item
		var raw []byte
		if err := rows.Scan(&it.id, &it.executor, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		var row evidenceRow
		if err := json.Unmarshal(raw, &row); err != nil {
			_ = rows.Close()
			return err
		}
		if row.RaceID != race || it.id == keepInference || row.Discarded {
			continue
		}
		drop = append(drop, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, it := range drop {
		if err := s.Discard(ctx, escrowID, it.id, it.executor); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLChallengeEvidenceStore) Live(ctx context.Context, escrowID string) ([]ChallengeEvidence, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("nil challenge evidence store")
	}
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	q := fmt.Sprintf(`SELECT inference_id, executor, row_json FROM challenge_evidence WHERE escrow_id = %s`, s.ph(1))
	rows, err := s.db.QueryContext(ctx, q, escrowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChallengeEvidence
	for rows.Next() {
		var inferenceID uint64
		var executor string
		var raw []byte
		if err := rows.Scan(&inferenceID, &executor, &raw); err != nil {
			return nil, err
		}
		var row evidenceRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, err
		}
		if row.Discarded {
			continue
		}
		ev, err := rowEvidence(escrowID, inferenceID, executor, row)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *SQLChallengeEvidenceStore) rowsForInference(ctx context.Context, escrowID string, inferenceID uint64) (map[evidenceKey]evidenceRow, error) {
	q := fmt.Sprintf(`SELECT executor, row_json FROM challenge_evidence WHERE escrow_id = %s AND inference_id = %s`, s.ph(1), s.ph(2))
	rows, err := s.db.QueryContext(ctx, q, escrowID, inferenceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[evidenceKey]evidenceRow)
	for rows.Next() {
		var executor string
		var raw []byte
		if err := rows.Scan(&executor, &raw); err != nil {
			return nil, err
		}
		var row evidenceRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, err
		}
		out[evidenceKey{escrowID, inferenceID, executor}] = row
	}
	return out, rows.Err()
}

func (s *SQLChallengeEvidenceStore) load(ctx context.Context, escrowID string, inferenceID uint64, executor string) (evidenceRow, bool, error) {
	q := fmt.Sprintf(`SELECT row_json FROM challenge_evidence WHERE escrow_id = %s AND inference_id = %s AND executor = %s`, s.ph(1), s.ph(2), s.ph(3))
	var raw []byte
	err := s.db.QueryRowContext(ctx, q, escrowID, inferenceID, executor).Scan(&raw)
	if err == sql.ErrNoRows {
		return evidenceRow{}, false, nil
	}
	if err != nil {
		return evidenceRow{}, false, err
	}
	var row evidenceRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return evidenceRow{}, false, err
	}
	return row, true, nil
}

func (s *SQLChallengeEvidenceStore) ph(n int) string {
	if s.dollar {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// SealHorizon is how long a live inference can still be challenged:
// execution timeout plus the seal grace.
func SealHorizon(cfg types.SessionConfig) time.Duration {
	timeout := cfg.ExecutionTimeout
	if timeout <= 0 {
		timeout = 32 * 60
	}
	return time.Duration(timeout)*time.Second + time.Duration(cfg.InferenceSealGraceSeconds)*time.Second
}

// EvidenceRetention is the evidence TTL. It covers the seal horizon.
func EvidenceRetention(cfg types.SessionConfig) time.Duration {
	return SealHorizon(cfg)
}
