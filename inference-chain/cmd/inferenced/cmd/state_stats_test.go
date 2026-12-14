package cmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log"
	"cosmossdk.io/store/metrics"
	"cosmossdk.io/store/rootmulti"
	storetypes "cosmossdk.io/store/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/server"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func runStateStats(t *testing.T, home string, args ...string) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "inferenced", SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().String(flags.FlagHome, "", "node home")
	root.AddCommand(StateStatsCommand())
	serverCtx := server.NewDefaultContext()
	serverCtx.Config.SetRoot(home)
	serverCtx.Viper.Set(flags.FlagHome, home)
	serverCtx.Viper.SetDefault(server.FlagPruning, "default")
	root.SetArgs(append([]string{"state-stats", "--home", home}, args...))
	var out bytes.Buffer
	root.SetOut(&out)
	var err error
	require.NotPanics(t, func() {
		err = root.ExecuteContext(context.WithValue(context.Background(), server.ServerContextKey, serverCtx))
	})
	return out.String(), err
}

func stateStatsDBContents(t *testing.T, db dbm.DB) map[string][]byte {
	t.Helper()
	contents := make(map[string][]byte)
	it, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	for ; it.Valid(); it.Next() {
		contents[string(it.Key())] = bytes.Clone(it.Value())
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	return contents
}

func TestStateStatsCommandReadsCommittedHeightsWithoutWriting(t *testing.T) {
	// The Pebble writer owns a process-scoped file lock. Exercise the CLI as a
	// separate process when verifying exclusion against a live database.
	if home := os.Getenv("GONKA_STATE_STATS_TEST_ACTIVE_PEBBLE"); home != "" {
		_, err := runStateStats(t, home, "--app-db-backend", string(dbm.PebbleDBBackend))
		require.Error(t, err)
		return
	}
	for _, backend := range []dbm.BackendType{dbm.GoLevelDBBackend, dbm.PebbleDBBackend} {
		t.Run(string(backend), func(t *testing.T) { testStateStatsSnapshot(t, backend) })
	}
}

func testStateStatsSnapshot(t *testing.T, backend dbm.BackendType) {
	t.Helper()
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	db, err := dbm.NewDB("application", backend, dataDir)
	require.NoError(t, err)
	cms := rootmulti.NewStore(db, log.NewNopLogger(), metrics.NewNoOpMetrics())
	cms.SetIAVLDisableFastNode(true)
	key := storetypes.NewKVStoreKey(inferencetypes.StoreKey)
	cms.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
	require.NoError(t, cms.LoadLatestVersion())
	store := cms.GetKVStore(key)
	store.Set(inferencetypes.ParamsKey, []byte("old"))
	require.Equal(t, int64(1), cms.Commit().Version)
	store.Set(inferencetypes.ParamsKey, []byte("latest"))
	require.Equal(t, int64(2), cms.Commit().Version)
	before := stateStatsDBContents(t, db)
	var backendArgs []string
	if backend == dbm.PebbleDBBackend {
		backendArgs = []string{"--app-db-backend", string(backend)}
		writerCheck := exec.Command(os.Args[0], "-test.run=^TestStateStatsCommandReadsCommittedHeightsWithoutWriting$")
		writerCheck.Env = append(os.Environ(), "GONKA_STATE_STATS_TEST_ACTIVE_PEBBLE="+home)
		output, err := writerCheck.CombinedOutput()
		require.NoError(t, err, "%s", output)

		t.Run("checkpoint", func(t *testing.T) {
			copyHome := t.TempDir()
			checkpoint := filepath.Join(copyHome, "data", "application.db")
			require.NoError(t, db.(*dbm.PebbleDB).DB().Checkpoint(checkpoint))
			lock := filepath.Join(checkpoint, "LOCK")
			require.NoFileExists(t, lock)
			out, err := runStateStats(t, copyHome, backendArgs...)
			require.NoError(t, err)
			require.Regexp(t, `(?m)^Params\s+-\s+1\s+11\s+6\s+17 B\s*$`, out)
			require.NoFileExists(t, lock)

			reader, err := openStateStatsDB(filepath.Dir(checkpoint), backend)
			require.NoError(t, err)
			// A writer that opened the checkpoint during inspection leaves a LOCK.
			require.NoError(t, os.WriteFile(lock, nil, 0644))
			require.Error(t, reader.Close())
		})
	}
	require.NoError(t, db.Close())
	lock := filepath.Join(dataDir, "application.db", "LOCK")
	stamp := time.Unix(946684800, 0)
	require.NoError(t, os.Chtimes(lock, stamp, stamp))
	require.NoError(t, os.Chmod(lock, 0444))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--height", "1"}, `(?m)^Params\s+-\s+1\s+11\s+3\s+14 B\s*$`},
		{nil, `(?m)^Params\s+-\s+1\s+11\s+6\s+17 B\s*$`},
	} {
		out, err := runStateStats(t, home, append(backendArgs, tc.args...)...)
		require.NoError(t, err)
		require.Regexp(t, tc.want, out)
	}
	_, err = runStateStats(t, home, append(backendArgs, "--height", "3")...)
	require.Error(t, err)
	require.NoDirExists(t, filepath.Join(home, "config"))
	info, err := os.Stat(lock)
	require.NoError(t, err)
	require.True(t, stamp.Equal(info.ModTime()), "scan modified LOCK")
	require.NoError(t, os.Chmod(lock, 0644))
	db, err = dbm.NewDB("application", backend, dataDir)
	require.NoError(t, err)
	defer db.Close()
	require.Equal(t, before, stateStatsDBContents(t, db))
}

