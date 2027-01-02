package apiconfig

import (
	"context"
	"database/sql"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// hookedDb is a real SQLite database with hooks for delaying or interrupting the config load.
type hookedDb struct {
	*SqliteDb
	afterBootstrap func(ctx context.Context) error
	onGetDb        func()
}

// onNthGetDb runs hook once, right before the database handle is returned for the nth time from now.
func (d *hookedDb) onNthGetDb(n int, hook func()) {
	uses := 0
	d.onGetDb = func() {
		if uses++; uses == n {
			hook()
		}
	}
}

func (d *hookedDb) BootstrapLocal(ctx context.Context) error {
	if err := d.SqliteDb.BootstrapLocal(ctx); err != nil {
		return err
	}
	return d.afterBootstrap(ctx)
}

func (d *hookedDb) GetDb() *sql.DB {
	d.onGetDb()
	return d.SqliteDb.GetDb()
}

// newHookedDb closes the database in t.Cleanup, so a synctest test must call it inside its bubble.
func newHookedDb(t *testing.T, path string) *hookedDb {
	t.Helper()
	db := &hookedDb{
		SqliteDb:       NewSQLiteDb(SqliteConfig{Path: path}),
		afterBootstrap: func(context.Context) error { return nil },
		onGetDb:        func() {},
	}
	t.Cleanup(func() {
		if handle := db.SqliteDb.GetDb(); handle != nil {
			require.NoError(t, handle.Close())
		}
	})
	return db
}

func writeLoadFiles(t *testing.T) (configPath, sqlitePath, nodeConfigPath string) {
	t.Helper()
	dir := t.TempDir()
	configPath = filepath.Join(dir, "api-config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("api:\n  port: 8080\n"), 0o600))
	nodeConfigPath = filepath.Join(dir, "node-config.json")
	require.NoError(t, os.WriteFile(nodeConfigPath, []byte(`[{"host":"http://node","inference_port":8080,"poc_port":5000,"models":{"model":{"args":[]}},"id":"node-1","max_concurrent":1,"hardware":[]}]`), 0o600))
	return configPath, filepath.Join(dir, "gonka.db"), nodeConfigPath
}

// Test flow:
// 1. Make the SQLite bootstrap and the first database access after it each take most of one step's deadline, on the fake clock.
// 2. Load the config and check that it succeeds and that the last step read the node config file.
func TestLoadConfigManager_SlowStepsDoNotShareOneDeadline(t *testing.T) {
	configPath, sqlitePath, nodeConfigPath := writeLoadFiles(t)
	const slowStepDuration = configLoadStepTimeout * 5 / 6
	synctest.Test(t, func(t *testing.T) {
		db := newHookedDb(t, sqlitePath)
		db.afterBootstrap = func(context.Context) error {
			time.Sleep(slowStepDuration)
			db.onNthGetDb(1, func() { time.Sleep(slowStepDuration) })
			return nil
		}

		manager, err := loadConfigManager(db, configPath, sqlitePath, nodeConfigPath)

		require.NoError(t, err)
		require.Len(t, manager.GetNodes(), 1)
	})
}

// Test flow:
// 1. Make the SQLite bootstrap wait until its context ends.
// 2. Load the config and check that the load fails with a deadline error.
func TestLoadConfigManager_BootstrapThatNeverFinishesFails(t *testing.T) {
	configPath, sqlitePath, nodeConfigPath := writeLoadFiles(t)
	synctest.Test(t, func(t *testing.T) {
		db := newHookedDb(t, sqlitePath)
		db.afterBootstrap = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}

		_, err := loadConfigManager(db, configPath, sqlitePath, nodeConfigPath)

		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

type cancelOnMessage struct {
	slog.Handler
	message string
	cancel  context.CancelFunc
}

func (h cancelOnMessage) Handle(_ context.Context, record slog.Record) error {
	if record.Message == h.message {
		h.cancel()
	}
	return nil
}

// Test flow:
// 1. Bootstrap a database and cancel the hydration context right after the nodes are read.
// 2. Check that hydration returns the context error.
func TestHydrateFromDB_ContextEndingPartwayIsAnError(t *testing.T) {
	db := NewSQLiteDb(SqliteConfig{Path: filepath.Join(t.TempDir(), "gonka.db")})
	require.NoError(t, db.BootstrapLocal(context.Background()))
	t.Cleanup(func() { require.NoError(t, db.GetDb().Close()) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger, logOutput, logFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(cancelOnMessage{Handler: logger.Handler(), message: "Reading nodes from DB", cancel: cancel}))
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(logOutput)
		log.SetFlags(logFlags)
	})

	err := (&ConfigManager{sqlDb: db}).HydrateFromDB(ctx)

	require.ErrorIs(t, err, context.Canceled)
}

// Test flow:
// 1. Cancel the migration context at its third use of the database, after the ping and the read of the done marker, so every later write fails.
// 2. Check that the migration returns the context error and does not report success.
func TestMigrateDynamicData_ContextEndingPartwayIsNotSuccess(t *testing.T) {
	db := newHookedDb(t, filepath.Join(t.TempDir(), "gonka.db"))
	require.NoError(t, db.BootstrapLocal(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const firstWrite = 3
	db.onNthGetDb(firstWrite, cancel)

	migrated, err := (&ConfigManager{sqlDb: db, currentConfig: Config{CurrentHeight: 393}}).migrateDynamicDataToDb(ctx)

	require.ErrorIs(t, err, context.Canceled)
	require.False(t, migrated)
}

// Test flow:
// 1. Give the manager a stored node and cancel the context at the second use of the database, the read of the merged marker, after the ping.
// 2. Check that loading the node config returns the context error and keeps the stored nodes instead of the ones in the file.
func TestLoadNodeConfig_ContextEndingBeforeMergedMarkerIsReadKeepsNodes(t *testing.T) {
	_, sqlitePath, nodeConfigPath := writeLoadFiles(t)
	db := newHookedDb(t, sqlitePath)
	require.NoError(t, db.BootstrapLocal(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const mergedMarkerRead = 2
	db.onNthGetDb(mergedMarkerRead, cancel)
	storedNodes := []InferenceNodeConfig{{Id: "stored-node"}}
	manager := &ConfigManager{sqlDb: db, currentConfig: Config{Nodes: storedNodes}}

	err := manager.LoadNodeConfig(ctx, nodeConfigPath)

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, storedNodes, manager.currentConfig.Nodes)
}
