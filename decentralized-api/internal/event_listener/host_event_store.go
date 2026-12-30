package event_listener

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"common/logging"
	"common/nodemanager/gen"
	"decentralized-api/apiconfig"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/productscience/inference/x/inference/types"
	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrWriterLocked means another process holds this writer's feed lock.
var ErrWriterLocked = errors.New("host event writer lock is held")

// ErrStoreCorrupt wraps a store error whose code SQLite itself classifies as a
// corrupt image. The caller recovers by recreating the file, never by retrying.
var ErrStoreCorrupt = errors.New("host event store is corrupt")

// wrapStoreCorrupt marks errors SQLite classifies as a corrupt image; every
// other error passes through unchanged.
func wrapStoreCorrupt(err error) error {
	if err == nil || !sqliteRecreate(err) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrStoreCorrupt, err)
}

// ErrFeedDiverged means the stored generation, next sequence, or emitted height
// does not match the ring. The height was not written.
var ErrFeedDiverged = errors.New("host event feed diverged")

// AppendExpect is the ring's position for the height about to be stored.
// NextSeq is the ring head plus one. PrevHeight is the height before it.
type AppendExpect struct {
	Generation uint64
	NextSeq    uint64
	PrevHeight int64
}

// errInjectedFeedUpdate fails the feed-meta write so the height transaction rolls back.
var errInjectedFeedUpdate = errors.New("injected host event feed update failure")

// hotTailRows is the in-memory ring capacity the store reloads on boot.
const hotTailRows = apiconfig.DefaultHostEventRingCapacity

// sqliteReaderConns is the SQLite pool for store reads. The writer holds one
// extra sql.Conn, so MaxOpenConns is this plus one.
const sqliteReaderConns = 4

// HostEventSnapshot is the saved feed cursor and the hot tail for one writer.
type HostEventSnapshot struct {
	Generation    uint64
	NextSeq       uint64
	EmittedHeight int64
	OldestSeq     uint64
	Tail          []apiconfig.HostEvent
	Empty         bool
}

// StoreHead is the last committed row for one writer.
type StoreHead struct {
	Seq        uint64
	Height     int64
	Generation uint64
	Empty      bool
}

// HostEventStore is the catch-up window behind the memory ring.
// Every operation is scoped to the writer the store was opened for.
type HostEventStore interface {
	Writer() string
	// HoldWriter takes this process's writer lock when it does not hold one.
	// ErrWriterLocked means another process has it.
	HoldWriter(ctx context.Context) error
	AppendHeight(ctx context.Context, height int64, epoch uint64, events []apiconfig.HostEvent, expect AppendExpect) ([]apiconfig.HostEvent, error)
	Read(ctx context.Context, afterSeq uint64, kinds []apiconfig.HostEventKind, limit int) (rows []apiconfig.HostEvent, generation uint64, err error)
	// Oldest is the smallest retained sequence. empty is true when this writer has no rows.
	Oldest(ctx context.Context) (seq uint64, empty bool, generation uint64, err error)
	ResolveBlock(ctx context.Context, height int64) (seq uint64, found bool, generation uint64, err error)
	Prune(ctx context.Context, currentEpoch uint64) error
	Load(ctx context.Context) (HostEventSnapshot, error)
	Head(ctx context.Context) (StoreHead, error)
	// FeedHead is Head for readers that only need the sequence and generation.
	// empty is true when this writer has no rows.
	FeedHead(ctx context.Context) (seq, generation uint64, empty bool, err error)
	// Recreate moves a corrupt SQLite image aside and reopens the store at the
	// same path. The pool and the writer flock stay live, so a failed recreate
	// keeps serving and the caller retries. Postgres has no file to move and
	// always errors.
	Recreate(ctx context.Context) error
	Reset(ctx context.Context, generation uint64) error
	Close() error
}

type dbStore struct {
	dialect    string
	writer     string
	db         *sql.DB
	lockKey    int64
	mu         sync.Mutex
	conn       *sql.Conn
	sqliteLock *os.File
	reconnect  bool
	reloads    int

	// path is the SQLite file this store opened; Recreate moves it aside.
	path string
	// recreateReopen reopens the SQLite file during Recreate. A test replaces
	// it to fail the reopen after the rename.
	recreateReopen func(ctx context.Context, path, writer string) (*dbStore, error)
	// recreateMu is the recreate barrier: a reader holds the read side for one
	// read transaction, Recreate holds the write side while it swaps s.db, so
	// no read runs against s.db during the swap. Writers never take it, so a
	// read never waits on an append.
	recreateMu sync.RWMutex

	generation     uint64
	pruneCalls     int
	insertStmts    int
	failFeedUpdate bool
	failOnce       bool
	headErr        error
	resetErr       error
	loadErr        error
	stmtErr        error
	waitCtx        bool
	inTx           func(ctx context.Context, tx *sql.Tx) error
	onPrune        func()
	// betweenRead runs after the feed-row SELECT in Load and Head so a test
	// can commit another height before the tail SELECT.
	betweenRead func()
}

