package accounting

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
