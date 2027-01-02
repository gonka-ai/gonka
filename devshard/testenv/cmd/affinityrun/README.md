# affinityrun

Starts a GPU-free local stack (mock chain, five mock hosts with prefix caches, the gateway) as native processes and measures session affinity under multi-turn load. `scripts/run-affinity-local.sh`, described in [the testenv README](../../README.md#gateway-affinity-on-mock-hosts-native-no-docker), builds the binaries and runs the whole matrix.

## Flags

`-bin` (the built binaries) and `-out` (the run's directory) are required for a run. `-config` picks the gateway's affinity setting and `-scenario` the hosts and load it is measured under; `-h` lists both, and `spec.go` defines them. The same `-seed` gives the same prompts. A scenario that sets `Sessions` or `CacheTokens` to 0 keeps the default. `-duration` overrides the scenario's. `-aggregate DIR` turns a directory of runs into tables instead of running. Config `B0` runs a `gateway-pr34` binary from `-bin`; every other config runs `gateway`.

## A run

- The chain's keys and seed come from `gencompose`; each participant then gets its own loopback port and the escrow groups are laid out. In a group the big host holds four slots and has four times the workers and cache.
- Every run first removes the host, gateway and keyring state an earlier run left in its directory, so a fresh chain never meets old databases.
- A small proxy stands in for versiond's route: the gateway calls `/devshard/<version>/...`, and a bare `devshardd` serves the same routes without that prefix.
- One warm-up request, on the first escrow's model, is retried until it is served before the load starts.
- Each conversation's prompt grows every turn by the new user message and the reply before it.
- Every process is stopped newest first: `SIGTERM` to its process group, then a kill after a grace. Every poll and scrape is bounded, and a readiness failure names the process that exited.

## Results

Each run writes `result.json`, `turns.json`, one `requests-h<i>.jsonl` per host and one log per process into `-out`.

- The hit rate and the landing share come from the mock hosts' own counters and request logs, not from the gateway.
- The landing share compares, per conversation, the host of each turn with the host of the turn before it; a turn executed twice counts once, at its first execution.
- Results are split between conversations that send `prompt_cache_key` and conversations that do not.
- The ledger totals sum `chain_cost`, `reserved_cost` and `assigned_nonces` over the epoch summaries the ledger serves.
- `-aggregate` prints one table per scenario: a column per gateway config and a row per metric, each cell the mean over the seeds with the minimum and maximum beside it. It recomputes the fields derived from the saved turns and request logs with the current code, so runs made by an earlier build read alike.
- Config `B`, the three bounds at their largest accepted values, is the closest this build gets to a gateway without bounds.