func (s *dbStore) Writer() string { return s.writer }

func (s *dbStore) HoldWriter(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureConn(ctx)
}

func sqliteDSN(path string) string {
	p := strings.ReplaceAll(path, " ", "%20")
	return "file:" + p + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
}

// canonicalSQLitePath resolves links even when their final target does not yet
// exist, so creating the database cannot change the writer lock's identity.
func canonicalSQLitePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(os.PathSeparator) + path
	}
	for hops := 0; ; hops++ {
		// Split preserves link/.. in the parent; Dir and Join would clean it
		// before the filesystem has resolved the link's actual destination.
		dir, name := filepath.Split(path)
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		if hops >= 40 {
			return "", &os.PathError{Op: "resolve sqlite path", Path: path, Err: syscall.ELOOP}
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			path = target
		} else {
			path = dir + string(os.PathSeparator) + target
		}
	}
}

func openSQLiteStore(path, writer string) (*dbStore, error) {
	// Readers and the pinned writer use separate connections. A private
	// in-memory database would give each connection a different event log.
	if path == ":memory:" {
		return nil, errors.New("host event store requires a SQLite file, got :memory:")
	}
	canonical, err := canonicalSQLitePath(path)
	if err != nil {
		return nil, err
	}
	// Keep this lock file in place: unlinking it would let another opener
	// lock a different inode while the current process still owns the old one.
	lock, err := os.OpenFile(fmt.Sprintf("%s.writer-%x.lock", canonical, writerLockKey(writer)), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrWriterLocked
		}
		return nil, err
	}
	// Own the writer before opening or recovering the database, including the
	// fresh-file case where no SQL transaction has acquired a lock yet.
	path = canonical
	s, err := openSQLiteFile(context.Background(), path, writer)
	if err != nil && sqliteRecreate(err) {
		if _, mvErr := moveCorruptSQLite(path); mvErr != nil {
			err = fmt.Errorf("%w (moving aside: %v)", err, mvErr)
		} else {
			s, err = openSQLiteFile(context.Background(), path, writer)
		}
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	s.sqliteLock = lock
	return s, nil
}

// sqliteRecreate reports a database image SQLite itself rejected.
// Permission, disk, and lock errors are not in this set.
func sqliteRecreate(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code() & 0xff {
	case sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CORRUPT:
		return true
	default:
		return false
	}
}

// corruptAsideRetention keeps the newest N move-aside groups; older ones are
// removed so a persistent fault cannot fill the data directory.
const corruptAsideRetention = 5

// asideName is the move-aside base name for path; a test replaces it to force
// a deterministic sidecar rename failure.
var asideName = func(path string) string {
	return fmt.Sprintf("%s.bad.%d", path, time.Now().UnixNano())
}

// moveCorruptSQLite renames the WAL sidecars and then the main file aside and
// returns the aside name, so a failed reopen can move them back. The main file
// moves last: a sidecar rename failure restores what moved, so the path never
// sits half-moved and the old pool never opens an empty store. Each aside file
// is restricted to the owner, since it is a plaintext copy of the store.
func moveCorruptSQLite(path string) (string, error) {
	aside := asideName(path)
	var moved []string
	restore := func(err error) error {
		var restoreErr error
		for _, suffix := range moved {
			if renameErr := os.Rename(aside+suffix, path+suffix); renameErr != nil {
				restoreErr = errors.Join(restoreErr, renameErr)
			}
		}
		if restoreErr == nil {
			return err
		}
		logging.Warn("host_event_store: move-aside restore", types.EventProcessing, "aside", aside, "error", restoreErr)
		return fmt.Errorf("%w (restoring aside: %v)", err, restoreErr)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Rename(path+suffix, aside+suffix); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", restore(err)
		}
		moved = append(moved, suffix)
		if err := os.Chmod(aside+suffix, 0o600); err != nil {
			return "", restore(err)
		}
	}
	if err := os.Rename(path, aside); err != nil && !os.IsNotExist(err) {
		return "", restore(err)
	}
	if err := os.Chmod(aside, 0o600); err != nil && !os.IsNotExist(err) {
		if renameErr := os.Rename(aside, path); renameErr != nil && !os.IsNotExist(renameErr) {
			err = errors.Join(err, renameErr)
		}
		return "", restore(err)
	}
	pruneOldCorruptAsides(path, aside)
	return aside, nil
}

