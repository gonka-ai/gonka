# Inspecting committed state size (`inferenced state-stats`)

`state-stats` is an offline analysis command that answers two questions about a
node's committed state:

1. Which module store has the largest total key and value size?
2. Which inference prefixes account for the most bytes, and which are legacy
   cleanup candidates?

It was added for issue #1223 ("clean up the state") so we can drive cleanup
decisions from measured data instead of guessing.

## How it works

The command opens the node's `application.db` directly, loads the latest
committed height (or `--height`), and iterates every committed KV store,
summing key and value bytes. For the `inference` store it additionally
attributes every key to a named prefix using
`x/inference/types.StatePrefixCatalog`, and flags prefixes marked `legacy`.

Stop the node or use a consistent copy of its complete `data/application.db`
directory beneath the supplied home. Include the `LOCK` file in a GoLevelDB copy. Native
Pebble checkpoints can be read directly. The command reads
committed IAVL trees directly, including at historical heights, without
building a fast-node index. The reported bytes measure one height's logical
keys and values. Database files also contain indexes, retained versions,
and storage-engine overhead.

The command reads the database backend from `app-db-backend` in
`config/app.toml`, falling back to `db_backend` in `config/config.toml` and
then to `goleveldb`. For a data-only copy using another backend, set
`--app-db-backend` explicitly.

## Usage

```bash
# Stop the node first, then:
inferenced state-stats --home /path/to/node/home

# Inspect a retained committed height:
inferenced state-stats --home /path/to/node/home --height 1234567

# Only the 20 largest inference prefixes:
inferenced state-stats --home /path/to/node/home --top 20

# Only legacy (cleanup-candidate) inference prefixes:
inferenced state-stats --home /path/to/node/home --legacy-only
```

## Output

Two tables:

- **Per-store summary** — every module KV store with key count, key bytes,
  value bytes, and a humanized total, sorted largest first, plus a grand total.
- **Inference prefix breakdown** — every inference prefix with a `LEGACY`
  column (`yes` = cleanup candidate, `?` = key not recognized by the catalog),
  sorted largest first.

A non-empty `<unmatched:0xNN>` row means a key prefix is not yet in the
catalog; add it to `StatePrefixCatalog` so the attribution stays complete.

## Relationship to existing cleanup

The v0.2.11 handler migrated the `EpochGroupValidations` aggregate map.
The v0.2.12 handler cleared `TopMiner`, training state and legacy PoC v2 data.
The additional `TrainingTask/kvRecord/value/` cleanup only applies to chains
that still have to run v0.2.12. Mainnet has already executed both handlers,
so this change leaves existing mainnet state untouched. Run
`state-stats --legacy-only` on a snapshot to check for remaining data.

Use the full breakdown to see data targeted by the separate gradual pruning
PRs, including the older developer statistics in #1793. The five-epoch window
in #1499 covers reward claims. Once older validation details are pruned, they
will also disappear from list queries and individual lookups at the latest
height.
