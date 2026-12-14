package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"cosmossdk.io/log"
	"cosmossdk.io/store/metrics"
	"cosmossdk.io/store/rootmulti"
	storetypes "cosmossdk.io/store/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	gogotypes "github.com/cosmos/gogoproto/types"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

const (
	flagStateStatsBackend    = "app-db-backend"
	flagStateStatsHeight     = "height"
	flagStateStatsTop        = "top"
	flagStateStatsLegacyOnly = "legacy-only"
)

// prefixStat accumulates key and value bytes for one logical group of keys.
type prefixStat struct {
	name      string
	legacy    bool
	count     int64
	keyBytes  int64
	valBytes  int64
	unmatched bool
}

func (s prefixStat) total() int64 { return s.keyBytes + s.valBytes }

// StateStatsCommand reports logical key and value sizes at a committed height.
func StateStatsCommand() *cobra.Command {
	var height int64
	var top int
	var legacyOnly bool
	cmd := &cobra.Command{
		Use:   "state-stats",
		Short: "Report per-store and per-prefix committed state size (offline analysis)",
		Long: `Report per-store and per-prefix committed state size.

	Opens the node's application database directly, loads the latest committed
height (or --height), and iterates every module KV store reporting key count
and byte size. For the inference module it additionally attributes each key to
a named prefix and flags legacy prefixes that are cleanup candidates.

Run it against a stopped node or a restored snapshot containing
data/application.db. The command opens the database read-only.`,
		Args: cobra.NoArgs,
		// The normal root hook initializes missing node configuration on disk.
		// This offline command reads an existing database and its optional config.
		PersistentPreRun: func(*cobra.Command, []string) {},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if height < 0 {
				return fmt.Errorf("height must not be negative")
			}
			if top < 0 {
				return fmt.Errorf("top must not be negative")
			}
			dataDir, backend, err := stateStatsDBOptions(cmd)
			if err != nil {
				return err
			}
			storeStats, inferenceStats, err := readStateStats(dataDir, backend, height)
			if err != nil {
				return err
			}
			out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			printStoreSummary(out, storeStats)
			fmt.Fprintln(out)
			printInferenceBreakdown(out, inferenceStats, top, legacyOnly)
			return out.Flush()
		},
	}

	cmd.Flags().String(flagStateStatsBackend, "", "application database backend (default: node configuration, or goleveldb)")
	cmd.Flags().Int64Var(&height, flagStateStatsHeight, 0, "committed height to inspect (default: latest)")
	cmd.Flags().IntVar(&top, flagStateStatsTop, 0, "limit the inference breakdown to the N largest prefixes (default: all)")
	cmd.Flags().BoolVar(&legacyOnly, flagStateStatsLegacyOnly, false, "only show legacy (cleanup-candidate) prefixes in the inference breakdown")
	return cmd
}

// stateStatsDBOptions follows the SDK backend precedence without creating its
// default config, genesis, or snapshot store in a data-only copy.
func stateStatsDBOptions(cmd *cobra.Command) (string, dbm.BackendType, error) {
	cfg := viper.New()
	cfg.SetEnvPrefix(cmd.Root().Name())
	cfg.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	cfg.AutomaticEnv()
	if err := cfg.BindPFlags(cmd.Flags()); err != nil {
		return "", "", err
	}
	home := cfg.GetString(flags.FlagHome)
	for _, name := range []string{"config.toml", "app.toml"} {
		path := filepath.Join(home, "config", name)
		cfg.SetConfigFile(path)
		if err := cfg.MergeInConfig(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("read %s: %w", path, err)
		}
	}
	cfg.SetDefault("db_backend", string(dbm.GoLevelDBBackend))
	backend := cfg.GetString(flagStateStatsBackend)
	if backend == "" {
		backend = cfg.GetString("db_backend")
	}
	return filepath.Join(home, "data"), dbm.BackendType(backend), nil
}

// Close the database before publishing totals. Closing a checkpoint verifies
// that a writer did not open it during the scan.
func readStateStats(dataDir string, backend dbm.BackendType, height int64) (stores, prefixes []prefixStat, err error) {
	db, err := openStateStatsDB(dataDir, backend)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", filepath.Join(dataDir, "application.db"), err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	cms, keys, err := loadStateStatsStores(db, height)
	if err != nil {
		return nil, nil, err
	}
	return collectStateStats(cms, keys)
}

func loadStateStatsStores(db dbm.DB, height int64) (*rootmulti.Store, []storetypes.StoreKey, error) {
	if height == 0 {
		// rootmulti.GetLatestVersion panics on DB and decoding errors.
		raw, err := db.Get([]byte("s/latest"))
		if err != nil {
			return nil, nil, fmt.Errorf("read latest committed height: %w", err)
		}
		if len(raw) == 0 {
			return nil, nil, fmt.Errorf("application database has no committed height")
		}
		if err := gogotypes.StdInt64Unmarshal(&height, raw); err != nil {
			return nil, nil, fmt.Errorf("decode latest committed height: %w", err)
		}
		if height <= 0 {
			return nil, nil, fmt.Errorf("invalid latest committed height %d", height)
		}
	}
	cms := rootmulti.NewStore(db, log.NewNopLogger(), metrics.NewNoOpMetrics())
	info, err := cms.GetCommitInfo(height)
	if err != nil {
		return nil, nil, fmt.Errorf("read commit info for height %d: %w", height, err)
	}

	if info.Version != height || len(info.StoreInfos) == 0 {
		return nil, nil, fmt.Errorf("invalid commit info for height %d", height)
	}

	// Use the store names at the requested height. An app constructed with
	// today's module set need not match an older snapshot.
	keys := make([]storetypes.StoreKey, 0, len(info.StoreInfos))
	for _, store := range info.StoreInfos {
		if store.Name == "" || cms.StoreKeysByName()[store.Name] != nil {
			return nil, nil, fmt.Errorf("invalid store name %q at height %d", store.Name, height)
		}
		key := storetypes.NewKVStoreKey(store.Name)
		cms.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
		keys = append(keys, key)
	}
	// Always walk the committed trees. Loading a historical version with fast
	// nodes enabled can rebuild the latest fast index from historical values.
	cms.SetIAVLDisableFastNode(true)
	cms.SetIAVLSyncPruning(true)
	// A sequential scan visits each node once.
	cms.SetIAVLCacheSize(0)
	if err := cms.LoadVersion(height); err != nil {
		return nil, nil, fmt.Errorf("load height %d: %w", height, err)
	}
	return cms, keys, nil
}