func TestStateStatsCommandRejectsMissingOrUncommittedDatabase(t *testing.T) {
	home := t.TempDir()
	_, err := runStateStats(t, home)
	require.Error(t, err)
	dataDir := filepath.Join(home, "data")
	require.NoDirExists(t, filepath.Join(dataDir, "application.db"))
	db, err := dbm.NewDB("application", dbm.GoLevelDBBackend, dataDir)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	out, err := runStateStats(t, home)
	require.Error(t, err)
	require.NotContains(t, out, "TOTAL")
}

func TestAddInferenceKey(t *testing.T) {
	buckets := map[string]*prefixStat{}
	catalog := inferencetypes.StatePrefixCatalog()

	participantKey := append([]byte(inferencetypes.ParticipantsPrefix), []byte("address")...)
	addInferenceKey(buckets, catalog, participantKey, int64(len(participantKey)), 20)
	addInferenceKey(buckets, catalog, []byte("TrainingTask/sync/1/value"), 25, 10)
	addInferenceKey(buckets, catalog, []byte{0xff, 0x01}, 2, 3)

	require.Equal(t, int64(1), buckets["Participants"].count)
	require.False(t, buckets["Participants"].legacy)
	require.Equal(t, int64(1), buckets["TrainingTaskSync"].count)
	require.True(t, buckets["TrainingTaskSync"].legacy)
	require.Equal(t, int64(1), buckets["<unmatched:0xff>"].count)
	require.True(t, buckets["<unmatched:0xff>"].unmatched)
}

func TestStateStatsStableTopForEqualSizes(t *testing.T) {
	first := prefixStat{name: "Inferences", keyBytes: 2, valBytes: 8}
	second := prefixStat{name: "Models", keyBytes: 1, valBytes: 9}
	small := prefixStat{name: "ActiveParticipants", keyBytes: 1, valBytes: 1}
	for _, stats := range [][]prefixStat{{second, small, first}, {first, second, small}} {
		sortStatsBySize(stats)
		require.Equal(t, []prefixStat{first, second, small}, stats)
		var out bytes.Buffer
		printInferenceBreakdown(&out, stats, 1, false)
		require.Contains(t, out.String(), first.name)
		require.NotContains(t, out.String(), second.name)
	}
}

func TestPrintInferenceBreakdownFiltersBeforeTopLimit(t *testing.T) {
	stats := []prefixStat{
		{name: "large-live", count: 1, valBytes: 100},
		{name: "large-legacy", legacy: true, count: 2, valBytes: 80},
		{name: "small-legacy", legacy: true, count: 3, valBytes: 20},
	}

	var out bytes.Buffer
	printInferenceBreakdown(&out, stats, 1, true)

	text := out.String()
	require.Contains(t, text, "large-legacy")
	require.NotContains(t, text, "large-live")
	require.NotContains(t, text, "small-legacy")
	require.Equal(t, 1, strings.Count(text, "yes"))
}

func TestHumanizeBytes(t *testing.T) {
	require.Equal(t, "0 B", humanizeBytes(0))
	require.Equal(t, "1023 B", humanizeBytes(1023))
	require.Equal(t, "1.0 KiB", humanizeBytes(1024))
	require.Equal(t, "1.5 MiB", humanizeBytes(1536*1024))
}