// pruneOldCorruptAsides removes move-aside groups beyond the newest
// corruptAsideRetention, so a persistent fault cannot fill the data directory.
// keep is the in-flight aside: never removed or counted, so a backwards clock step cannot prune it.
func pruneOldCorruptAsides(path, keep string) {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keepN, keepErr := strconv.ParseInt(strings.TrimPrefix(keep, path+".bad."), 10, 64)
	nums := make(map[int64]struct{}, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base+".bad.") {
			continue
		}
		suffix := strings.TrimPrefix(name, base+".bad.")
		for _, side := range []string{"-wal", "-shm"} {
			suffix = strings.TrimSuffix(suffix, side)
		}
		n, err := strconv.ParseInt(suffix, 10, 64)
		if err != nil {
			continue
		}
		if keepErr == nil && n == keepN {
			continue
		}
		nums[n] = struct{}{}
	}
	if len(nums) <= corruptAsideRetention {
		return
	}
	sorted := make([]int64, 0, len(nums))
	for n := range nums {
		sorted = append(sorted, n)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] > sorted[j] })
	for _, n := range sorted[corruptAsideRetention:] {
		old := fmt.Sprintf("%s.bad.%d", path, n)
		_ = os.Remove(old)
		_ = os.Remove(old + "-wal")
		_ = os.Remove(old + "-shm")
	}
}

