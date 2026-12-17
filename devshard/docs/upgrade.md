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

Unstamped source / local `go test` defaults to `types.DevshardStateRootAndProtocolVersion` (`v7`). Release builds set the same string via `DEVSHARD_VERSION` so it matches `approved_versions.name`. `v7` requires a floor on start (`StartRequiresFloor`) and non-zero `observed_time_ms` on stamped messages (`StampRequiresTime`), and it is the first tag that accepts `MsgUsageChallenge` (`SupportsUsageChallenge`); `v6` still accepts an empty first start and zero stamp times. See [stamped-block-time-plan.md](timeouts/stamped-block-time-plan.md).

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

### MLNode render for CPU usage checks

A verifier counts tokens through the MLNode's
`POST /v1/chat/completions/render` route. The route uses the CPU and
generates nothing.

MLNode 3.0.16 and 3.1.0 serve the route without a setting. MLNode 4.0.0
runs vLLM 0.30, which needs `--enable-scale-out`. The MLNode runner adds
the flag for vLLM 0.30 and later and removes a conflicting one from
`models.<model-id>.args`, so you do not set it yourself. If the runner
cannot read the vLLM version, it logs a warning, and you add the flag to
the arguments. To pick up the
runner, deploy the updated `MLNODE_IMAGE` and start vLLM again through
`POST /api/v1/inference/up`.

To check a node, send it a chat request from its private network. The join
deployment publishes the inference port as `INFERENCE_PORT`, 5050 by
default.

```sh
curl -sS -i 'http://127.0.0.1:5050/v1/chat/completions/render' \
  -H 'Content-Type: application/json' \
  -d '{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","messages":[{"role":"user","content":"Hello"}]}'
```

HTTP 200 with a JSON `token_ids` array means the route works. A 404 that
names the model means the node serves it under another name. A verifier
without the route cannot count and passes the check to the next host. See
[Verifier counts and answers](inference-lifecycle.md#verifier-counts-and-answers)
for how it treats other replies.

### Token allowances for a new model

The gateway and CPU verifiers read `Model.usage_allowance` from the escrow
epoch's model snapshot, which also supplies `validation_threshold`. A
snapshot allowance with positive `service_tokens` takes precedence over
the built-in table. A missing field or zero `service_tokens` uses the
table. Existing escrows keep their epoch snapshot.

To add a model, measure its six values, then put them in the governance
proposal that registers it. This needs no devshard release.

1. Pick one ML node of every MLNode version that will serve the model.
   Two versions can turn the same request into different prompts, and one
   node cannot show that.
2. Check that each node answers the [render request](#mlnode-render-for-cpu-usage-checks).
3. From a machine that reaches the nodes, run the script from the
   repository root with Python 3:

   ```sh
   scripts/measure-usage-allowance.py <model ID> http://<node A>:5050 http://<node B>:5050
   ```

   The script sends short requests and prints the values as JSON. It
   stops with an error if an honest answer would exceed a limit built
   from those values.
4. Copy the `usage_allowance` object into the `MsgRegisterModel` message.

The values apply from the first epoch whose snapshot has the new record.
Register the model again without the field to return to the built-in
table.

**Without a GPU.** Five of the six values come from the tokenizer and
the chat template, so a CPU render server is enough. It downloads no
weights. Use the vLLM version of the ML node and the parser arguments
the model is served with:

```sh
docker run --rm -p 5050:8000 --entrypoint vllm vllm/vllm-openai-cpu:v0.30.0-x86_64 \
  launch render <model ID> --enable-auto-tool-choice \
  --tool-call-parser <parser> --reasoning-parser <parser>

scripts/measure-usage-allowance.py <model ID> http://127.0.0.1:5050 --render-only
```

`service_tokens` is a guess in this mode, because it depends on what the
model generates. For Qwen3-0.6B the guess was 8 and the measured value
was 11. Measure it on one node with weights before you submit the
proposal. If the stock image does not know the model, use an ML node
with a GPU.

| Field | What it covers |
|---|---|
| `service_tokens` | Tokens of an answer that the client never sees, such as the stop token. It must be positive. |
| `tool_call_header` | Markup around one tool call. The client gets the name and the arguments without it. |
| `argument_header` | Markup around one top-level argument, beyond what the visible bytes already cover. |
| `prompt_template` | Tokens the chat template adds to a short request, such as role markers and a default system prompt. |
| `input_spread` | The largest difference between MLNode versions in the prompt count of one request. The script stops if the difference grows with the conversation, because no fixed value would cover it. |
| `thinking_kwarg` | The template option that turns reasoning on. Set it when some versions reason by default and others do not. Most models leave it empty. |

The built-in table has the models the network serves now:

| Model ID | `service_tokens` | `tool_call_header` | `argument_header` | `prompt_template` | `input_spread` | `thinking_kwarg` |
|---|---:|---:|---:|---:|---:|---|
| `deepseek-ai/DeepSeek-V4-Flash-0731` | 8 | 14 | 3 | 128 | 96 | `thinking` |
| `MiniMaxAI/MiniMax-M2.7` | 8 | 9 | 0 | 64 | 38 | empty |
| `zai-org/GLM-5.3-Flash` | 8 | 0 | 0 | 32 | 8 | empty |

DeepSeek needs `thinking_kwarg` because MLNode 3.1.0 and 4.0.0 reason by
default and 3.0.16 does not. With `thinking` set, the prompt counts differ
only by the 79-token preamble the newer versions add, and `input_spread`
covers that.

See [Token-count verification](inference-lifecycle.md#token-count-verification)
for what the gateway and verifiers can check without a model allowance.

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
