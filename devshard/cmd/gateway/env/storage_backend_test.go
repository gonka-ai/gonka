package env

import (
	"os"
	"slices"
	"strings"
	"testing"

	"common/storage/mode"
	"common/storage/pgtimeouts"
)

// Test flow:
//  1. Resolve the backend with the mode unset, then with sqlite.
//  2. Assert both are SQLite, so an existing deployment keeps its store.
func TestStorageBackendDefaultsToSQLite(t *testing.T) {
	for _, value := range []string{"", "sqlite"} {
		t.Setenv(mode.EnvStorageMode, value)
		backend, err := ResolveStorageBackend()
		if err != nil || backend.Mode != mode.SQLite {
			t.Fatalf("ResolveStorageBackend() with %q = %+v, %v; want sqlite", value, backend, err)
		}
	}
}

// Test flow:
//  1. Resolve the backend with the mode set to hybrid, auto and an unknown word.
//  2. Assert each is refused with an error naming the variable.
func TestStorageBackendRefusesEveryModeButSQLiteAndPostgres(t *testing.T) {
	for _, value := range []string{"hybrid", "auto", "mysql"} {
		t.Setenv(mode.EnvStorageMode, value)
		if _, err := ResolveStorageBackend(); err == nil || !strings.Contains(err.Error(), mode.EnvStorageMode) {
			t.Fatalf("ResolveStorageBackend() with %q = %v, want an error naming %s", value, err, mode.EnvStorageMode)
		}
	}
}

// Test flow:
//  1. Select postgres and leave out, in turn, the instance id and the host.
//  2. Assert each is an error naming the missing variable.
//  3. Set both and assert the backend carries the instance id.
func TestStorageBackendPostgresNeedsAnInstanceIDAndAHost(t *testing.T) {
	t.Setenv(mode.EnvStorageMode, "postgres")
	t.Setenv("PGSSLMODE", "")
	t.Setenv(InstanceIDVariable, "")
	t.Setenv("PGHOST", "localhost")
	if _, err := ResolveStorageBackend(); err == nil || !strings.Contains(err.Error(), InstanceIDVariable) {
		t.Fatalf("without an instance id: %v, want an error naming %s", err, InstanceIDVariable)
	}
	t.Setenv(InstanceIDVariable, "gw-1")
	t.Setenv("PGHOST", "")
	if _, err := ResolveStorageBackend(); err == nil || !strings.Contains(err.Error(), "PGHOST") {
		t.Fatalf("without a host: %v, want an error naming PGHOST", err)
	}
	t.Setenv("PGHOST", "localhost")
	backend, err := ResolveStorageBackend()
	if err != nil || backend.Mode != mode.Postgres || backend.InstanceID != "gw-1" {
		t.Fatalf("ResolveStorageBackend() = %+v, %v; want postgres with instance gw-1", backend, err)
	}
}

// Test flow:
//  1. Set two Postgres variables, leaving the rest unset.
//  2. Assert exactly those two are reported, so an operator who set them while the store is SQLite is told they have no effect.
func TestIgnoredPostgresVariablesAreReported(t *testing.T) {
	unsetPostgresVariables(t)
	t.Setenv("PGHOST", "db")
	t.Setenv("PGUSER", "gateway")
	if got := IgnoredPostgresVariables(); !slices.Equal(got, []string{"PGHOST", "PGUSER"}) {
		t.Fatalf("IgnoredPostgresVariables() = %v, want [PGHOST PGUSER]", got)
	}
}

// Test flow:
//  1. Set, one at a time with the others unset, each variable the Postgres store would read: the 20 pgx reads in pgconn's parseEnvSettings at the version in devshard/go.mod, and the three it reads through common/storage, PG_CONNECT_TIMEOUT, PG_OPERATION_TIMEOUT and PG_POOL_MAX_CONNS.
//  2. Assert it is the one variable reported, since in SQLite mode none of them has an effect.
func TestEveryPostgresVariableTheStoreReadsIsReported(t *testing.T) {
	testCases := []string{
		"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE", "PGAPPNAME", "PGCONNECT_TIMEOUT",
		"PGSSLMODE", "PGSSLKEY", "PGSSLCERT", "PGSSLSNI", "PGSSLROOTCERT", "PGSSLPASSWORD", "PGSSLNEGOTIATION",
		"PGTARGETSESSIONATTRS", "PGSERVICE", "PGSERVICEFILE", "PGTZ", "PGOPTIONS",
		pgtimeouts.EnvConnectTimeout, pgtimeouts.EnvOperationTimeout, "PG_POOL_MAX_CONNS",
	}
	for _, testCase := range testCases {
		t.Run(testCase, func(t *testing.T) {
			unsetPostgresVariables(t)
			t.Setenv(testCase, "1")
			if got := IgnoredPostgresVariables(); !slices.Equal(got, []string{testCase}) {
				t.Fatalf("IgnoredPostgresVariables() = %v, want [%s]", got, testCase)
			}
		})
	}
}

// Test flow:
//  1. Set PGHOSTADDR, which libpq reads and pgx does not, with every variable the Postgres store would read unset.
//  2. Assert nothing is reported, since the Postgres store would not read it.
func TestAPostgresVariablePgxDoesNotReadIsNotReported(t *testing.T) {
	unsetPostgresVariables(t)
	t.Setenv("PGHOSTADDR", "10.0.0.1")
	if got := IgnoredPostgresVariables(); len(got) != 0 {
		t.Fatalf("IgnoredPostgresVariables() = %v, want []", got)
	}
}

func unsetPostgresVariables(t *testing.T) {
	t.Helper()
	for _, name := range postgresVariables {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
}
