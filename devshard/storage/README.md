# storage

Persists devshard session state: sessions, the diff journal, host signatures, snapshots, sealed inferences, validation observability, validation leases and credits.

## What lives here

- Backends: Postgres, SQLite and an in-memory store for tests.
- Wrappers: the router that gives each escrow one backend, epoch retention, and the gate that lets observability be rebuilt while serving.
- Diff writing with fork detection and retries, and paged reads.
- Migrations and the Postgres test helper.

## Before changing code here

A change of behaviour must hold in every backend, and migration step identifiers are never reused or removed.

| Document | Content |
|---|---|
| [storage.md](../docs/storage.md) | contracts and edge cases: routing, `.pg-bound`, diff writes and reads, sealed rows, observability rebuild, leases, credits, cache, retention, Postgres health and fence, migrations |
| [storage-design.md](../docs/storage-design.md) | design decisions, storage modes, schema and operations |
| [validation-credits.md](../docs/validation-credits.md) | validation credit design |