// restoreCorruptSQLite moves the aside files back to path after a failed
// reopen, so the old pool keeps answering against the original name.
func restoreCorruptSQLite(path, aside string) error {
	var restoreErr error
	if err := os.Rename(aside, path); err != nil {
		restoreErr = errors.Join(restoreErr, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Rename(aside+suffix, path+suffix); err != nil && !os.IsNotExist(err) {
			restoreErr = errors.Join(restoreErr, err)
		}
	}
	if restoreErr != nil {
		logging.Warn("host_event_store: recreate restore", types.EventProcessing, "path", path, "aside", aside, "error", restoreErr)
	}
	return restoreErr
}

// Recreate moves a corrupt SQLite image aside and reopens a fresh store at the
// same path, under s.mu. The writer flock is held on s.sqliteLock and never
// released, and the old pool stays live until the replacement is adopted, so a
// failed rename or reopen leaves this store answering and the caller retries.
func (s *dbStore) Recreate(ctx context.Context) error {
	if s.dialect != "sqlite" {
		return fmt.Errorf("host event store recreate: unsupported for %s", s.dialect)
	}
	// A canceled caller must move nothing: check before the barrier and the rename.
	if err := ctx.Err(); err != nil {
		return err
	}
	// The barrier write side drains every read before the swap; s.mu then
	// excludes the writers while fields are adopted.
	s.recreateMu.Lock()
	defer s.recreateMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	// A cancel while waiting for the barrier must still move nothing.
	if err := ctx.Err(); err != nil {
		return err
	}
	aside, err := moveCorruptSQLite(s.path)
	if err != nil {
		return err
	}
	reopen := s.recreateReopen
	if reopen == nil {
		reopen = openSQLiteFile
	}
	fresh, err := reopen(ctx, s.path, s.writer)
	if err != nil {
		// The old pool still names s.path, so the aside must come back or a
		// later connection creates an empty database there.
		if restoreErr := restoreCorruptSQLite(s.path, aside); restoreErr != nil {
			return fmt.Errorf("%w (restoring aside: %v)", err, restoreErr)
		}
		return err
	}
	oldConn, oldDB := s.conn, s.db
	s.conn = fresh.conn
	s.db = fresh.db
	if oldConn != nil {
		closeWriterConn(oldConn)
	}
	_ = oldDB.Close()
	return nil
}

func openSQLiteFile(ctx context.Context, path, writer string) (*dbStore, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(sqliteReaderConns + 1)
	db.SetMaxIdleConns(sqliteReaderConns)
	s := &dbStore{dialect: "sqlite", writer: writer, db: db, path: path}
	if err := s.pingAndSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.ensureConn(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func openPostgresStore(ctx context.Context, writer string) (*dbStore, error) {
	cfg, err := pgx.ParseConfig("")
	if err != nil {
		return nil, fmt.Errorf("parse postgres config: %w", err)
	}
	db := stdlib.OpenDB(*cfg)
	s := &dbStore{dialect: "postgres", writer: writer, db: db, lockKey: writerLockKey(writer)}
	if err := s.pingAndSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.ensureConn(ctx); err != nil {
		if errors.Is(err, ErrWriterLocked) {
			return s, nil
		}
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func writerLockKey(writer string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(writer))
	return int64(h.Sum64() & 0x7fffffffffffffff)
}

func (s *dbStore) pingAndSchema(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return err
	}
	payload := "BLOB"
	if s.dialect == "postgres" {
		payload = "BYTEA"
	}
	stmts := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS host_events (
			writer TEXT NOT NULL,
			seq BIGINT NOT NULL,
			height BIGINT NOT NULL,
			kind INTEGER NOT NULL,
			epoch_index BIGINT NOT NULL,
			observed_at_unix BIGINT NOT NULL,
			payload %s NOT NULL,
			PRIMARY KEY (writer, seq)
		)`, payload),
		`CREATE INDEX IF NOT EXISTS host_events_kind_seq ON host_events (writer, kind, seq)`,
		`CREATE INDEX IF NOT EXISTS host_events_epoch ON host_events (writer, epoch_index)`,
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS host_events_block_height ON host_events (writer, height) WHERE kind = %d`, apiconfig.HostEventKindBlock),
		`CREATE INDEX IF NOT EXISTS host_events_height ON host_events (writer, height)`,
		`CREATE TABLE IF NOT EXISTS host_event_feed (
			writer TEXT PRIMARY KEY,
			generation BIGINT NOT NULL,
			next_seq BIGINT NOT NULL,
			emitted_height BIGINT NOT NULL
		)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("host event schema: %w", err)
		}
	}
	return nil
}

func (s *dbStore) ensureConn(ctx context.Context) error {
	if s.conn != nil {
		return nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	if s.dialect == "postgres" {
		var ok bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", s.lockKey).Scan(&ok); err != nil || !ok {
			_ = conn.Close()
			if err == nil {
				err = ErrWriterLocked
			}
			return err
		}
	}
	s.conn = conn
	if s.reconnect {
		s.reloads++
		s.reconnect = false
	}
	return nil
}

// dropConn closes the writer session instead of returning it to the pool.
// Raw's ErrBadConn makes database/sql call the driver Close. On Postgres that
// ends the session and releases its advisory lock.
func (s *dbStore) dropConn() {
	if s.conn == nil {
		return
	}
	conn := s.conn
	s.conn = nil
	closeWriterConn(conn)
}

// closeWriterConn ends one writer session. Raw's ErrBadConn makes database/sql
// call the driver Close.
func closeWriterConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

// beginRead opens a read-only transaction holding the recreate barrier's read
// side until the caller releases it, so no read runs against s.db while
// Recreate swaps it. Postgres uses REPEATABLE READ so Load and Head see one
// commit across their feed-row and tail SELECTs.
func (s *dbStore) beginRead(ctx context.Context) (*sql.Tx, func(), error) {
	s.recreateMu.RLock()
	opts := &sql.TxOptions{ReadOnly: true}
	if s.dialect == "postgres" {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		s.recreateMu.RUnlock()
		return nil, nil, err
	}
	return tx, s.recreateMu.RUnlock, nil
}

func (s *dbStore) begin(ctx context.Context) (*sql.Tx, error) {
	if err := s.ensureConn(ctx); err != nil {
		return nil, err
	}
	if s.stmtErr != nil {
		err := s.stmtErr
		s.stmtErr = nil
		s.dropConn()
		s.reconnect = true
		return nil, err
	}
	var (
		tx  *sql.Tx
		err error
	)
	if s.conn != nil {
		tx, err = s.conn.BeginTx(ctx, nil)
	} else {
		tx, err = s.db.BeginTx(ctx, nil)
	}
	if err != nil {
		return nil, s.lost(err)
	}
	return tx, nil
}

// lost closes the lock session when err means that session is gone.
// A later write opens a new connection and takes the advisory lock again.
func (s *dbStore) lost(err error) error {
	if err == nil || !sessionLost(err) {
		return err
	}
	s.dropConn()
	s.reconnect = true
	return err
}

func sessionLost(err error) bool {
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		code := string(pgErr.Code)
		if strings.HasPrefix(code, "08") {
			return true
		}
		switch code {
		case "57P01", "57P02", "57P03":
			return true
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "conn closed") || strings.Contains(msg, "broken pipe")
}

func (s *dbStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if s.sqliteLock != nil {
			_ = s.sqliteLock.Close()
			s.sqliteLock = nil
		}
	}()
	if s.conn != nil {
		if s.dialect == "postgres" {
			_, _ = s.conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", s.lockKey)
		}
		_ = s.conn.Close()
		s.conn = nil
	}
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *dbStore) AppendHeight(ctx context.Context, height int64, epoch uint64, events []apiconfig.HostEvent, expect AppendExpect) (stored []apiconfig.HostEvent, err error) {
	if len(events) == 0 {
		return nil, errors.New("host event height has no events")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = tx.Rollback()
		if err != nil {
			err = s.lost(err)
		}
	}()
	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
			return nil, err
		}
	}
	if s.inTx != nil {
		if err := s.inTx(ctx, tx); err != nil {
			return nil, err
		}
	}

	var (
		gen     uint64
		nextSeq uint64
		emitted int64
	)
	err = tx.QueryRowContext(ctx, s.q(`SELECT generation, next_seq, emitted_height FROM host_event_feed WHERE writer = ?`), s.writer).
		Scan(&gen, &nextSeq, &emitted)
	if errors.Is(err, sql.ErrNoRows) {
		gen = s.generation
		if gen == 0 {
			gen = 1
		}
		nextSeq = 1
		emitted = 0
	} else if err != nil {
		return nil, err
	}
	if nextSeq == 0 {
		nextSeq = 1
	}
	// A height already committed is returned as stored only when this is the
	// same generation and the first row is the ring's next sequence. That is
	// the crash between commit and marker write. Every other already-emitted
	// case, including no rows, is a new generation. A new height must continue
	// the ring. The first height of a generation is the tip, so an empty
	// cursor does not have to equal H-1.
	if emitted >= height {
		rows, err := s.eventsForHeight(ctx, tx, height)
		if err != nil {
			return nil, err
		}
		if alreadyEmittedMatch(gen, rows, expect) {
			return rows, nil
		}
		return nil, errFeedDiverged(gen, nextSeq, emitted, expect)
	}
	if feedDiverged(gen, nextSeq, emitted, expect) {
		return nil, errFeedDiverged(gen, nextSeq, emitted, expect)
	}

	now := time.Now().Unix()
	out := make([]apiconfig.HostEvent, len(events))
	copy(out, events)
	for i := range out {
		if out[i].ObservedAtUnix == 0 {
			out[i].ObservedAtUnix = now
		}
		out[i].Seq = nextSeq
		nextSeq++
	}
	if err := s.insertEvents(ctx, tx, height, epoch, out); err != nil {
		return nil, err
	}
	if s.failFeedUpdate || s.failOnce {
		s.failOnce = false
		return nil, errInjectedFeedUpdate
	}
	upsert := s.q(`INSERT INTO host_event_feed (writer, generation, next_seq, emitted_height) VALUES (?, ?, ?, ?)
		ON CONFLICT(writer) DO UPDATE SET next_seq = excluded.next_seq, emitted_height = excluded.emitted_height`)
	if _, err := tx.ExecContext(ctx, upsert, s.writer, gen, nextSeq, height); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// alreadyEmittedMatch is the crash between commit and marker write: the store
// has this height, the ring does not, and the cursor still names it.
func alreadyEmittedMatch(gen uint64, rows []apiconfig.HostEvent, expect AppendExpect) bool {
	return gen == expect.Generation && len(rows) > 0 && rows[0].Seq == expect.NextSeq
}

// feedDiverged reports that the stored cursor cannot continue the ring.
// An empty generation (next_seq 1, nothing emitted) accepts the tip as its first height.
func feedDiverged(gen, nextSeq uint64, emitted int64, expect AppendExpect) bool {
	if gen != expect.Generation || nextSeq != expect.NextSeq {
		return true
	}
	if nextSeq == 1 && emitted == 0 {
		return false
	}
	return emitted != expect.PrevHeight
}

func errFeedDiverged(gen, nextSeq uint64, emitted int64, expect AppendExpect) error {
	return fmt.Errorf("%w: store generation %d next_seq %d emitted_height %d, ring generation %d next_seq %d prev_height %d",
		ErrFeedDiverged, gen, nextSeq, emitted, expect.Generation, expect.NextSeq, expect.PrevHeight)
}

func (s *dbStore) eventsForHeight(ctx context.Context, tx *sql.Tx, height int64) ([]apiconfig.HostEvent, error) {
	rows, err := tx.QueryContext(ctx, s.q(`SELECT seq, height, kind, epoch_index, observed_at_unix, payload FROM host_events WHERE writer = ? AND height = ? ORDER BY seq`), s.writer, height)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEvents(rows, 0)
}

func (s *dbStore) Read(ctx context.Context, afterSeq uint64, kinds []apiconfig.HostEventKind, limit int) ([]apiconfig.HostEvent, uint64, error) {
	tx, release, err := s.beginRead(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	defer tx.Rollback()
	generation, err := s.feedGeneration(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	if len(kinds) == 0 || limit <= 0 {
		return nil, generation, nil
	}
	// The RPC bounds the list; this repeat keeps any caller from sizing the
	// statement by a slice it did not normalize.
	if len(kinds) > apiconfig.MaxHostEventKinds {
		return nil, generation, fmt.Errorf("host event store read: %d kinds exceeds the %d supported", len(kinds), apiconfig.MaxHostEventKinds)
	}
	for _, kind := range kinds {
		if !apiconfig.SupportedHostEventKind(kind) {
			return nil, generation, fmt.Errorf("host event store read: unsupported kind %d", int32(kind))
		}
	}
	args := make([]any, 0, len(kinds)+3)
	args = append(args, s.writer, afterSeq)
	holders := make([]string, len(kinds))
	for i, kind := range kinds {
		holders[i] = s.ph(len(args) + 1)
		args = append(args, int32(kind))
	}
	args = append(args, limit)
	q := fmt.Sprintf(`SELECT seq, height, kind, epoch_index, observed_at_unix, payload
		FROM host_events WHERE writer = %s AND seq > %s AND kind IN (%s) ORDER BY seq LIMIT %s`,
		s.ph(1), s.ph(2), strings.Join(holders, ", "), s.ph(len(args)))
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, generation, err
	}
	defer rows.Close()
	events, err := scanEvents(rows, limit)
	if err != nil {
		return nil, generation, err
	}
	return events, generation, nil
}

func (s *dbStore) Oldest(ctx context.Context) (uint64, bool, uint64, error) {
	tx, release, err := s.beginRead(ctx)
	if err != nil {
		return 0, true, 0, err
	}
	defer release()
	defer tx.Rollback()
	generation, err := s.feedGeneration(ctx, tx)
	if err != nil {
		return 0, true, 0, err
	}
	var seq sql.NullInt64
	err = tx.QueryRowContext(ctx, s.q(`SELECT MIN(seq) FROM host_events WHERE writer = ?`), s.writer).Scan(&seq)
	if err != nil {
		return 0, true, generation, err
	}
	if !seq.Valid || seq.Int64 <= 0 {
		return 0, true, generation, nil
	}
	return uint64(seq.Int64), false, generation, nil
}

func (s *dbStore) ResolveBlock(ctx context.Context, height int64) (uint64, bool, uint64, error) {
	tx, release, err := s.beginRead(ctx)
	if err != nil {
		return 0, false, 0, err
	}
	defer release()
	defer tx.Rollback()
	generation, err := s.feedGeneration(ctx, tx)
	if err != nil {
		return 0, false, 0, err
	}
	var seq uint64
	err = tx.QueryRowContext(ctx, s.q(resolveBlockSelect()), s.writer, height).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, generation, nil
	}
	if err != nil {
		return 0, false, generation, err
	}
	return seq, true, generation, nil
}

func (s *dbStore) feedGeneration(ctx context.Context, tx *sql.Tx) (uint64, error) {
	var gen uint64
	err := tx.QueryRowContext(ctx, s.q(`SELECT generation FROM host_event_feed WHERE writer = ?`), s.writer).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return gen, err
}

// resolveBlockSelect inlines kind = BLOCK so SQLite and Postgres can use
// host_events_block_height. A bound kind parameter does not match that partial index.
func resolveBlockSelect() string {
	return fmt.Sprintf(`SELECT seq FROM host_events WHERE writer = ? AND kind = %d AND height = ? LIMIT 1`, apiconfig.HostEventKindBlock)
}

func (s *dbStore) Prune(ctx context.Context, currentEpoch uint64) (err error) {
	if s.onPrune != nil {
		s.onPrune()
	}
	s.mu.Lock()
	s.pruneCalls++
	// Keep the current epoch and the previous one. The chain removes devshard
	// escrows through currentEpoch-2, so epoch N-2 must not stay in the feed.
	// A restart replays those ESCROW_CREATED rows and GetEscrow returns not found.
	cutoff := oldestRetainedEpoch(currentEpoch)
	if cutoff == 0 {
		s.mu.Unlock()
		return nil
	}
	defer s.mu.Unlock()
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
		if err != nil {
			err = s.lost(err)
		}
	}()
	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM host_events WHERE writer = ? AND epoch_index < ?`), s.writer, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *dbStore) Load(ctx context.Context) (HostEventSnapshot, error) {
	if s.loadErr != nil {
		return HostEventSnapshot{}, s.loadErr
	}
	tx, release, err := s.beginRead(ctx)
	if err != nil {
		return HostEventSnapshot{}, wrapStoreCorrupt(err)
	}
	defer release()
	defer tx.Rollback()
	snap := HostEventSnapshot{NextSeq: 1, Empty: true}
	err = tx.QueryRowContext(ctx, s.q(`SELECT generation, next_seq, emitted_height FROM host_event_feed WHERE writer = ?`), s.writer).
		Scan(&snap.Generation, &snap.NextSeq, &snap.EmittedHeight)
	if errors.Is(err, sql.ErrNoRows) {
		return snap, nil
	}
	if err != nil {
		return HostEventSnapshot{}, wrapStoreCorrupt(err)
	}
	if s.betweenRead != nil {
		s.betweenRead()
	}
	if err := tx.QueryRowContext(ctx, s.q(`SELECT COALESCE(MIN(seq), 0) FROM host_events WHERE writer = ?`), s.writer).Scan(&snap.OldestSeq); err != nil {
		return HostEventSnapshot{}, wrapStoreCorrupt(err)
	}
	rows, err := tx.QueryContext(ctx, s.q(`SELECT seq, height, kind, epoch_index, observed_at_unix, payload FROM host_events WHERE writer = ? ORDER BY seq DESC LIMIT ?`), s.writer, hotTailRows)
	if err != nil {
		return HostEventSnapshot{}, wrapStoreCorrupt(err)
	}
	tail, err := scanEvents(rows, hotTailRows)
	_ = rows.Close()
	if err != nil {
		return HostEventSnapshot{}, wrapStoreCorrupt(err)
	}
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}
	snap.Tail = tail
	snap.Empty = len(tail) == 0
	if snap.NextSeq == 0 {
		snap.NextSeq = 1
	}
	return snap, nil
}

