package apiconfig

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// hookedDb is a real SQLite database with a hook for interrupting the config load.
type hookedDb struct {
	*SqliteDb
	onGetDb func()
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

func (d *hookedDb) GetDb() *sql.DB {
	d.onGetDb()
	return d.SqliteDb.GetDb()
}

func newHookedDb(t *testing.T, path string) *hookedDb {
	t.Helper()
	db := &hookedDb{
		SqliteDb: NewSQLiteDb(SqliteConfig{Path: path}),
		onGetDb:  func() {},
	}
	t.Cleanup(func() {
		if handle := db.SqliteDb.GetDb(); handle != nil {
			require.NoError(t, handle.Close())
		}
	})
	return db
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
