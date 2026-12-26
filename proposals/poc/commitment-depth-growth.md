# Commitment depth growth

SMST depth grows when a nonce crosses the current tree width. A later commitment can therefore have a larger count and a deeper tree. The chain admits a commitment whose depth stays equal or increases, up to 32, while the count must still increase. Each proof must match the exact depth of its commitment.

## Commitment and recovery

Each commitment is `(count, root, depth)`. Depth follows nonce width, including sparse nonces, and cannot be estimated from count. Regular and challenge admission share one builder: depth in `[1, 32]`, depth must not decrease, count must increase. Existing block, model, stage, permission, window, fee, and atomic batch checks stay in place. No new chain protobuf field and no historical state rewrite are required.

DAPI workers and the state endpoint read count, root, and depth together through `GetFlushedSnapshot`. The flushed-root journal persists depth on the existing append and sync. Publication follows artifact persistence and the root record. A failed publication leaves the previous published tuple available, and `Flush` can retry publication without new artifacts. Partial writes are rolled back. Recovery removes a torn trailing record before appending.

A flushed-root journal line whose `depth` does not parse keeps its count and root. Replay verifies the root and recomputes the depth. Recover refuses to open when the count or root on that line is unusable, when the root does not match the artifacts, when a parsed depth is outside `[1, 32]`, or when the artifact data is missing or shorter than a committed count. The same rules apply to the in-memory store and the spilled store. A partial last line with no trailing newline is discarded as an unfinished write.

DAPI replays the files of a store for one caller at a time. ML node batches, commit ticks and proof requests that need the same store wait for that open and share its result, a store or an error. A directory or a file that cannot be opened fails before the replay, so the next call opens the store again. A store that a proof request opened stays open when its stage becomes active. A refused store keeps its error and every caller gets it without waiting. At most once a minute a call starts a retry in the background, so a restored backup or a freed disk is picked up without a restart. A change of the files does not start the retry, because it can be a backup that is still being copied. The other models of the stage keep their stores.

Legacy journal lines without depth recover the depth at the existing flush boundaries. Historical proofs still rebuild from the original starting depth and prefix.

`GET /v1/poc/artifacts/state` reports `count`, `root_hash`, and `tree_depth`. A missing or inconsistent published snapshot returns HTTP 500.

## Early checkpoints

SQLite stores a nullable `early_tree_depth`. `NULL` means the depth is unknown. A fresh capture saves the chain commitment's raw depth, including a value outside `[1, 32]`. That participant is classified invalid and abstains; the other participants keep the guard. Preparation backfills only missing depths, from the original checkpoint height, after checking participant, model, count, and root. A persisted invalid depth is not replaced.

Early inclusion proofs are verified at the early commitment's depth. Final by-nonce proofs are verified at the final commitment's depth. Neither depth is taken from a returned proof.

A completely missed capture keeps the existing stage-level guard skip. A present captured row with unknown or invalid depth causes that participant to abstain. Invalid proof responses remain hard failures. An absent participant row in a completed capture still receives ordinary zero-early-share accounting.

## Rollout

Upgrade DAPI outside the interval between a stage's early capture and its validation, for every pending regular or confirmation stage. Upgrading inside that interval can leave checkpoint rows without depth. If that happens, backfill the original checkpoint heights from an archive node before validation.

Deploy the DAPI that stores each checkpoint's own depth and verifies early inclusion proofs at that depth before activating the chain change that allows commitment depth to grow. A validator still on the old DAPI verifies those early proofs against the final tree depth, so after a host grows from depth 24 to 25 the old DAPI treats the 24-element early proof as invalid. The early-share guard ships in `enforce` mode, so that mismatch votes no.

Check that pending stages have complete depth-bearing checkpoints, and that assigned validators can still produce enough positive votes. All chain nodes must switch admission rules at the same coordinated upgrade height. No on-chain state migration is required.