func (s *dbStore) Head(ctx context.Context) (StoreHead, error) {
	if s.headErr != nil {
		return StoreHead{}, s.headErr
	}
	if s.waitCtx {
		<-ctx.Done()
		return StoreHead{}, ctx.Err()
	}
	tx, release, err := s.beginRead(ctx)
	if err != nil {
		return StoreHead{}, wrapStoreCorrupt(err)
	}
	defer release()
	defer tx.Rollback()
	head := StoreHead{Empty: true}
	err = tx.QueryRowContext(ctx, s.q(`SELECT generation FROM host_event_feed WHERE writer = ?`), s.writer).Scan(&head.Generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return StoreHead{}, wrapStoreCorrupt(err)
	}
	if s.betweenRead != nil {
		s.betweenRead()
	}
	err = tx.QueryRowContext(ctx, s.q(`SELECT seq, height FROM host_events WHERE writer = ? ORDER BY seq DESC LIMIT 1`), s.writer).Scan(&head.Seq, &head.Height)
	if errors.Is(err, sql.ErrNoRows) {
		return head, nil
	}
	if err != nil {
		return StoreHead{}, wrapStoreCorrupt(err)
	}
	head.Empty = false
	return head, nil
}

// FeedHead is the last committed sequence and this writer's generation.
// empty is true when there are no rows. seq is then 0. generation can still
// be set after a reset that deleted the rows.
func (s *dbStore) FeedHead(ctx context.Context) (uint64, uint64, bool, error) {
	head, err := s.Head(ctx)
	if err != nil {
		return 0, 0, true, err
	}
	return head.Seq, head.Generation, head.Empty, nil
}

