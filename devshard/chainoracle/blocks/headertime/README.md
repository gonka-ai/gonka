# headertime

The process map from block height to header hash and time, and the decisions that read it: whether a timeout is due and whether a legacy wall-clock decision agrees with the stamp.

## The map

Each entry is a height with its hash, time in milliseconds, writer, epoch and a verified flag. Dummy headers, zero times and empty hashes are ignored. When `Observe` or a single-height lookup brings a different hash for a stored height, a non-gateway map replaces a dapi header with a Comet or chain one, while a gateway keeps the first header. The same hash upgrades origin and verified status, except that on a gateway a verified dapi header ranks above a chain one, so a filler read does not relabel it.

A different hash from `Observe` or a single-height lookup is counted (`devshard_headertime_hash_conflicts_total`) and logged, as an error on a gateway and a warning elsewhere. `Seed` rejects a mismatch with `ErrHeaderMismatch` without counting it, and catch-up and cache restore do not count one either.

A hash reported by a host ack is kept separately, because an ack carries no time, and a disagreement with it or with the stored header is logged. The compose path leaves an ack that disagrees with the stored header or an earlier ack out of the diff (`state/anchor.go`).

Retention drops entries below a floor (the first height of the previous epoch; epochs 0 and 1 or an unknown start keep everything) with a hard cap of 200 000 entries. A lookup below the floor is answered to its caller but not stored in the map. `Seed` and single-height lookups also keep their answer for `DecisionAt`.

## Filling

A lookup miss asks the filler and waits 250ms. One catch-up job runs at a time: it reads missing heights in batches of up to 20 and stores each batch together. Each batch read has a deadline (20s by default). Gaps below the contiguous run fill from high to low so that the first applied batch already extends it; holes above it fill from low to high. A job that leaves its span incomplete goes to the back of the queue and is dropped after the third attempt. `HighWater` is the top of the contiguous run, so a height stored above a hole does not move it. `BlockInterval` is the median of up to 20 consecutive gaps below the newest height; the configured default (1s) applies while fewer than 20 heights are stored or there is no such gap.

The map can persist to disk in a cache chosen by `DEVSHARD_STORAGE_MODE`: local SQLite (`headertime.sqlite`), or Postgres in `hybrid` and `postgres` modes, which need `PGHOST` (`auto`, the default, picks `hybrid` when it is set). Opening the Postgres cache copies the rows of an existing SQLite file into it.

## Timeout decision

`Decide` is a pure function of a clock reading, a header time and an interval (refusal or execution). The comparison is strict: a clock exactly at `time + interval` is not due.

| Outcome | Caller | Meaning |
| ------- | ------ | ------- |
| due | both | the interval has passed |
| not yet | gateway | time is known, not due; the remainder may exceed 60s |
| schedule | verifier | time is known, less than `AnswerWait` (60s) remains |
| ignore | verifier | at least `AnswerWait` remains: do not sign, do not hold the request |
| missing | gateway | no header time |
| waiting | verifier | no header time and waited less than `AnswerWait` |
| feed behind | verifier | no header time after `AnswerWait` |

`AnswerWait` does not bound the gateway: it waits as long as the header time takes to be due. The remaining time saturates instead of overflowing for a header time far in the future.

## Active clock

A timeout check runs in one of two modes. Legacy: due at `wall anchor + interval + extra`, where extra is the gateway's timeout buffer and the verifier adds none. With no anchor the check is unarmed, which is not the Unix epoch. An unarmed `Due` returns the zero time, which looks long past, so callers check `armed` first. Header mode: follows `Decide` with no extra, placing a due stamp just in the past and keeping a missing one `FeedPoll` (250ms) ahead so the gateway reads the map again; a past wall anchor does not open it. `Due` itself never sleeps or calls the network.

## Legacy shadow

While legacy is active, the stamp is evaluated as a shadow with the same offset from its anchor as the wall deadline, so the buffer drops out of the comparison. The gateway compares once the wall deadline has passed; the verifier records a disagreement even while the wall deadline is ahead. Each side records at most once per nonce and kind. Deadlines within `LegacyShadowEpsilon` (5s, the default gateway buffer) agree. A missing stamp is not a mismatch: it is logged once the wall deadline has passed, at most once per nonce and kind, and does not move the counter. `stamp_early`, `stamp_late` and `both_due` are mismatches. The gateway and `devshardd` each register the mismatch counter on their own registry, and the gateway's `/v1/debug/timeout-clock` also serves the last sample recorded in its process.
