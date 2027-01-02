# Memory snapshot

`devshardd` records what its memory is doing once at startup and then every 10 minutes. The job copies counters Go already keeps and reads map lengths. It does not walk the heap and it does not write a dump file.

A full heap dump (`runtime/debug.WriteHeapDump`) is not used. That call stops every goroutine for the whole walk and writes a file about as large as the live heap.

## What a sample costs

For a few milliseconds Go pauses the process to copy the runtime counters and the sampled heap profile. That pause does not grow with the size of the heap. The profile is one sample per 512 KiB allocated, so the copy is a table of stacks, not the objects.

After the pause, each loaded escrow is locked only long enough to read `len` of its maps, one escrow at a time. A request already inside a model call is not interrupted. A request that needs the host lock waits for that length read.

## What is read

Byte totals come from `runtime/metrics`, which sums counters the runtime already keeps and does not stop the world; bytes still in a processor's cache may be missing. The field names follow the `MemStats` names the log already used. The heap top is a sample of about one allocation per 512 KiB, ranked by allocating stack, so in-use bytes are estimates and a stack of small objects can be missing. The per-process counts are map lengths only. Serving a scrape returns the latest stored snapshot and never takes a new one. Refused-timeout request bodies are counted per snapshot interval and cleared when read; one in flight can be split across two intervals.

An inventory must encode as a JSON object, because `Snapshot.MarshalJSON` merges it into the top level of the snapshot. In a request window `min` stays 0 until the first record; a body is never zero bytes, so 0 means nothing was recorded.

## Log lines

Both lines are info level.

`memory snapshot` is one line:

| Field | Meaning |
|---|---|
| `heap_alloc` | Bytes of live Go objects |
| `heap_inuse` | Heap spans Go is still using |
| `heap_idle` | Heap spans Go is holding but not using |
| `heap_released` | Idle heap already returned to the OS |
| `heap_objects` | Number of live Go objects |
| `stack_inuse` | Bytes in goroutine stacks |
| `sys` | Total bytes the Go runtime has obtained from the OS |
| `goroutines` | Number of goroutines |
| `num_gc` | Completed garbage collections |
| `sessions` | Escrows loaded in this process |
| `live_inferences` | Records in the live inference maps |
| `sealed_inferences` | Records folded into the sealed accumulator |
| `mempool` | Transactions waiting in host mempools |
| `executing` | Inferences claimed for execution |
| `validating` | Inferences claimed for validation |
| `fattest_escrow` | Escrow id with the most live inferences |
| `fattest_live` | That escrow's live count |

The session fields are counts, not bytes.

`memory heap` is up to 12 lines, largest first:

| Field | Meaning |
|---|---|
| `rank` | 1 is the largest stack |
| `inuse_bytes` | Sampled bytes still live on that stack |
| `inuse_objects` | Sampled objects still live on that stack |
| `stack` | Up to 8 functions, separated by `;` |

`inuse_bytes` is an estimate. A stack of small objects can be missing. The session counts are exact.

## Endpoints

`GET /metrics` on the child carries the session counts as gauges, updated when a snapshot is taken:

- `devshard_memory_sessions`
- `devshard_memory_live_inferences`
- `devshard_memory_sealed_inferences`
- `devshard_memory_mempool_entries`
- `devshard_memory_executing`
- `devshard_memory_validating`
- `devshard_memory_fattest_live_inferences{escrow_id="..."}`

Heap byte totals are already on this scrape as the standard Go collectors (`go_memstats_heap_inuse_bytes`, `go_memstats_heap_alloc_bytes`, `go_memstats_heap_released_bytes`, `go_memstats_heap_objects`, `go_memstats_stack_inuse_bytes`, `go_goroutines`). The stack list is not a metric: each stack would be a new series.

`GET /stats/memory` returns the latest snapshot as JSON, including the 12 stacks. The handler serves the stored snapshot. A scrape does not take a new one, so it does not pause the process.

`versiond` already forwards `/metrics` and every `/stats/` path to the primary child, with no version prefix. No `versiond` change is required. An older version running beside the primary is not included.

## Gateway process

`devshardctl` records the same two lines, `memory snapshot` and `memory heap`, on the same 10 minute interval. Both binaries use `devshard/memwatch` for the process counters and the heap stacks. The lines are told apart by which container logged them.

The gateway's own counts replace the host's session counts. They are lengths, not bytes:

| Field | Meaning |
|---|---|
| `runtimes` | Escrows loaded in this process |
| `live_inferences` | Records in the live inference maps, summed |
| `sealed_inferences` | Records folded into the sealed accumulator, summed |
| `retained_diffs` | Diffs held in `sess.diffs`, summed. A session with a store keeps at most 256 |
| `pending_txs` | Transactions waiting for the next diff, summed |
| `signature_nonces` | Nonces with signatures held in memory, summed |
| `nonce_states` | Protocol outcomes held in memory, summed |
| `applied_tx_keys` | Transaction keys already in a diff, summed |
| `pending_tx_keys` | Transaction keys waiting for the next diff, summed |
| `hosts_catching_up` | Hosts with a chunked catch-up running, summed |
| `active_user_requests` | Chat requests in flight, summed |
| `pending_race_cleanup` | Background race cleanups still in flight, summed |
| `timeout_vote_posts` | Timeout vote posts in flight in this process |
| `fattest_escrow` | Escrow id with the most live inferences |
| `fattest_live` | That escrow's live count |

`GET /v1/debug/memory` returns the latest snapshot as JSON, including the 12 stacks. It is admin-gated with the other `/v1/debug/` routes. The handler serves the stored snapshot and does not take a new one.

`GET /v1/debug/memstats` is unchanged. It reads the same counters through `memwatch.ReadProcess` and adds `loaded_runtimes` and `num_goroutine`.

## What the gateway scrapes

The gateway does not scrape its hosts. Its `/metrics` are counters the gateway process records itself (attempts, timeouts, stream gaps).

`versiond` is the process that starts `devshardd`. Prometheus scrapes `versiond`, and `versiond` reverse-proxies `/metrics` and `/stats/memory` to the primary child when that request arrives. It does not poll the child on its own timer, and it does not scrape the child's admin port for this data. The admin port is used for drain and storage proofs.
