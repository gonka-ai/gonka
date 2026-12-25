# Devshard Upgrades

This document is the target architecture. It describes where the system should
end up, not only what is implemented in the first temporary release.

The temporary implementation is tracked separately in
`devshard/docs/upgrade-impl-notes.md`.

## Goal

Devshard binaries version independently of mainnet. Changing the devshard
runtime should not require cosmovisor or a coordinated full-node upgrade.

The active client contract is path-based:

```
/devshard/<version>/* -> versioned path, served by versiond-managed binaries
```

That includes JSON session routes and Connect `/rpc/`
(`/devshard/<version>/sessions/{id}/rpc/...`). Version and escrow stay in the
URL so `versiond-router` and versiond keep hashing the same way. Phase 6 only
changes the **public hop** (HTTP/2 on `proxy`, skip nginx); it does not change
the path or the bind. See [grpc-transport-connection.md](./grpc-transport-connection.md).

Clients must choose a versioned route.

The legacy `/v1/devshard/*` path is deprecated and returns `410 Gone`.

### Bounded-response rollout gate

Before deploying strict clients to a protocol slot, deploy hosts that support
bounded mempool replies to every replica serving that slot. Verify through the
public ingress that an authenticated HTTP mempool request with `after=start`
and a Connect GetMempool request with `Devshard-Mempool-After: start` both return
`next_after` on every serving replica. Verify that chat advertises
`mempool_chunks: true` in the SSE receipt when the request sends
`Devshard-Mempool-Chunks: 1`. A replica that omits those markers must stay
outside the strict-client slot. If a host-first rollout is unavailable, deploy
hosts and clients together in a separate versioned slot.

Strict clients reject legacy lists above 128 entries. Upgraded hosts still
serve the legacy single-response format to callers that do not request paging
or chunks. Before deploying a binary with strict stored-diff reads, check
retained histories against the 65,536-transaction and 1,048,576 combined
vote and sync-entry limits per diff, and the 128-entry limits per transaction.
Confirm each retained diff can fit a catch-up request.

Prompt shape limits apply to escrows bound to numeric protocol slots with
major version 7 or higher. Coordinate activation of the first enforcing slot
across SDKs and hosts before accepting commitments in it. Keep escrows with
earlier commitments on their original slots so those prompts remain verifiable.

## Target flow

The intended steady-state flow is:

```
governance proposal -> params.approved_versions -> dapi GET /versions -> versiond polls, downloads, runs
```

The first temporary release now implements the `approved_versions -> /versions
-> versiond download` path. The remaining WARN blocks below call out the parts
that are still future work beyond that first release.

`DevshardEscrowParams.approved_versions` is deprecated. The live allowlist is
the dedicated store updated by `MsgPutDevshardApprovedVersion` /
`MsgDeleteDevshardApprovedVersion`. Each entry carries:

- version name
- download URL
- sha256
- `pass_count` (how that protocol name is scored at settlement; see
  [Settlement pass_count](#settlement-pass_count))

sha256 is the real identity. The URL is only a download hint. If two proposals
point at different mirrors but the same hash, operators do not restart
anything. If the name stays the same but the hash changes, versiond downloads
the new binary first and then **rolls** to it: on Postgres, blue/green overlap
+ drain (new traffic on the new SHA while the old child finishes in-flight
work); otherwise exclusive stop/start. See
[rolling-update.md](./rolling-update.md).

Versiond re-hashes cached binaries on startup so a tampered file on disk is
detected before any traffic is routed to it.

## Multiple versions per host

In the target design, every host runs every approved version concurrently. If
`approved_versions = [v1, v2, v3]`, a host runs three child processes side by
side under versiond and exposes them under three different URL prefixes.

Hosts do not pick subsets. Governance defines the active set globally.

WARN: concurrent multi-version hosting is target behavior. The temporary
release only needs the standalone path to work for the version currently being
tested or forced locally.

## Version selection and binding

Escrow creation stays version-agnostic. `MsgCreateDevshardEscrow` does not take
a version.

The **escrow creator** chooses a version by calling a versioned protocol path
with a valid owner signature. Bind is the first successful owner
`POST /devshard/<version>/sessions/{id}/chat/completions` (see
[versionless-observability-plan.md](./versionless-observability-plan.md)).

```
/devshard/<version>/sessions/.../chat/completions  → versiond → bind + protocol
/devshard/sessions/.../diffs|mempool|signatures      → versionless observability (no bind)
```

Legacy versioned observability URLs are rewritten internally by the join proxy
to the versionless forms; the version segment in those URLs does not bind.

The target safety model is that the first **owner** request binds the session to
one **protocol** version off-chain. Every later diff must continue with that same
protocol name. A host running the wrong protocol binary refuses to sign, so a
version-mixing session cannot gather the threshold needed to settle.

The bound version is recorded in shard state / storage (`sessions.version`).
Use the `<version>` segment from `/devshard/<version>/*` for protocol traffic only.

## Fixes across protocol versions

The preferred path for a fix is to ship it in a new protocol version, approve
that version, and then discard the previous one. Governance removes the old
name from `approved_versions` after the voting window in which users settle
in-flight sessions.

A backport of the same fix onto a previous protocol version is an extra case.
Use it only when that previous version must stay approved and the new version
cannot yet take its traffic. A previous version that stays approved without a
backport keeps its own rules until it is discarded.

## Deprecation

In the target design, governance removes a version from `approved_versions`.

Settlement is still user-driven. The user is the party with the strongest
incentive to recover unused escrow, so in-flight sessions should be settled by
the user during the voting window before a deprecated version is finally
disabled.

Because escrow creation carries no version, deprecation enforcement can only
happen later in the flow. The intended enforcement point is settlement, not
escrow creation.

Settlement carries a cleartext **protocol version** tag
(`state_root_and_protocol_version`) and that same value is part of the signed
state commitment. Mainnet recomputes the root with
`version_hash = sha256(tag_utf8)`. The tag equals the session bind version:
`approved_versions.name` for `/devshard/<name>/*`, or `v1` for the legacy
`/v1/devshard/*` path. See [Version naming](#version-naming) below.

## Settlement pass_count

The same protocol name also selects how settlement `host_stats` become SPRT
passes (`CurrentEpochStats.ValidatedInferences`). That choice is a per-name
**version policy**, not a global chain param.

| `pass_count` | Passes credited | When to use |
|--------------|-----------------|-------------|
| `DEVSHARD_PASS_COUNT_DERIVED` | `assigned - missed - invalid` (the 0.2.16 formula; `apply_sampled_pass_count` is ignored) | Older binaries; the v0.2.18 upgrade stamps existing names |
| `DEVSHARD_PASS_COUNT_SAMPLED` | By default still `assigned - missed - invalid` for SPRT; log capped `HostStats.validated`. Flag on applies sampled: `HostStats.validated` capped by `2 * finished * validation_rate_bps / 10000 + 2` | **Default for a new Put name** when `pass_count` is omitted or mistyped. Older payloads that omit those fields still settle |

Settlement verification and scoring both read the **policy store** for
`state_root_and_protocol_version`. An empty allowlist is still permissive for
which names may settle, but an existing policy for that name is used; a name
that has never been recorded scores as `DERIVED`.

Governance is `MsgPutDevshardApprovedVersion` (authority). Proto3 omits zero,
so `pass_count` uses `UNSPECIFIED = 0`:

- omitted on a **new** name → record `SAMPLED`
- omitted when a policy **already exists** (including after
  `MsgDeleteDevshardApprovedVersion`) → keep the stored value
- omitted on an **already-approved** name that has no policy row yet →
  `DERIVED` (legacy names). An explicit `SAMPLED` or `DERIVED` already on
  that approved-version row is kept
- explicit `SAMPLED` or `DERIVED` → overwrite the stored policy
- a mistyped value is the same as omitted (does not fail the tx)

Unstamped genesis / leftover params-list names, and the v0.2.18 upgrade of
already-approved names, still record `DERIVED`. A name that has never been
recorded scores as `DERIVED` at settlement (`PassCountFor`).

### `apply_sampled_pass_count` (off by default)

`DevshardEscrowParams.apply_sampled_pass_count` is **chain-wide** and **off**.
Defaults and genesis leave it `false`. **DERIVED**
names ignore it: they always credit `assigned - missed - invalid` and never
log sampled. The flag only changes **SAMPLED** names:

- flag **off** (current): keep derived for SPRT punishment; log sampled
  `HostStats.validated` (warn when derived exceeds the SPRT cap)
- flag **on**: apply sampled for SPRT punishment

Per-name `pass_count` still selects settlement **verification**.

Governance can turn it **on** with `MsgUpdateParams`. That message replaces
the full `Params` object, so copy every existing `devshard_escrow_params`
field from the current chain query. Proto3 omits `false`; an omitted
`apply_sampled_pass_count` stays off.

```json
"devshard_escrow_params": {
  "...all existing escrow fields...": "...",
  "apply_sampled_pass_count": true
}
```

The policy row is keyed by name and survives delete, so a later re-approval
with omitted `pass_count` cannot silently flip scoring. Chain upgrades stamp
every pre-existing approved name as `DERIVED`. Older payloads that omit
`validated` / `finished` still settle (0 sampled passes). SAMPLED names
extra-check `validated ≤ completed × slots`.

## Version naming

Two strings, same governance slot:

| Surface | Example | Role |
|---------|---------|------|
| Protocol name (`approved_versions.name`) | `v4` | Routing `/devshard/v4/`, session bind, state-root / settlement tag |
| Binary build id | `0.2.14-v4-r2` | Link-time build stamp: logs, `--print-binary-version`, versiond `/healthz`, and `GET …/stats/shards` `binary_version` |

Unstamped source / local `go test` defaults to `types.DevshardStateRootAndProtocolVersion` (`v7`). Release builds set the same string via `DEVSHARD_VERSION` so it matches `approved_versions.name`. `v7` requires a floor on start (`StartRequiresFloor`) and non-zero `observed_time_ms` on stamped messages (`StampRequiresTime`); `v6` still accepts an empty first start and zero stamp times. See [stamped-block-time-plan.md](timeouts/stamped-block-time-plan.md).

Before v7, a session did not store the escrow's model. An escrow could be opened for one model, and an inference could then be started for a different one. The hosts in that session might not serve the requested model, so the inference timed out and the host was recorded as having missed it.

From v7, a session stores the escrow's model when it is created, and a start for a different model is rejected. This is part of v7 from its first release: every released v7 build saves the model with the session and in its snapshots. Sessions created by earlier versions have no model, and v7 does not recover them. The bind and restore rules are in [params-dataflow.md](./params-dataflow.md).

Protocol name is what binds sessions and settlements. Binary build id is what
distinguishes two artifacts that share the same protocol name (same-name SHA
roll). Clients can poll stats during a roll and watch `binary_version` drift
while `protocol_version` stays fixed — see
[v4-deploy-test-plan.md](./v4-deploy-test-plan.md) §7.0.1 and
[`scripts/poll-binary-version.sh`](../testenv/scripts/poll-binary-version.sh).

| Build / runtime | Mechanism |
|-----------------|-----------|
| `DEVSHARD_VERSION` | Makefile / `-X main.Version=...` — protocol name at link time |
| `DEVSHARD_BINARY_VERSION` | Makefile / `-X main.BinaryVersion=...` — build id at link time |
| versiond slot | `c.version.Name` = protocol (`v4`) |
| versiond → child | `DEVSHARD_BINARY_LOG_VERSION=<build id>` from `devshardd --print-binary-version` |
| Session / settlement | protocol name only (`RuntimeVersion` = link-time `main.Version`) |
| Stats / health | `protocol_version` + `binary_version` on `GET …/stats/shards` (and detail); `binary_version` also on versiond `/healthz` |

Build example (same protocol, two roll stamps):

```bash
make devshardd-build DEVSHARD_VERSION=v4 DEVSHARD_BINARY_VERSION=0.2.14-v4
make devshardd-build DEVSHARD_VERSION=v4 DEVSHARD_BINARY_VERSION=0.2.14-v4-r2
```

versiond verifies `--print-protocol-version` matches the slot name before start.
When that flag is absent, versiond trusts the governance slot name and skips
the embed check. When `--print-binary-version` is absent, versiond sets
`DEVSHARD_BINARY_LOG_VERSION` to the slot name (legacy path). devshardd accepts
that value when it matches the link-time protocol name.

**Legacy path:** `/v1/devshard/*` uses `v1` as the protocol tag (embedded dapi
and historical sessions).

**Same-name binary refresh (rolling update):** When governance keeps the same
`approved_versions.name` but updates `binary` URL / `sha256`, versiond
downloads the new artifact under `bin/<name>/<sha>/` and rolls the child:

1. Probe `--print-storage-mode` on old + new; overlap only if **both** are
   exactly `postgres`.
2. **Postgres:** start the new child on a new port → wait admin `/ready` +
   public `/healthz` → publish the new route → drain the old generation
   (proxy leases, then `POST /drain`) → SIGTERM old.
3. **Otherwise (SQLite / hybrid / probe fail):** exclusive stop/start — no
   concurrent children.

New requests land on the new SHA after route publish. In-flight work on the
old child is allowed to finish (long SSE / validation). Sessions stay bound to
the **protocol** name they used; hosts refuse mixed protocol versions via
storage `ErrSessionVersionConflict`. Stamp each roll with a distinct
`DEVSHARD_BINARY_VERSION` so operators and clients can tell which generation
is answering (`binary_version` on stats / `/healthz`).

Full operator walkthrough: [rolling-update.md](./rolling-update.md) and
[v4-deploy-test-plan.md](./v4-deploy-test-plan.md) §7.

**Protocol-breaking changes** require a **new** approved name (new state-root /
settlement rules). Do not reuse an existing name for incompatible wire or hash
layout changes.

Build stamp: `make devshardd-build` writes `build/devshard-version` (used by
Testermint `VERSIOND_FORCE` and settlement assertions).

## Operator overrides

Replace a devshard archive through the admin API without restarting dapi or
versiond:

```sh
curl -X POST http://localhost:9200/admin/v1/devshard/versions \
  -H 'Content-Type: application/json' \
  -d '{
    "from": {"binary": "https://example.com/original.tar.gz", "sha256": "<original archive SHA-256>"},
    "to": {"binary": "https://example.com/hotfix.tar.gz", "sha256": "<replacement archive SHA-256>"}
  }'
```

Use HTTP(S) URLs and 64-character hexadecimal SHA-256 checksums. POST adds or
updates a mapping. GET on the same path lists mappings; DELETE with just the
`{"from": {...}}` object removes one.

Mappings survive API restarts and apply only when **both the chain URL and
checksum match**. An upgrade changing either value bypasses the mapping; future
pairs can be registered in advance. Versiond picks up changes on its next poll
(30 seconds by default).

Legacy/local development: `VERSIOND_OVERRIDE_<name>=/path/to/binary` takes
precedence over API mappings; remove it to use this flow. `VERSIOND_FORCE=<name>`
with a local override can still run a version absent from `approved_versions`.

## What versiond manages

Only the devshard binary. dapi is not managed by versiond.

The gateway is a client-side binary shipped alongside each release for protocol compatibility. versiond does not manage it.

## Temporary first release

The first release does not implement the full target state. In particular, the
following items are architectural intent, not current behavior:

- chain-side enforcement that only approved versions can settle
- a self-contained devshard host binary built entirely from the `devshard/`
  module

The first release instead uses a temporary standalone binary built out of
`decentralized-api/` and served through versiond. That temporary shape is an
implementation shortcut, not the intended long-term architecture.

Current join deployment keeps that temporary path in one compose file:
`deploy/join/docker-compose.yml`. The versiond service sits behind proxy,
mounts the existing `.inference` keyring read-only for signing, and persists
its runtime state under `./devshards`. This is deployment wiring for the first
release, not a change to the target architecture.

## V7 warm-key admission rollout

V7 hosts record the contiguous prefix checked under live warm-key admission in
`host_admission_nonce`. SQLite migration 10 and Postgres migration 23 add this
column automatically with a default of zero. No chain migration or new
configuration is required. Keep this value with the host database in backups
and HA restores. Trusted SQLite-to-Postgres migration carries it over.

The earlier experimental build of #2279 used SQLite migration 9 and Postgres
migrations 21–22 for different schema changes. An in-place upgrade of those
test databases is unsupported. Keep a backup and use a fresh test database
when switching from that build.

Deploy the admission-capable v7 binary to all participants before production v7
activation. For a host database previously written by prototype v7 binaries,
stop all old v7 writers before starting the updated child. Use an exclusive
stop/start for this transition instead of overlapping v7 children. Old protocol
versions can continue using the same additive database schema.

Existing unmarked v7 journals are revalidated against current authority before
being marked. Snapshots beyond the recorded prefix do not bypass that step.
Retired-key rows can stop recovery. Do not manually advance the watermark or
import one from a peer. Retain backups and use new test escrows for prototype
history that cannot pass revalidation.

During key rotation, drain old-key work and synchronize independently stored
replicas before revoking the old grant. A replica restoring an already admitted
prefix from its trusted shared database can replay it after revocation. A host
first receiving that prefix remotely after revocation cannot accept it using
historical signatures alone. See [warm-key admission and recovery](warm-keys-v7.md#first-seen-work-and-accepted-local-history).
