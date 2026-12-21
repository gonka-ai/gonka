package accounting

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

// Test flow:
//  1. Create an accounting database with the current schema version and an obsolete required protocol column.
//  2. Open it through the store and save a new accounting book.
//  3. Reload the book and verify the incompatible cache was rebuilt into a writable schema.
func TestStoreDiscardsTheUnreleasedProtocolColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounting.db")
	db, err := sql.Open("sqlite", path+connectionPragmas)
	require.NoError(t, err)
	obsolete := strings.Replace(schema, "CREATE TABLE IF NOT EXISTS accounting_escrows (", "CREATE TABLE IF NOT EXISTS accounting_escrows (protocol_version TEXT NOT NULL,", 1)
	_, err = db.Exec(obsolete)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO accounting_meta (key, value) VALUES (?, ?)`, metaSchemaVersion, strconv.Itoa(SchemaVersion))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, err := OpenStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.Save(context.Background(), newTestBook(t, 1)))
	snapshot, err := store.Load(context.Background())
	require.NoError(t, err)
	require.Len(t, snapshot.Escrows, 1)
}

// Test flow:
//  1. Save a current accounting ledger through a driver that can fail individual schema reads.
//  2. Fail the version, obsolete-column and required-column probes in turn.
//  3. Verify schema inspection returns the original error and preserves the saved ledger.
func TestSchemaReadErrorsPreserveTheLedger(t *testing.T) {
	for _, testCase := range []string{"sqlite_schema", "SELECT value", "protocol_version", "finalize_nonce", "accounting_counters", "accounting_nonces"} {
		t.Run(testCase, func(t *testing.T) {
			failure := errors.New("schema read unavailable")
			fault := &schemaReadFault{probe: testCase, err: failure}
			name := t.TempDir()
			sql.Register(name, fault)
			db, err := sql.Open(name, filepath.Join(t.TempDir(), "accounting.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = db.Exec(schema)
			require.NoError(t, err)
			_, err = db.Exec(`INSERT INTO accounting_meta VALUES (?, ?)`, metaSchemaVersion, strconv.Itoa(SchemaVersion))
			require.NoError(t, err)
			_, err = db.Exec(`INSERT INTO accounting_meta VALUES ('preserved', 'ledger')`)
			require.NoError(t, err)
			fault.enabled = true
			require.ErrorIs(t, discardOutdatedSchema(db), failure)
			fault.enabled = false
			var value string
			require.NoError(t, db.QueryRow(`SELECT value FROM accounting_meta WHERE key = 'preserved'`).Scan(&value))
			require.Equal(t, "ledger", value)
		})
	}
}

type schemaReadFault struct {
	probe   string
	err     error
	enabled bool
}

func (f *schemaReadFault) Open(name string) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return &schemaFaultConn{Conn: conn, fault: f}, nil
}

type schemaFaultConn struct {
	driver.Conn
	fault *schemaReadFault
}

func (c *schemaFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.fault.enabled && strings.Contains(query, c.fault.probe) {
		return nil, c.fault.err
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c *schemaFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.fault.enabled && strings.Contains(query, c.fault.probe) {
		return nil, c.fault.err
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}