func (s *dbStore) Reset(ctx context.Context, generation uint64) (err error) {
	if generation == 0 {
		generation = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resetErr != nil {
		return s.resetErr
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
		if err != nil {
			err = s.lost(err)
		}
	}()
	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM host_events WHERE writer = ?`), s.writer); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO host_event_feed (writer, generation, next_seq, emitted_height) VALUES (?, ?, 1, 0)
		ON CONFLICT(writer) DO UPDATE SET generation = excluded.generation, next_seq = excluded.next_seq, emitted_height = excluded.emitted_height`), s.writer, generation); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.generation = generation
	return nil
}

func (s *dbStore) q(query string) string {
	if s.dialect != "postgres" {
		return query
	}
	n := 1
	var b strings.Builder
	for _, r := range query {
		if r == '?' {
			fmt.Fprintf(&b, "$%d", n)
			n++
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

const hostEventInsertBatch = 64

func (s *dbStore) insertEvents(ctx context.Context, tx *sql.Tx, height int64, epoch uint64, events []apiconfig.HostEvent) error {
	for start := 0; start < len(events); start += hostEventInsertBatch {
		end := start + hostEventInsertBatch
		if end > len(events) {
			end = len(events)
		}
		if err := s.insertEventBatch(ctx, tx, height, epoch, events[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (s *dbStore) insertEventBatch(ctx context.Context, tx *sql.Tx, height int64, epoch uint64, events []apiconfig.HostEvent) error {
	var b strings.Builder
	b.WriteString(`INSERT INTO host_events (writer, seq, height, kind, epoch_index, observed_at_unix, payload) VALUES `)
	args := make([]any, 0, len(events)*7)
	for i, ev := range events {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?, ?, ?, ?, ?, ?, ?)`)
		payload, err := marshalHostEvent(ev)
		if err != nil {
			return err
		}
		args = append(args, s.writer, ev.Seq, height, int32(ev.Kind), epoch, ev.ObservedAtUnix, payload)
	}
	s.insertStmts++
	_, err := tx.ExecContext(ctx, s.q(b.String()), args...)
	return err
}

func marshalHostEvent(ev apiconfig.HostEvent) ([]byte, error) {
	return proto.Marshal(hostEventProto(ev))
}

func unmarshalHostEvent(payload []byte, ev *apiconfig.HostEvent) error {
	msg := &gen.HostEvent{}
	if err := proto.Unmarshal(payload, msg); err != nil {
		return err
	}
	if msg.Escrow != nil {
		ev.Escrow = &apiconfig.EscrowPayload{
			EscrowID:    msg.Escrow.EscrowId,
			EpochIndex:  msg.Escrow.EpochIndex,
			ModelID:     msg.Escrow.ModelId,
			Creator:     msg.Escrow.Creator,
			Amount:      msg.Escrow.Amount,
			Settler:     msg.Escrow.Settler,
			TotalPayout: msg.Escrow.TotalPayout,
			Fees:        msg.Escrow.Fees,
			Remainder:   msg.Escrow.Remainder,
		}
	}
	if msg.Maintenance != nil {
		ev.Maintenance = &apiconfig.MaintenancePayload{
			ReservationID:  msg.Maintenance.ReservationId,
			Participant:    msg.Maintenance.Participant,
			StartHeight:    msg.Maintenance.StartHeight,
			DurationBlocks: msg.Maintenance.DurationBlocks,
			Reason:         msg.Maintenance.Reason,
		}
	}
	if msg.WarmKey != nil {
		ev.WarmKey = &apiconfig.WarmKeyPayload{
			Granter:       msg.WarmKey.Granter,
			Grantee:       msg.WarmKey.Grantee,
			GrantID:       msg.WarmKey.GrantId,
			Height:        msg.WarmKey.Height,
			ExpiresAtUnix: msg.WarmKey.ExpiresAtUnix,
			End:           msg.WarmKey.End,
		}
	}
	if msg.Block != nil {
		ev.Block = &apiconfig.BlockPayload{
			Height:           msg.Block.Height,
			Hash:             append([]byte(nil), msg.Block.Hash...),
			HeaderTimeUnixMs: msg.Block.HeaderTimeUnixMs,
			EpochIndex:       msg.Block.EpochIndex,
			Header:           append([]byte(nil), msg.Block.Header...),
		}
	}
	return nil
}

func hostEventProto(ev apiconfig.HostEvent) *gen.HostEvent {
	msg := &gen.HostEvent{
		Seq:            ev.Seq,
		Kind:           gen.HostEventKind(ev.Kind),
		ObservedAtUnix: ev.ObservedAtUnix,
	}
	if ev.Escrow != nil {
		msg.Escrow = &gen.EscrowPayload{
			EscrowId:    ev.Escrow.EscrowID,
			EpochIndex:  ev.Escrow.EpochIndex,
			ModelId:     ev.Escrow.ModelID,
			Creator:     ev.Escrow.Creator,
			Amount:      ev.Escrow.Amount,
			Settler:     ev.Escrow.Settler,
			TotalPayout: ev.Escrow.TotalPayout,
			Fees:        ev.Escrow.Fees,
			Remainder:   ev.Escrow.Remainder,
		}
	}
	if ev.Maintenance != nil {
		msg.Maintenance = &gen.MaintenancePayload{
			ReservationId:  ev.Maintenance.ReservationID,
			Participant:    ev.Maintenance.Participant,
			StartHeight:    ev.Maintenance.StartHeight,
			DurationBlocks: ev.Maintenance.DurationBlocks,
			Reason:         ev.Maintenance.Reason,
		}
	}
	if ev.WarmKey != nil {
		msg.WarmKey = &gen.WarmKeyPayload{
			Granter:       ev.WarmKey.Granter,
			Grantee:       ev.WarmKey.Grantee,
			GrantId:       ev.WarmKey.GrantID,
			Height:        ev.WarmKey.Height,
			ExpiresAtUnix: ev.WarmKey.ExpiresAtUnix,
			End:           ev.WarmKey.End,
		}
	}
	if ev.Block != nil {
		msg.Block = &gen.BlockPayload{
			Height:           ev.Block.Height,
			Hash:             append([]byte(nil), ev.Block.Hash...),
			HeaderTimeUnixMs: ev.Block.HeaderTimeUnixMs,
			EpochIndex:       ev.Block.EpochIndex,
			Header:           append([]byte(nil), ev.Block.Header...),
		}
	}
	return msg
}

func (s *dbStore) ph(n int) string {
	if s.dialect == "postgres" {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

func scanEvents(rows *sql.Rows, capHint int) ([]apiconfig.HostEvent, error) {
	if capHint < 0 {
		capHint = 0
	}
	out := make([]apiconfig.HostEvent, 0, capHint)
	for rows.Next() {
		var (
			ev      apiconfig.HostEvent
			height  int64
			kind    int32
			epoch   int64
			payload []byte
		)
		if err := rows.Scan(&ev.Seq, &height, &kind, &epoch, &ev.ObservedAtUnix, &payload); err != nil {
			return nil, err
		}
		ev.Kind = apiconfig.HostEventKind(kind)
		if err := unmarshalHostEvent(payload, &ev); err != nil {
			return nil, err
		}
		_ = height
		_ = epoch
		out = append(out, ev)
	}
	return out, rows.Err()
}
