# Header-time map and timeout decisions

`devshard/chainoracle/blocks/headertime` holds the process map from block height to header hash and time, and the decisions that read it: whether a timeout is due, and whether a legacy wall-clock decision agrees with the stamp. The design is in [async-header-time-timeout.md](./async-header-time-timeout.md); this document records the rules of the implementation.

## The map

Each entry is a height with its hash, time in milliseconds, writer, epoch and a verified flag. Dummy headers, zero times and empty hashes are ignored.

### Two writers, one hash

When `Observe` or a single-height lookup brings a different hash for a stored height, a non-gateway map replaces a dapi header with a Comet or chain one, while a gateway (`WithGateway`) keeps the first header. The same hash upgrades origin and verified status, except that on a gateway a verified dapi header ranks above a chain one, so a filler read does not relabel it and a later dapi page can mark a Comet-verified tip as dapi (`sameHashRank`).

A different hash from `Observe` or a single-height lookup is counted (`devshard_headertime_hash_conflicts_total`) and logged, as an error on a gateway and a warning elsewhere. `Seed` rejects a mismatch with `ErrHeaderMismatch` without counting it, and catch-up and cache restore do not count one either.

### Host-ack hashes

A hash accepted from a host ack is kept separately from header rows, because an ack carries no time. The first hash at a height wins; a different one, or a polled row that disagrees, is logged after the map lock is released, unless it repeats the last hash warned about at that height. The compose path leaves such an ack out of the diff (`state/anchor.go`).

### Which read to use

| Call | Below the retention floor | On a miss |
| --- | --- | --- |
| `StoredAt` | not found | returns not found, never asks the filler |
| `StoredHash` | not found | never asks the filler |
| `DecisionAt` | returns a row remembered by a fetch or `Seed` | never asks the filler |
| single-height lookup | answers the caller without storing it in the map | asks the filler and waits 250ms |

Keep: seal, drain and timeout decisions read `DecisionAt`, so a height the floor has dropped can still be decided once it was fetched. `EnsureHeights` and `EnsureFrom` start work and return at once.

### Retention

Entries below the floor (the first height of epoch `current - 1`; epochs 0 and 1 or an unknown previous start keep everything) are dropped, with a hard cap of 200 000 entries. The floor function runs on writes only, never on lookups, and may call `HighWater` and `BlockInterval`, so it must be called without the map lock held. Readers use the cached floor. Comet and catch-up rows carry epoch 0 and are ignored when the floor is derived from stored epochs. Over the cap, rows below the contiguous run go first. A filler result for a height the cap drops before the caller reads it is still returned to that caller.

### Watch

`Watch` callbacks run after a header time is stored, outside the map lock. Keep it so: a callback reads the map.

## Filling

### The filler's deadline

`OracleFiller.FillBatch` replaces the deadline `Source.readBatch` passes (four times the fetch timeout) with its own: `context.WithoutCancel`, then `DefaultBatchTimeout` (20s). `WithFetchTimeout` therefore does not change this filler's batch deadline. Keep a bound on whichever deadline applies: only one catch-up job runs at a time, so a hung RPC would stall every later one.

Test (`Source`'s own batch deadline, with a fake filler): `TestSourceCatchUpBatchTimeoutLetsTheNextJobRun`.

### Catch-up order

One catch-up job runs at a time. It reads missing heights in batches of up to 20 and stores each batch in one apply. Gaps below the contiguous run fill from high to low, so the first applied batch already extends the run; holes above it fill from low to high. A job that leaves its span incomplete goes to the back of the queue, behind work that can still be stored, and is dropped after the third attempt. With no tip yet, `EnsureFrom` remembers the height until the first stored header sets one.

Keep: eviction runs after the run has walked through a whole applied batch, so a height is not dropped while its neighbours are not yet connected. The catch floor moves when a job connects to it, not when its anchor height is stored.

### HighWater and BlockInterval

`HighWater` is the top of the contiguous run, so a height stored above a hole does not move it. `BlockInterval` is the median of up to 20 consecutive gaps below the newest height; the configured default (1s) applies while fewer than 20 heights are stored, there is no such gap, or the median is zero.

### Persistence

The map can persist to disk in a cache chosen by `DEVSHARD_STORAGE_MODE`: local SQLite (`headertime.sqlite`), or Postgres in `hybrid` and `postgres` modes, which need `PGHOST` (`auto`, the default, picks `hybrid` when it is set). Opening the Postgres cache copies the rows of an existing SQLite file into it.

## Timeout decision

`Decide` is a pure function of a clock reading, a header time and an interval (refusal or execution). It must not read the map or call out. The comparison is strict: a clock exactly at `time + interval` is not due.

| Outcome | Caller | Meaning |
| --- | --- | --- |
| due | both | the interval has passed |
| not yet | gateway | time is known, not due; the remainder may exceed 60s |
| schedule | verifier | time is known, less than `AnswerWait` (60s) remains |
| ignore | verifier | at least `AnswerWait` remains: do not sign, do not hold the request |
| missing | gateway | no header time |
| waiting | verifier | no header time and waited less than `AnswerWait` |
| feed behind | verifier | no header time after `AnswerWait` |

`AnswerWait` is the verifier's only 60-second bound and callers do not pass their own. It does not bound the gateway, which waits as long as the header time takes to be due. The remaining time saturates instead of overflowing for a header time far in the future.

## Active clock

`Due` is the active timeout clock. It does not read the map, sleep or call the network.

Legacy mode is due at `wall anchor + interval + extra`, where extra is the gateway's timeout buffer (plus sweep grace for the sweep) and the verifier adds none. `Wall`, when set, carries the anchor with sub-seconds and `time.Unix(0, 0)` then means the epoch. A `WallAnchor` of zero with no `Wall` means the caller has no instant, and the check is unarmed.

Keep: an unarmed `Due` returns the zero time, which is in year 1 and looks long past, so callers check `armed` before comparing.

Header mode follows `Decide` with no extra: a due stamp is placed 1ms in the past and a missing one stays `FeedPoll` (250ms) ahead, so the gateway wakes and reads the map again. A past wall anchor does not open it.

Tests: `TestDue_LegacyZeroAnchorIsUnarmed`.

## Legacy shadow

While legacy is active, the stamp is evaluated as a shadow with the same offset from its anchor as the wall deadline, so the buffer drops out of the comparison. `CompareLegacyShadow` is the only such comparison and both sides call it. The gateway compares once the wall deadline has passed; the verifier records a disagreement even while the wall deadline is ahead. Each side records at most once per nonce and kind.

Deadlines within `LegacyShadowEpsilon` (5s, the default gateway buffer) agree. A missing stamp is not a mismatch: it is logged once the wall deadline has passed and does not move the counter. `stamp_early`, `stamp_late` and `both_due` are mismatches. The gateway and `devshardd` each register the mismatch counter on their own registry, only `RecordClockMismatch` increments it, and `/v1/debug/timeout-clock` serves the last sample recorded in its process.