// collectStateStats iterates every committed KV store, returning the per-store
// totals and, for the inference module, the per-prefix breakdown.
func collectStateStats(cms storetypes.MultiStore, keys []storetypes.StoreKey) ([]prefixStat, []prefixStat, error) {
	catalog := inferencetypes.StatePrefixCatalog()
	inferenceBuckets := map[string]*prefixStat{}

	storeStats := make([]prefixStat, 0, len(keys))
	for _, key := range keys {
		if _, ok := key.(*storetypes.KVStoreKey); !ok {
			continue // skip transient and memory stores
		}

		store := cms.GetKVStore(key)
		isInference := key.Name() == inferencetypes.StoreKey

		st := prefixStat{name: key.Name()}
		it := store.Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			k := it.Key()
			vLen := int64(len(it.Value()))
			kLen := int64(len(k))
			st.count++
			st.keyBytes += kLen
			st.valBytes += vLen

			if isInference {
				addInferenceKey(inferenceBuckets, catalog, k, kLen, vLen)
			}
		}
		if err := errors.Join(it.Error(), it.Close()); err != nil {
			return nil, nil, fmt.Errorf("scan store %s: %w", key.Name(), err)
		}
		storeStats = append(storeStats, st)
	}

	sortStatsBySize(storeStats)

	inferenceStats := make([]prefixStat, 0, len(inferenceBuckets))
	for _, v := range inferenceBuckets {
		inferenceStats = append(inferenceStats, *v)
	}
	sortStatsBySize(inferenceStats)

	return storeStats, inferenceStats, nil
}

// Map iteration order varies between scans. Break ties by name so a --top
// cutoff through equally sized prefixes always selects the same entries.
func sortStatsBySize(stats []prefixStat) {
	sort.Slice(stats, func(i, j int) bool {
		a, b := stats[i], stats[j]
		if a.total() == b.total() {
			return a.name < b.name
		}
		return a.total() > b.total()
	})
}

func addInferenceKey(buckets map[string]*prefixStat, catalog []inferencetypes.StatePrefix, key []byte, kLen, vLen int64) {
	match := inferencetypes.MatchStatePrefix(catalog, key)

	var name string
	var legacy, unmatched bool
	if match != nil {
		name, legacy = match.Name, match.Legacy
	} else {
		// Group anything the catalog does not recognise by its leading byte so
		// gaps are visible rather than silently merged.
		name = fmt.Sprintf("<unmatched:0x%02x>", key[0])
		unmatched = true
	}

	b, ok := buckets[name]
	if !ok {
		b = &prefixStat{name: name, legacy: legacy, unmatched: unmatched}
		buckets[name] = b
	}
	b.count++
	b.keyBytes += kLen
	b.valBytes += vLen
}

func printStoreSummary(out io.Writer, stats []prefixStat) {
	fmt.Fprintln(out, "STORE\tKEYS\tKEY_BYTES\tVALUE_BYTES\tTOTAL")
	var totalKeys, totalKeyBytes, totalValBytes int64
	for _, s := range stats {
		totalKeys += s.count
		totalKeyBytes += s.keyBytes
		totalValBytes += s.valBytes
		fmt.Fprintf(out, "%s\t%d\t%d\t%d\t%s\n", s.name, s.count, s.keyBytes, s.valBytes, humanizeBytes(s.total()))
	}
	fmt.Fprintf(out, "TOTAL\t%d\t%d\t%d\t%s\n", totalKeys, totalKeyBytes, totalValBytes, humanizeBytes(totalKeyBytes+totalValBytes))
}

func printInferenceBreakdown(out io.Writer, stats []prefixStat, top int, legacyOnly bool) {
	fmt.Fprintln(out, "INFERENCE PREFIX BREAKDOWN")
	fmt.Fprintln(out, "PREFIX\tLEGACY\tKEYS\tKEY_BYTES\tVALUE_BYTES\tTOTAL")

	shown := 0
	for _, s := range stats {
		if legacyOnly && !s.legacy {
			continue
		}
		if top > 0 && shown >= top {
			break
		}
		legacy := "-"
		if s.legacy {
			legacy = "yes"
		}
		if s.unmatched {
			legacy = "?"
		}
		fmt.Fprintf(out, "%s\t%s\t%d\t%d\t%d\t%s\n", s.name, legacy, s.count, s.keyBytes, s.valBytes, humanizeBytes(s.total()))
		shown++
	}
}

func humanizeBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
