# Height-sync scenarios

Catalog of the behaviour and edge cases of the height-sync subsystem, each with the corresponding section of the protocol spec ([`HEIGHT_SYNC_PROTOCOL_PROPOSAL.md`](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md)).

Parameter defaults and constraints: [`height-sync-params.md`](./height-sync-params.md).

Development-only design notes may be deleted once shipped — the canonical record of "what is expected to work" is **this file** plus the protocol spec.

Legend: ✅ implemented · 🚧 in progress · ⏳ planned · ⏸ deferred to a later milestone.

---

## Table of contents

1. [Categories and how to run](#1-categories-and-how-to-run)
2. [`devshard/heightsync`](#2-devshardheightsync)
3. [`devshard/transport`](#3-devshardtransport)
4. [In-process e2e — `devshard/testenv/scenarios`](#4-in-process-e2e--devshardtestenvscenarios)
5. [Container e2e — `citest-height-sync`](#5-container-e2e--citest-height-sync)
6. [Planned: block-oracle sourcing and dapi compatibility (D1–D11)](#6-planned-block-oracle-sourcing-and-dapi-compatibility-d1d11)
7. [Planned: log plane — heartbeat, stamps, peer sync, arming, gateway observability (H1–H108)](#7-planned-log-plane--heartbeat-stamps-peer-sync-arming-gateway-observability-h1h108)
8. [Planned: Strong mode (LightBlock + VerifyCommit)](#8-planned-strong-mode-lightblock--verifycommit)
9. [Attack-scenario coverage](#9-attack-scenario-coverage)

Sections 6 and 7 are the planned surface of [`height-sync-implementation-plan.md`](./height-sync-implementation-plan.md); its `D*` and `H*` identifiers are carried verbatim so a landing PR can flip a row from ⏳ to ✅ without re-deriving the behaviour. Note that the plan's implementation phases (A–F) and the container rollout phases in §5 are different numbering schemes.

---

## 1. Categories and how to run

| Tier | Stack | Tag / flag | Typical runtime |
| ---- | ----- | ---------- | --------------- |
| **Unit** | Go packages only | none | < 1 s per package |
| **In-process e2e** | Four `httptest` hosts + static `BlockOracle`s in one process | `-tags=dev` for held-response timing scenarios | seconds |
| **Container e2e** | Docker compose: `heightsyncd`, `mockdapi` SSE, Loki, VictoriaMetrics, four `devshardd` hosts, the gateway | `-tags=testenvci` | minutes |

Default commands (run from `devshard/`):

```bash
# All unit + in-process e2e
go test -count=1 ./heightsync/... ./transport/... ./testenv/scenarios/...

# In-process e2e with held-response variants (Step 5 / E2 / E3 / E8)
go test -tags=dev -count=1 ./testenv/scenarios/

# Log plane (§7): heartbeat / stamps / arming reach into state, user and host
go test -count=1 ./heightsync/... ./state/... ./user/... ./host/...

# Container e2e
make -C testenv citest-height-sync

# Local dapi backward-compat (mock-dapi stand-ins for api:0.2.15-v5 vs api:0.2.15)
make -C testenv citest-height-sync-dapi-compat
```

Slow-running tests check `testing.Short()` and skip under `-short`.

---

## 2. `devshard/heightsync`

- ✅ Cadence (`K`, `slots_num`) windows are correct and never overlap.
- ✅ Quiet oracle (no new block within `StaleAfter`) but cached tip ⇒ Anchor with `tip_stale_after_ms` on sync-turn nonces (not Omit).
- ✅ The same degraded path logs `heightsync: decide` with `decide_anchor_stale`.
- ✅ Session-start hint forces an Anchor on the first envelope.
- ✅ Per-message force flag emits Anchor outside cadence (legacy).
- ✅ Boundary conditions for `K` / `slots_num`: nonce 0 with no hints is Omit; `K = 0` defaults to 10 and `slots_num = 0` to 1; `slots_num = 1` collapses to plain cadence; `K = slots_num` anchors every nonce; `K < slots_num` is rejected as invalid config.
- ✅ An oracle error, a nil header or no oracle yields Omit on cadence and session-start nonces; a forced Anchor reports the failure instead of emitting one.
- ✅ Forced sync-turn window (`MsgForceHeightSyncTurn`) emits Anchor across the whole span.
- ✅ Forced window that overlaps the next cadence window swallows it (no double Anchor).
- ✅ Host scheduler sets `OriginatorSenderID = host_address` when emitting from local oracle.
- ✅ Courier user does **not** brand itself as originator on re-emission.
- ✅ Lazy emit fires outside sync turn when peer-tip cache has a tip not yet propagated to recipient.
- ✅ Cadence always emits, even if peer already has the height.
- ✅ Without a `Propagator`, lazy emit stays off (host self-attestation path).
- ✅ Cadence-swallow math (proposal §"Forced sync turn").
- ✅ `OracleSource` abstraction wraps both local oracle and peer-tip cache: the local source matches the chain oracle; the peer-tip source is stale while the cache is empty and returns a fresh tip once it has one.
- ✅ Courier-mode scheduler integrates with `PeerTipOracleSource` from a cold start and from a warm cache (which preserves the originator); a local-oracle source surfaces its oracle error.
- ✅ Originator timestamp older than `F` ⇒ `INVALID(stale_origin)`.
- ✅ Lazy Anchor outside sync-turn windows is `VALID_LAZY_ANCHOR`.
- ✅ Carry-forward inside sync-turn is tagged `cadence`, not `lazy`.
- ✅ Omit on a sync-turn nonce is INVALID.
- ✅ Nonce → sync-turn-window predicate.
- ✅ Bounded per-peer audit ring appends and lists by peer, drops the oldest entry at capacity and hands out defensive copies.
- ✅ Peer-aligned vs untrusted-peer trust mapping from oracle delta.
- ✅ Default `Q = ceil(2/3 × N_hosts)` for turn completion.
- ✅ Canonical signing input → secp256k1 signature → verify round-trip.
- ✅ Any change to fields 1–7 invalidates the signature.
- ✅ Recovered address must equal `OriginatorSenderID`.
- ✅ Domain string `heightsync.origin.v1` is bound into the signing input.
- ✅ H25: an ack window shorter than the turnover budget, `T_idle ≤ Interval + TurnTimeout`, non-positive durations, and `2·Interval ≥ F` overrides fail `Validate`. The pre-step-4 `D_ack = 2` is now rejected on the shipped schedule and accepted once `block_time` is `30s`.
- ✅ H25: `TurnTimeout = 2 · Interval`, and `D_ack` is derived (`⌈(Interval+TurnTimeout)/block_time⌉ + 1`) rather than shipped — a longer interval carries the window with it, slower blocks buy the same wall clock with fewer of them.
- ✅ H1, H3, H4 unit: wall-clock cadence, skip-on-no-height, consecutive span.
- ✅ A turnover needs `Q` **distinct** host claims; executor-stamped responses discharge the cadence just like acks.
- ✅ H2 over time: four rounds of real inference on an injected clock spanning several `Interval`s emit **zero** heartbeats; stopping the traffic then emits one, so the zeros are load-bearing.
- ✅ One unreachable slot cannot silence the cadence forever: the turn is abandoned after `TurnTimeout`, or immediately once the log settles it.
- ✅ Arming is lazy on the clock, so a host that stops receiving anything at all — including height — still arms.
- ✅ `R_max` is a per-`Interval` budget measured in elapsed time, not in blocks.
- ✅ H68 unit: one HEIGHT per `(turn, requester)`, `R_max` per window, already-served pairs survive a refill.
- ✅ H1, H3, H4, H6, H7, H24 in-process: `MaybeHeartbeat` span, host mempool acks, quorum complete, blind hosts carrying the floor. Fixtures bootstrap with one inference so `F` is host-seeded before the cadence is exercised (§10.3.1).
- ✅ H73–H75: the cadence loop opens turns without any caller invoking `MaybeHeartbeat`; concurrent non-aborting span; `Close` cancels the ticker.
- ✅ H5–H8, H24: turn record, reachability quorum, late acks, `ORACLE_UNAVAILABLE`.
- ✅ Ingest may tick; lateness is `observed_height > h_req + D_ack` on the ack's own stamp.
- ✅ H59: a four-slot span dispatched across three block boundaries completes with no `late` ack and no probe due, and the same span degrades under the pre-step-4 one-block window — so the regression cannot return quietly.
- ✅ H60: a slot that answered in time re-acks past the deadline; the turn stays `complete` and `completed_at_height` stays where it closed.
- ✅ H61: a heartbeat height with no hash is not a stamp (H38), so it cannot pin `h_req` low and make honest acks late.
- ✅ H62/H63: scheduling knobs overlay, evaluation knobs stay compiled; an invalid overlay clamps to compiled defaults and is counted.
- ✅ H62: a valid overlay changes host arming and session cadence.
- ✅ H65: after many settled turns the turn map stays bounded; `heartbeatAt` and `h_last` survive prune.
- ✅ H78: 5 000 unstamped and 5 000 flat-stamped heartbeats leave `TurnCount() ≤ retain+1`.
- ✅ H79: L3 accepts an ack whose heartbeat nonce outlives the pruned turn record.
- ✅ H80: a long open-turn session keeps the turn map at `retain`; log-plane check still succeeds.
- ✅ H81: a host whose oracle is past `D_ack` does not degrade a turn peers still hold open.
- ✅ H82: session `SettleTurn` cannot fire while the SM still has the same turn `TurnOpen`.
- ✅ H83: L0 / L1 / L2 invalid height-sync txs fail compose; nonce is not consumed.
- ✅ H84: a late ack whose heartbeat is in `heartbeatAt` composes and `ApplyDiff`s on a host.
- ✅ H85: N+1 marks leave at most N retained.
- ✅ H86: trial apply and applyTx failure leave `HeightSyncMarks()` unchanged; `CommitValidated` flushes.
- ✅ H87: request-leg L4 blob is the 32-byte canonical digest regardless of HTTP body size.
- ✅ H88: recovery preserves the newest turn's span-start nonce and the next heartbeat opens a turn past it. An empty recovered log has no `F`, so it opens no turn until a host stamp arrives; conversely `F` is a log fact, so a recovered courier that has gone blind still heartbeats by carrying it.
- ✅ H66: an ack in the same diff as the next heartbeat satisfies L7 without cloning the tracker.
- ✅ H67: a carry-forward with a zero originator timestamp is `INVALID(stale_origin)`.
- ✅ H70: L2 fails closed when acks are present and the verifier is nil; heartbeat-only diffs still pass.
- ✅ H71: oversized `peer_seen`, `sync_vector`, and `observed_block_hash` are `INVALID(bad_framing)`.
- ✅ H110: turn identity is the span-start nonce, assigned by the log. Heartbeats inside an open span join it; the one past it opens a turn of its own; no heartbeat can name a turn of its choosing, so `1<<60` is unexpressible. A huge ack without a matching heartbeat is still L3.
- ✅ A repair probe is due only once the whole turnover budget has passed, not one block after `h_req`.
- ✅ D9: hash-only oracle (empty Commit) reaches `complete`; `Prove` is not called.
- ✅ Ack stamp reuses the already-fetched header (same read as the response-leg Anchor).
- ✅ Domain `heightsync.ack.v1`; field 8 excluded from the signing input.
- ✅ E3: ack only for this host's slot; one `Latest()` per exchange; no heartbeat means no ack, and an already applied one does not reread the oracle; `ORACLE_UNAVAILABLE` is still required, including when the oracle errors, and a host that is catching up still acks; the producer's floor basis is `F(ref_nonce + 1)`; `peer_seen` from Diff acks and repair HEIGHT, not sequencer heartbeats.
- ✅ H100: `HReq + D_ack` saturates; an honest ack at `HReq+1` is not `late`.
- ✅ H101: two heartbeats in one Diff; L3 accepts an ack of the first heartbeat's nonce.
- ✅ H102: `GetDiffs` error on restore keeps snapshot `h_last` and falls back to the snapshot floor; with no snapshot floor the restore fails closed.
- ❌ Removed: Envelope `(C-quorum)` / `ConfirmationIndex` withdrawn (spec §17); use local oracle.
- ❌ Removed: Envelope confirmation index withdrawn (spec §17).
- ❌ Removed: H98 was (C-quorum)-only; freshness still enforced on inbound carry (`inbound.go`).

---

## 3. `devshard/transport`

- ✅ Protobuf encodes/decodes originator fields 6–7.
- ✅ Anchor and Omit envelopes round-trip on the request leg.
- ✅ Same for the response leg.
- ✅ Backwards compatibility: legacy bodies parse; deprecated JSON envelopes are rejected.
- ✅ `MaxFresh` honours `F`.
- ✅ `ShouldPropagateTo` / `MarkPropagated` are per-recipient and monotonic.
- ✅ Carrier never overwrites cached originator metadata: when the cached tip is at least as high as the outbound section, carry-forward puts the cached originator and timestamp on it, replacing any the carrier set. An update without originator metadata is still accepted.
- ✅ Verified response blob is cached verbatim.
- ✅ H76: production `NewHeightSyncPeerTips()` ignores `RecordOrigin` in `MaxFresh` / `Carry`.
- ✅ H77: a cached origin with both timestamps zero is not fresh.
- ✅ Evidence API returns the cached blob by (originator, height).
- ✅ Courier user's `ObservedHeightNow()` returns `(0, false)` on cold cache and `(H, true)` when a fresh tip exists.
- ✅ Optional seed RPC populates the peer-tip cache before the first inference.
- ✅ Outbound Anchor on a sync-turn nonce hits the wire and the audit ring.
- ✅ Successful send updates `last_propagated` so the next nonce omits.
- ✅ Inbound SSE response attestations land in the user audit ring.
- ✅ User verifies host's `sender_signature` before caching.
- ✅ Invalid signature ⇒ tip dropped, metric `origin_sig_invalid_total` increments, cache stays cold.
- ✅ Signed response with both originator timestamps zero is not stored.
- ✅ `Carry` strips `sender_signature` on the request leg (asymmetric verification).
- ✅ Host emits Anchor on response inside sync turn.
- ✅ Server honours per-request force flag.
- ✅ Ahead-of-oracle peer tip is held pending; a mismatch on later reconciliation logs warn, a match does not.
- ✅ Host emits Anchor for every response nonce inside an active forced turn.
- ✅ `VALID_LAZY_ANCHOR` accepted outside sync-turn windows.
- ✅ Lazy-shaped Anchor inside sync turn is reclassified as cadence.
- ✅ Receiver rejects with `reason=stale_origin` past `F`.
- ✅ Optional seed RPC (`POST .../height-sync`) is opt-in and returns a forced Anchor on the response.
- ✅ H72: `SignOrigin` failure omits the section rather than shipping an unsigned Anchor-shaped payload.
- ✅ Host signs the outbound response Anchor (asymmetric verification — response leg).
- ✅ Hosts accept request-leg carry-forward Anchors without inline signatures.
- ✅ User composer inserts `MsgForceHeightSyncTurn` only on the trigger nonce.
- ✅ `WithChainOracle` seam: unwired error, nil no-op, live height, error propagation.
- ❌ Removed: `ConfirmationView` withdrawn (spec §17).

---

## 4. In-process e2e — `devshard/testenv/scenarios`

**Status on this branch:** ✅ Phase B. Held-response variants (E2, E3, E8) need `-tags=dev`; E8 skips under `-short`.

Shared cadence: four hosts, `K = 8`, `slots_num = 4`. Initial sync turn `1..4`, periodic `8..11`, `16..19`. Omit nonces `5..7`, `12..15`.

### Cadence and audit trail

- ✅ Initial sync turn emits Anchor on `1..4`, Omit on `5..7`, Anchor again on `8..11`; outbound request audit + inbound response audit match; cadence metric counts.
- ✅ Higher tip from one host is carried to the next on the next request.
- ✅ A dropped response on nonce 1 does not poison subsequent cadence (self-heal on next sync turn).
- ✅ Per-message force flag emits Anchor on an Omit nonce; receiver classifies cadence.
- ✅ Forced sync turn opened via `MsgForceHeightSyncTurn`: hosts MUST Anchor every response across the span, even if the user side omits some requests; audit ring records `force_request_anchor_missing` sentinel on the missing inbounds.

### Cheating trail and feed health

- ✅ User-substituted hash is stored verbatim in the audit ring (evidence for dispute).
- ✅ Oracle stops mid-session: sync turn Omits cleanly (no errors propagated to inference).
- ✅ After recovery, the next sync turn resumes Anchor.

### Courier mode

- ✅ E1: Courier user with no local follower: first request is Omit; first response from each host populates the cache; subsequent requests carry the originator (host) not the user.
- ✅ E7: Concurrent dispatch of a whole sync turn: cold cache ⇒ all Omit; warm cache after first turn ⇒ next turn carries Anchor with originator metadata.
- ✅ E2: Cached host tip propagates to one peer per Omit nonce; `last_propagated` prevents re-send to the same recipient. (`-tags=dev` held responses.)
- ✅ E3: Backdated originator timestamp rejected at receiver with `reason=stale_origin`; audit ring records `dispute_carrier`. (`-tags=dev`.)
- ✅ E8: A 70 s wall-clock hold of a previously valid originator section ⇒ replay rejected; skipped under `-short`; requires `-tags=dev`.
- ✅ Roster at `1000/998/500/5` (`≫ D`) serves twelve nonces over the real HTTP stack: the shipping producers pick stamps the verifier accepts — the slot 995 blocks behind carries `F(m)` rather than its own tip, and nonce 1 confirms *below* its start because the floor is still empty. Every inference reaches `finish`, each host still attests its own tip for the dispute layer, and honest lag draws no attribution.
- ✅ Scenario A: roster `1000/1000/1000/5`. Chat completes; both ends of the spread reach the audit ring; operators see a negative `delta`; F is the high host-signed tip; no dispute marks.
- ✅ Scenario B: one host at `110` with a fabricated hash, honest at `100` (`\|Δ\| > D=2`). Envelope `untrusted_peer`; chat completes.
- ✅ Scenario C: liar at `101` with a fabricated hash; honest oracle advances from `100` to canonical `101`; warn `untrusted peer tip disagrees with oracle at reconciled height`.

### Confirmation

- ❌ Removed: E5 (a dishonest hash among agreeing hosts). Withdrawn with the envelope `(C-quorum)` (spec §17); each verifier reads its own local oracle instead.
- ❌ Removed: E6 (confirmation over a stale shared oracle). Withdrawn with the envelope `(C-quorum)` (spec §17); each verifier reads its own local oracle instead.
- ❌ Removed: E11 (a late follower host confirmed, or left pending, through the courier). Withdrawn with the envelope `(C-quorum)` (spec §17); each verifier reads its own local oracle instead.
- ❌ Removed: E4: Envelope `(C-quorum)` withdrawn; local-oracle readiness replaces it for cPoC.

### Response-leg origin signatures (PoC v2.1)

- ✅ E9: Every honest host signs its response Anchor; user verifies and caches verified blobs; `origin_sig_invalid_total` does not increment.
- ✅ E9 variant B: Server hook flips a sig byte: user drops the tip, increments metric, keeps cache cold.
- ✅ E10: After a sync turn, the user holds a verified signed blob for the originator; `HTTPClient.HeightSyncEvidenceFor(host, h)` returns it; a fresh peer-tip cache without the blob returns `false` (carrier cannot exculpate).

---

## 5. Container e2e — `citest-height-sync`

On `devshard-testenv` these lived under `testenv/scenarios/container` against `heightsyncd`. On this branch they are the Makefile target `citest-height-sync`, against **mock-dapi**, which serves `GET /block/:height` (no `heightsyncd`). Default compose does not set `DEVSHARD_CHAINORACLE_URL`; the citest harness patches only the generated compose file.

| Phase | Status | Behaviour |
| ----- | ------ | --------- |
| Phase A | ✅ | First chat is a sync-turn / session-start Anchor (`heightsync: emit` `mode=anchor` in compose logs). `/block/:height` is live (see D6). |
| Phase B | ✅ | Lost first SSE chunk still completes with height-sync wired; force and session-start are covered by Phase A. Cheating-trail mutate hooks remain in-process e2e (catalog §4) — production binaries have no response-mutate hook. |
| Phase C | ✅ | `docker compose pause mock-dapi` → Omit or degraded Anchor (`tip_stale_after_ms`); unpause recovers a live Anchor. |
| Phase D | ✅ | D1–D11 (D9 is the hash-only heartbeat turn). In containers, D6 runs against dapi with `/block/*` (0.2.15-v5) and D7 against dapi without it (0.2.15). Hash-only observer + direct chain + host failover against old dapi (404) and dapi-down (transport). The dapi HTTP mount lives on `ak/height-sync-protocol-dapi`. |
| Phase E | ⏳ | Container ports of the Strong-mode scenarios (S1..S12, §8): real `LightBlock` proofs + `D` band against multi-process oracles. |
| — | ✅ | D7 (§6): chat completes against a simulated **old** dapi with no `/block/*`. D6 (current mock-dapi) is ✅ too. |
| — | ✅ | H26, H27 (§7.6): Two chats seed `F` (§10.3.1; confirm/finish ride the next nonce), then a quiet `Interval` shows heartbeat cadence (`/v1/debug/heightsync` shows the peer rows and the sealed-height counters, H44/H45). Seed does not raise `F`; a session that never infers never heartbeats. After cadence is live, stopping one host yields degraded turns with bounded probe traffic (the abandoned or degraded turn count shows on `/v1/debug/heightsync`, H43). |
| — | ✅ | Host claims A/B/C, with a solo `Latest()` overlay (`DEVSHARD_TESTENV_ORACLE_*`, `devshard_testenv`): a lower height auto-aligns (Δ=`-20`), a future height beyond `D` (Δ=`+10`, fabricate) and a fabricated hash inside `D` (Δ=`+1`, fabricate). Chat 200; spread / `untrusted_peer` / reconcile warn. Scenario text: `testenv/scenarios/heightsync_host_claims.feature`. |

---

## 6. Planned: block-oracle sourcing and dapi compatibility (D1–D11)

Plan: [`height-sync-implementation-plan.md`](./height-sync-implementation-plan.md) §7. Height sync consumes `blocks.BlockOracle` and never special-cases CometBFT in the hot path; these scenarios cover how a v5 host keeps working against an **older dapi** (no `/block/*`) and against a **dapi that is down**, by failing over to the direct-chain adapter in the shape of `common/chain.NewWithQueryFallback`.

| ID | Package | Behaviour |
| -- | ------- | --------- |
| ✅ D1 | `chainoracle/blocks/observer` | Fixture `ResultBlock` maps to `Header` with `BlockHash == Block.Hash()` and an **empty** `Commit.Signatures`. |
| ✅ D2 | `chainoracle/blocks/direct` | Adapter over stub gRPC + Comet RPC sets `Latest().BlockHash`, leaves `Commit` empty, prefers gRPC, uses RPC when gRPC is down. |
| ✅ D3 | `chainoracle/blocks/failover`, `heightsync` | With no fresh Comet tip (connected and at most 20 s old) the host takes the header from dapi's NodeManager `GetBlockHeader`, and does not ask the direct chain while that answers; Anchor still emits. |
| ✅ D4 | `chainoracle/blocks/failover`, `heightsync` | Capability miss (an old dapi answers `GetBlockHeader` with `Unimplemented`) falls back to direct chain and is probed again every 5 min; the scheduler still emits Anchor. |
| ✅ D5 | `chainoracle/blocks/failover`, `heightsync` | Every source gone ⇒ Omit; local oracle unavailable for consumers. |
| ✅ D6 | `testenv/citest` | Current mock-dapi (has `/block/*`, stand-in for `api:0.2.15-v5`) serves advancing heights; v5 stack green without heightsyncd. |
| ✅ D7 | `chainoracle/blocks/failover`, `testenv/citest` | Simulated old dapi (no `/block/*`, stand-in for `api:0.2.15` from this branch): chat completes; Strong never claimed. |
| ✅ D8 | `chainoracle/blocks/failover` | `/block/:height/prove` absent or 501 leaves the Anchor path untouched. |
| ✅ D9 | `devshard/heightsync` | A heartbeat turn (§7) over a hash-only direct-chain oracle reaches `complete` without requesting Strong. |
| ✅ D10 | `chainoracle/blocks/failover` | dapi answered, then refuses connections: the next `Latest()` uses direct chain, Anchor still emits, no host restart. dapi is skipped for 1 min after the first failure and 5 min after each further one. |
| ✅ D11 | `chainoracle/blocks/failover` | After that backoff the next `Latest()` asks dapi again and stays on it once it answers, again with no restart. |

---

## 7. Planned: log plane — heartbeat, stamps, peer sync, arming, gateway observability (H1–H108)

Spec: [`HEIGHT_SYNC_PROTOCOL_PROPOSAL.md`](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md) §10–§12, §14 log-plane checks, §17 `(C-turn)`. Plan: [`height-sync-implementation-plan.md`](./height-sync-implementation-plan.md) §8.

This is the plane that survives replay: `observed_height` inside `DiffContent`, signed by the user on `MsgHeartbeat` and by a host on `MsgHeightAck` / stamped inference txs. Nothing here slashes — Phase E produces **marks**, adjudication lands with Strong.

### 7.1 Cadence, turn record, `(C-turn)`

| ID | Package | Behaviour |
| -- | ------- | --------- |
| ✅ H1 | `heightsync` + `user` | Quiet session opens a heartbeat turn within `Interval` of the last turnover, and waits out `Interval` before the next one. |
| ✅ H73 | `user` | Production hook: `StartHeartbeatLoop` opens a turn without any caller invoking `MaybeHeartbeat`. Gateway runtime starts this loop. |
| ✅ H74 | `user` | §10.6: all slot `Send`s start while one host is blocked; a failing send does not drop the remaining heartbeats. |
| ✅ H75 | `user` | `Close` cancels the ticker; nonce does not keep advancing. |
| ✅ H2 | `user` | Host-stamped inference traffic discharges the obligation ⇒ **zero** heartbeats, held across several `Interval` crossings on an injected clock, and stopping the traffic then emits one; the user's own stamp is self-signed and discharges nothing. |
| ✅ H3 | `heightsync` + `user` | No height ⇒ no turn claiming one; skip metric increments. On the session the bar is `F`, not the courier's own view (§10.3.1): a warm envelope with no host-seeded floor still skips, and the first turn opens only after an inference lands a host stamp. |
| ✅ H4 | `heightsync` + `user` | `slots_num` consecutive nonces, no ack awaited, every slot addressed exactly once. |
| ✅ H5 | `heightsync` | Acks arriving out of order, several per diff, produce an identical `SyncTurnRecord`. |
| ✅ H6 | `heightsync` + `user` | `Q` acks ⇒ turn `complete`, `h_last` advances. Completion is reachability only; it confirms no height (H53). |
| ✅ H7 | `heightsync` | `< Q` counting acks past `D_ack` ⇒ `degraded` with no blame recorded. |
| ✅ H8 | `heightsync` | A late ack counts for height, is tagged `late`, and never clears `degraded`. |
| ✅ H59 | `heightsync` | The ack window covers the turn it is meant to judge: a four-slot span dispatched across three block boundaries completes, no ack is tagged `late`, and no repair probe is due. The same span under the old one-block window degrades. |
| ✅ H60 | `heightsync` | The mirror of H8: a slot that answered in time re-acks past the deadline and the turn stays `complete`, with `completed_at_height` frozen where it closed. Without this, attack 22 runs backwards — a late re-ack pulls a settled turn under quorum. |
| ✅ H61 | `heightsync` | H38's presence rule reaches `h_req`: a height carried with no hash is not a stamp, so it cannot pin the turn's window low and make every honest ack late. |
| ✅ H62 | `heightsync` + `host` + `user` | Scheduling knobs overlay; evaluation knobs stay compiled. A valid overlay shortens host `T_idle` and session `Interval`. |
| ✅ H63 | `heightsync` | An overlay whose schedule no longer fits the compiled ack window is replaced with compiled defaults; `OverlayClampCount` increments. |
| ✅ H64 | `state` | Snapshot mid forced turn, restore, apply one more diff: root, floor-as-of, and tracker match the never-restarted machine; an L0 reject stays an L0 reject. |
| ✅ H65 | `heightsync` | After many turns the turn map stays bounded by `DefaultTurnRetain`; `heartbeatAt` and `h_last` survive prune. L7 and repair still resolve the tail. |
| ✅ H78 | `heightsync` | 5 000 unstamped and 5 000 flat-stamped heartbeats leave `TurnCount() ≤ retain+1`. |
| ✅ H79 | `heightsync` | After the turn record is pruned, L3 still accepts an ack whose heartbeat nonce is in `heartbeatAt`. |
| ✅ H80 | `heightsync` | `AdvanceHeight` over a long open-turn session stays O(`retain`); log-plane check succeeds. |
| ✅ H82 | `user` | A live oracle past `D_ack` does not `SettleTurn` while the SM still holds the same turn `TurnOpen`; the newest turn's span-start nonce does not move. |
| ✅ H83 | `state` | Compose of an L0-invalid stamp, L1-bad framing (a `slots_num` that disagrees with the group), or L2-bad ack fails; nonce is not consumed. A mixed set drops the invalid ack and keeps the heartbeat. |
| ✅ H84 | `state` | After turn prune, a late ack whose heartbeat is still in `heartbeatAt` composes and applies on a host that replayed the same log. |
| ✅ H85 | `heightsync` | A mark log of capacity N retains the newest N after N+1 appends. |
| ✅ H86 | `state` | `ValidateDiff` of a log-plane-OK diff that then fails `applyTx` leaves marks unchanged; a successful trial flushes only on `CommitValidated`. |
| ✅ H87 | `heightsync` | Request-leg L4 stores `CanonicalRequestLegBytes` (32 bytes) regardless of HTTP body size. |
| ✅ H88 | `user` | After three turns, snapshot, and `RecoverSession`, the recovered state still names the third turn by its span-start nonce and the next heartbeat opens a turn past it, with `sync_vector` describing the third. An empty recovered log has no `F`, so it opens no turn until the first host stamp arrives. |
| ✅ H92 | `host` + `heightsync` | A blocked `Latest()` does not hold `host.mu` or the scheduler mutex. |
| ✅ H96 | `transport` | Hex longer than 64 chars is rejected before `DecodeString`. |
| ✅ H97 | `transport` | Field-8 longer than 65 bytes is dropped at unwrap. |
| ✅ H100 | `heightsync` | `HReq = MaxUint64-1`, `D_ack = 10`: honest ack at `HReq+1` is not `late`. |
| ✅ H101 | `heightsync` | Two heartbeats in one Diff; L3 accepts an ack of the first heartbeat's nonce. |
| ✅ H102 | `state` | `GetDiffs` error on restore keeps snapshot `HeightSyncLastCompletedHeight` and falls back to the snapshot floor. With no snapshot floor the restore fails with `ErrFloorNotRestored`, because an empty floor would skip L0. |
| ✅ H66 | `heightsync` | A heartbeat for turn `S` and an ack for `S-1` in the same diff satisfy L7 without cloning the tracker. |
| ✅ H67 | `heightsync` | A carry-forward with originator id set and both timestamps zero is `INVALID(stale_origin)`. |
| ✅ H76 | `transport` | Production-shaped `NewHeightSyncPeerTips()` ignores unverified `RecordOrigin` entries in `MaxFresh` and `Carry`. |
| ✅ H77 | `transport` | A verified cache entry with both timestamps zero is not fresh and does not drive `Carry` (cache-side H67). |
| ✅ H24 | `heightsync` + `host` + `user` | `ORACLE_UNAVAILABLE` ack is present, required, and **counts** toward `Q` — it carries `F(m)` from the log the host already applies. The self-report is retained, and the slot contributes no envelope Anchor. |
| ✅ H25 | `heightsync` | `D_ack · block_time ≥ Interval + TurnTimeout`, `T_idle > Interval + TurnTimeout`, positive durations, and `2 · Interval ≤ F` fail fast; the live overlay path calls `Validate` and clamps rather than shipping a config that would fail. |
| ✅ H33 | `host` | A busy stamped escrow emits zero heartbeats **and** zero `MsgHeightAck`; acks exist only inside heartbeat turns. |
| ✅ H34 | `user` | E9: the seed runs before the first outbound **inference** and warms the envelope cache (`ObservedHeightNow` answers), but it authorizes **no** log-resident stamp and opens no turn — nonce 1 is never a heartbeat. Per §10.3.1 `MsgHeartbeat.observed_height` is always `F`, and `F` only exists once a host envelope has set it. |
| ✅ H35 | `user` | One slot 404s; the seed still succeeds from another slot and every valid Anchor lands in `HeightSyncPeerTips`. |
| ✅ H36 | `user` | All slots unseedable ⇒ session opens normally, `heightsync: seed_missed`, first inference unstamped; no heartbeat until `F` exists. |
| ✅ H37 | `user` | The seed appends nothing, consumes no nonce, and **must not** set `F` or arm the heartbeat loop — a seeded session that never infers still owes nothing until `T_idle`. |
| ✅ H38 | `heightsync` | Presence keyed on non-empty `observed_block_hash`: a present-then-absent pair is not treated as height 0. L0/L0b skip legs with no claim (wired in E4). |

### 7.2 Verifier checks — L0–L7 and evaluation tiers

The tier split (§14): only pure-`Diff` checks may invalidate a diff, cross-plane checks record marks, and an oracle check may defer.

| ID | Package | Behaviour |
| -- | ------- | --------- |
| ✅ H9 | `state` | Two independently built verifiers on the same diff sequence produce byte-identical `SyncTurnRecord`s and identical L0–L3 / L7 verdicts. |
| ✅ H10 | `heightsync` | User-fabricated ack ⇒ `INVALID(ack_sig_invalid)` (L2). |
| ✅ H70 | `heightsync` | Acks with a nil verifier ⇒ `INVALID(ack_sig_invalid)`; heartbeat-only diffs still pass. |
| ✅ H71 | `heightsync` | Oversized `peer_seen`, `sync_vector`, or `observed_block_hash` ⇒ `INVALID(bad_framing)` (L1 maxima). |
| ✅ H110 | `heightsync`, `state` | Turn identity comes from the log, not the wire: nonces group into spans, a heartbeat past the open span opens the next turn, and there is no counter to skip — the `1<<60` prune is unexpressible. A huge ack without a heartbeat is still L3. L1-bad framing still fails compose without consuming the nonce. |
| ✅ H11 | `heightsync` | A `ref_nonce` naming no heartbeat in `Diff` ⇒ `INVALID(ack_causality)` (L3). |
| ✅ H12 | `transport` | Ack height ≠ `max(own response-leg Anchor, F(m))` ⇒ `DISPUTE_ORIGINATOR` on sight, mark written, no oracle lookup (L4). |
| ✅ H12a | `heightsync` | The honest path of L4's asymmetry: an ack at the floor with a lower Anchor beside it draws **no** mark, because that is the producer rule; one block above both the anchor and the floor still marks. Strict equality on this leg would mark every lagging host. |
| ✅ H13 | `transport` | Heartbeat height **below** the request-leg section ⇒ `DISPUTE_CARRIER` (L4): the sequencer understates a height its own signed envelope already reports. |
| ✅ H103 | `heightsync` | The request-leg mirror of H12a. A heartbeat lifted to `F(m)` above the sequencer's own section is the producer rule, not a self-contradiction; `F(m)+1` and an understatement both still mark. Strict equality here named every lagging honest sequencer a dispute carrier while catching no attacker — a sequencer inventing a height puts the same number in both fields. |
| ✅ H104 | `heightsync` | A carried peer tip is nobody's first-party read, so the request leg attempts no binding against it and the relayer is not blamed for the originator's number. |
| ✅ H13a | `heightsync` | Catch-up / gossip re-ingest with no envelope skips L4 and L5a; every other verdict is unchanged; an edge mark is not re-derived. |
| ✅ H13b | `transport` | Lazy carry (`last_propagated`) means slot A runs L4 while slot B skips it; both accept the diff. |
| ✅ H13c | `heightsync` | Replaying a session whose stamps sit far below the verifier's tip yields **no** `INVALID` — L5a is the only `D`-band check and it is admission-only. |
| ✅ H13d | `heightsync` | A reference height below `F(m)` for its producing nonce ⇒ `INVALID(height_regression)` on every verifier (L0). |
| ✅ H13h | `heightsync`, `user` | A user heartbeat/start above `F(m)` is `MARK(height_unbacked)` against the sequencer, logged at **error** level; the diff still applies (L0 asks only `≥ F(m)`), and a future dispute signal replaces the log line. Host stamps are not bounded this way. Honest compose carries exactly `F`, never the courier's own tip, however far apart they are. The turn clock (`LogResidentHeight` / confirm-finish `stampHeight`) ignores user stamps, so a `1<<40` start cannot degrade an open turn. |
| ✅ H13f | `heightsync` | An ack or heartbeat carrying a height below `F(m)` ⇒ `INVALID(height_regression)`: the producer held the log and could have lifted. Lifting to the floor while labelling itself `CATCHING_UP` is accepted, so a lagging host is never forced into an invalid diff. |
| ✅ H13g | `heightsync` | A confirm produced at nonce `m` and landing after another party raised the floor is accepted; the basis is `F(m)`, not the landing floor. Below `F(m)` still fails. |
| ✅ H13h | `heightsync` | The ack half of the producing-nonce rule: an ack answering the heartbeat at `r` is judged against `F(r + 1)`, so landing after the floor rose costs an honest host nothing — and a `late` ack (attack 22) is admissible for the same reason. Below its own producing floor still fails. |
| ✅ H13i | `heightsync` | Floor mechanics: `AsOf` excludes its own nonce, the floor is monotone in nonce, absent stamps are ignored (presence keyed on the hash), a pruned range answers "unknown" rather than a higher floor, and `Clone` isolates trial-apply. Plus the single-semantics rule: every Diff-resident message carries a reference height, and each names its own producing basis. |
| ✅ H54 | `heightsync` | The raise rule (attack 24b) after `W_conf` came off the floor: **who** signed is the whole bound. Any single host-signed claim sets logical time at any distance — the distance test already ran on the envelope, where `\|Δ\| > D` demands Strong — a carry adds no entry, a sequencer-composed stamp never raises, and a bootstrap seeds from the first host stamp. The case the old bounds could not survive: `F` poisoned at `1` is repaired by one honest host at `10 000`. |
| ✅ H55 | `state` | The same rule on the consensus path, plus the liveness half: a far host claim applies **and** moves `F` with no mark, a low poisoned floor is repaired by the next honest host stamp, and a sequencer heartbeat above `F` applies but leaves the floor alone with `height_unbacked` recorded against the signer at the nonce that carried it. |
| ✅ H56 | `host` | The removed producer escape: a floor far above the host's own tip is **carried**, not omitted, and the ack reports `CATCHING_UP`. Omitting was the old `W_conf` branch; it silenced honest hosts for the rest of a session whenever `F` sat far from their tip, in either direction. |
| ✅ H57 | `state`, `heightsync` | Reorg recovery (attack 24c) without ever lowering the floor: while the live branch is below `F` every party carries the stale pair and diffs keep applying with **no** marks, and once the live branch passes `F` stamping is first-party again with no new session. L6 is what makes carrying safe — a pair identical to `F(m)` is by construction a carry, so the mark's `Origin` names the floor's author, while a first-party pair has no origin to point at. |
| ✅ H58 | `state` | The floor folds applied diffs and nothing else (attack 24d). Two verifiers ingest identical bytes, one of them having refused the exchange at admission (L5a fires for its own follower and for no one else): same `F(m)` at every nonce, same marks, same `INVALID(height_regression)` on the next low stamp. Feeding an admission decision into the floor would split the escrow through a check documented as replay-identical. |
| ✅ H13e | `heightsync` | `observed_block_hash` belonging to another height ⇒ `DEFERRED_FAIL` once the follower reaches `H`; the pair never confirms (L6). |
| ⏳ H109 | `heightsync` / `state` | **Phase F.** After L6 `DEFERRED_FAIL` (or Strong) on a host-signed `(H, hash)` that became `F`, the floor is cleaned — rewind to the last L6-confirmed host pair — **without** `INVALID`-ing the diff. Until then `F` stays polluted; slash does not restore the clock (spec §14 *Garbage cleanup after L6*, attack 24f). This is now the only repair path for a floor poisoned **upward**; a low poisoned floor repairs itself (H54, H55). |
| ✅ H14 | `heightsync` | Host claiming `SYNCED` on a stale oracle fails L6 once the follower advances; honest `ORACLE_STALE` carries no penalty. |
| ✅ H30 | `heightsync` | `confirm` below `start` is **accepted** (cross-signer: the user carries the roster maximum, the executor its own view); `finish` below `confirm` is `INVALID(height_regression)` (L0b, same executor). |
| ✅ H50 | `state` | A roster spread ~1000 blocks (`≫ D`) runs a full start/confirm/finish flow through `ApplyDiff`: lagging hosts lift to the floor and label themselves `CATCHING_UP`, drawing **no** mark; a raw low tip in `Diff` is refused **without consuming the nonce** so the honest retry lands at the same nonce; a mislabelled `SYNCED` ack still applies, because the log plane has no divergence verdict to reach; and traffic keeps flowing throughout. Divergence must never be a liveness dependency. |
| ✅ H51 | `heightsync` | See H13h — a late-landing ack judged against `F(ref_nonce + 1)` rather than the landing floor. |
| ✅ H52 | `state` | The liveness gain from acks carrying reference heights: a host reporting `ORACLE_UNAVAILABLE` echoes `F(m)` from the log it already applies, its ack counts toward turn completion, and it says plainly it is not a height witness. It used to be a hole in the roster's cadence. |
| ✅ H53 | `heightsync` | Turn completion is reachability only; it must not be treated as a height certificate. |

### 7.3 Stamps on existing txs, signature coverage, evidence retention

The trap here: a stamp must sit inside the signature of its own producer (§10.5.1), which is automatic for `proposer_sig` and **not** automatic for `executor_sig`.

| ID | Package | Behaviour |
| -- | ------- | --------- |
| ✅ H28 | `state` | Altering `MsgConfirmStart.observed_height` after signing ⇒ `ErrInvalidExecutorSig`, proving the height really is inside `ExecutorReceiptContent`. |
| ✅ H29 | `state` | A stamp on `MsgFinishInference` is covered with no signing-code change; tampering ⇒ `ErrInvalidProposerSig`. |
| ✅ H31 | `state` | `started_at_height` / `confirmed_at_height` land on the record from the stamps, and `post_state_root` differs from an unstamped run. Switching the consumers to these derived heights is a later milestone. |
| ✅ H32 | `heightsync` | A retained request-leg mark (32-byte digest, sig, ts, escrow_id) recovers the user's address and shows section ≠ stamp, long past the ±30 s admission window. |
| ✅ H72 | `transport` | `SignOrigin` failure omits the response section rather than shipping an unsigned Anchor-shaped payload. |

### 7.4 Peer sync status and repair probe (§11)

| ID | Package | Behaviour |
| -- | ------- | --------- |
| ✅ H15 | `heightsync` | `ACKED(j,h,n)` with no ack at `Diff[n]` ⇒ user-attributable mark, still no `INVALID`. |
| ✅ H16 | `heightsync` | `MISSING` + no ack + a later probe returning `HEIGHT` ⇒ **no** mark and **no** `USER_CHEATING`; the omission stays unattributed. (E4 lands the negative; probe itself is E5.) |
| ✅ H17 | `transport` | Missing ack past `D_ack` with a live peer: probe returns `HEIGHT`, height is ingested, `peer_seen` bit set, turn stays `degraded`. Window closed by a log-resident stamp, not the prober's oracle. |
| ✅ H81 | `transport` | Two hosts apply the same diffs; A's oracle is `HReq+D_ack+1`. After `MaybeRepair` on A both trackers stay `TurnOpen` and no probe is sent. |
| ✅ H18 | `transport` | Dead peer ⇒ `UNREACHABLE`, local record and backoff only, nothing on the wire toward the user. |
| ✅ H19 | `heightsync` | One probe per `(turn, slot)` per prober, `R_max` cap per `Interval` of elapsed time, deterministic stagger so late probers skip once the ack lands. |
| ✅ H68 | `transport` + `heightsync` | A flood from one peer spends one oracle `Latest()` per `(turn, requester)`; extras are `429`; no marks. |
| ✅ H69 | `transport` | A signed probe naming a turn the responder has no record of is `404` with zero oracle reads. |
| ✅ H20 | `heightsync` | An armed host stops probing entirely. |
| ✅ H93 | `heightsync` | After retain+ extra turns, `probed` / `served` stay O(retain × slots). |
| ✅ H94 | `heightsync` + `transport` | A degraded turn `s` missing slot `j` is still probed after turn `s+1` has opened. |
| ✅ H95 | `heightsync` + `transport` | A cancelled context returns from `Sleep` / `MaybeRepair` before the stagger elapses. |

### 7.5 Close-ready arming (§12)

| ID | Package | Behaviour |
| -- | ------- | --------- |
| ✅ H21 | `host` | User silence past `T_idle` arms the host and emits **nothing** on the wire. |
| ✅ H22 | `host` | Contact disarms; the `[armed_at, disarmed_at)` interval is retained (level-triggered, not monotone). |
| ✅ H23 | `host` | A partitioned armed minority produces no vote and no tx; closing still needs finalization quorum. |

### 7.6 Container (log plane)

| ID | Behaviour |
| -- | --------- |
| ✅ H26 | Two chats seed `F` (start is hashless; confirm/finish ride chat 2). Then `Interval` of quiet — extra chat in that wait substitutes `discharged_by_inference`. Heartbeat cadence visible in logs and as a `heartbeat_opened` count on `/v1/debug/heightsync`, turns complete, **zero** probe traffic; `/v1/debug/heightsync` lists the escrow with its peer rows; the sealed-anchor or empty-height counters eventually move (H44/H45 smoke). Compose seed does not raise `F`; stretching the timeout does not help a floorless session. |
| ✅ H27 | Same two-chat floor seed, wait for `heartbeat_opened`, then one host stopped: degraded turns, bounded probe traffic, arming only after `T_idle` of user silence; the abandoned or degraded turn count on `/v1/debug/heightsync` rises (H43). |
| ✅ H40c | After a stopped host goes past `F`, claim age rises and spread does not silently shrink. |
| ✅ H42c | Stamped traffic keeps the `heartbeat_opened` count on `/v1/debug/heightsync` from moving, and a quiet interval after it opens the next heartbeat. |
| ✅ H47 | Once the escrow has no live session, no height-sync series is left; while live, no series carries both an observer and a subject slot (H48). |

### 7.7 Gateway chain follower (spec §6, attack 27)

The gateway is a courier. `DEVSHARD_GATEWAY_CHAIN_ORACLE` (default **off**) may start a Comet/failover follower as `HeightSyncLogOracle` only. It MUST NOT feed `Decide`, skip the seed, or become an originator. See [`HEIGHT_SYNC_PROTOCOL_PROPOSAL.md`](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md) §6.

| ID | Package | Behaviour |
| -- | ------- | --------- |
| ✅ H105 | `cmd/gateway/heights` | Flag unset: `NewOracle` builds no follower even with a Comet RPC source set; the scheduler source stays `PeerTipOracleSource`, so empty peer tips ⇒ `Decide` emits Omit, never a gateway-minted Anchor. |
| ✅ H106 | `user` | Flag on + local `Latest()` succeeds + peer tips empty: `Decide` still Omits; `WaitHeightSeed` still waits / 503s; the local tip does not count toward `seeded`. |
| ✅ H107 | `user` | Flag on + seed quorum: outbound Anchor keeps `OriginatorSenderID` from the host blob; `HeightSyncEvidenceFor(host, h)` returns that blob; no attestation is stored under a gateway identity. |
| ✅ H108 | `cmd/gateway/env` | `true` / `1` / `on` enable the follower; unset / `false` / `0` / `off` and invalid values fail closed (follower off). |

---

## 8. Planned: Strong mode (LightBlock + VerifyCommit)

Spec: [`HEIGHT_SYNC_PROTOCOL_PROPOSAL.md`](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md) §"Strong mode" and §"Confirmation API".

Strong mode adds `LightBlock`-equivalent proofs (validator-quorum binding), the `|Δ| > D` escalation rule, and the `(C-strong)` / `(C-hybrid)` confirmation rules.

### Unit (planned)

- ⏳ Protobuf field 9 (`light_block`) survives encode/decode.
- ⏳ `proof_type = cometbft-light-block-v1` round-trips.
- ⏳ A non-empty `light_block` with Anchor `proof_type` is rejected.
- ⏳ Cadence-emit logic treats Strong as a stricter Anchor.
- ⏳ Producer cache `[tip − K, tip]` builds and serves proofs, refuses heights outside the window and applies its retention.
- ⏳ Honest header + commit verifies.
- ⏳ A flipped signature byte fails ecrecover.
- ⏳ `chain_id` must match the pinned set.
- ⏳ `mainnet_block_hash` must match `hdr.BlockID`.
- ⏳ `validators_hash` must match the validator-set Merkle root.
- ⏳ Accumulated power must be strictly `> 2/3` of total.
- ⏳ `|H − local_aligned| > D` Anchor ⇒ INVALID (`strong_required`).
- ⏳ Bad `LightBlock` ⇒ INVALID (`strong_proof_invalid`).
- ⏳ Carry-forward outside `D` is always INVALID.
- ⏳ Producer-side escalation table: Strong above `D`, Anchor within `D`, and forced Strong overrides `D`.
- ⏳ Forced turns with `StrongRequired = true` emit Strong sections.
- ⏳ Per-recipient max-aligned tracking drives producer escalation.
- ⏳ Courier verifies Strong responses; invalid proofs drop.
- ⏳ Receiver wiring + audit + metrics: a Strong anchor is recorded, and a missing required Strong section or an invalid proof is rejected.
- ⏳ Evidence API serves cached Strong proofs and returns nothing outside the cache window.
- ⏳ Anchor without `LightBlock` is INVALID under a `StrongRequired` forced turn.
- ⏳ DEFERRED_FAIL evidence with a Strong-verified canonical header exonerates the carrier.
- ❌ Cancelled: Envelope confirmation rules withdrawn; Strong is optional LightBlock verification, not `IsStrictlyConfirmed`.

### In-process e2e (planned)

- ⏳ S1: Peer-aligned height far ahead of receiver ⇒ producer emits Strong on the very first request; receiver classifies `VALID_STRONG`.
- ⏳ S2: Inside `D = 2`, sender emits Anchor; no Strong overhead.
- ⏳ S3: Host emits Strong on a sync-turn response; courier verifies + caches; next request carries originator metadata at full trust.
- ⏳ S4: Server-hook flips a `light_block` byte ⇒ classification `INVALID(strong_proof_invalid)`; metric increments; tip not cached.
- ⏳ S5: A verified `LightBlock` is accepted as cryptographic height evidence (not envelope quorum).
- ⏳ S6: `(C-hybrid)`: quorum-first vs strong-first; monotonicity holds in both orders.
- ⏳ S7: Pinned validator set rotates out: confirmed heights remain confirmed; new heights wait for the new set.
- ⏳ S8: Carry-forward Anchor outside `D` is INVALID even with valid origin signature; `strong_required_rejected_total` increments.
- ⏳ S9: Optional Step 3b: same bytes presented under wrong epoch's set ⇒ INVALID.
- ⏳ S10: Receiver's follower is stale; Strong proof verifies against the pinned set without a live follower; height advances.
- ⏳ S11: Receiver's follower later confirms canonical hash differs from carrier's claim; evidence packet carries originator signed blob + receiver `LightBlock` ⇒ mock dispute returns DISPUTE_ORIGINATOR.
- ⏳ S12: Forced turn with `StrongRequired = true`: receivers reject any envelope that lacks `LightBlock` for the duration of the turn.
- ⏳ `D = 0` and no `StrongSource` ⇒ behaviour is identical to Anchor mode.
- ⏳ Host cannot build proof for `h` (outside cache window) ⇒ scheduler Omits outside sync turn; metric `strong_unavailable_total` increments.

### Container e2e (planned, Phase E)

- ⏳ One `heightsyncd` is reconfigured to advance ahead; courier escalates; Loki + Prom assertions.
- ⏳ Mutated proof on the wire ⇒ Loki classification line + counter increment.
- ⏳ `devshard_heightsync_confirmed_height_strong` gauge increases monotonically as Strong proofs land.

---

## 9. Attack-scenario coverage

| Attack | Mitigation in protocol | Scenarios |
| ------ | ---------------------- | --------- |
| Host signs wrong `(H, hash)` | Audit + deferred-hash check; `DISPUTE_ORIGINATOR` evidence; cPoC slash via verifier vote quorum on local oracles | ✅ §4 cheating trail; ⏳ S11 |
| Carrier strips originator metadata | Sync-turn receiver expects originator on cadence; freshness gate forces fresh attestation; carrier becomes the cryptographic signer (DISPUTE_CARRIER) | E1 |
| Carrier replays old originator section | Freshness gate `F` rejects with `stale_origin`, including a missing timestamp on carry-forward; metric + audit dispute_carrier | E3, E8, H67, H77 |
| Carrier sends bogus hash with valid framing | Audit ring keeps verbatim bytes; eventually DISPUTE_ORIGINATOR with stored signed blob | E10, §4 cheating trail |
| Host returns invalid `sender_signature` on response | Drop tip + `origin_sig_invalid_total`; no cache, no carry, no slash (reputation handles persistent offenders) | E9 |
| User claims height well above its true follower (light path only) | Receiver classifies via `InboundTrust`; without Strong, audited as `untrusted_peer`; with Strong, `\|Δ\| > D` ⇒ INVALID(`strong_required`) | ✅ §3 (peer tip ahead of the oracle is held pending); ⏳ S1, S8 |
| Cross-session originator equivocation | Per-`V` audit ring + downstream dispute layer; full dispute wiring deferred | ✅ §4 cheating trail (audit ring only) |
| Lost mainnet feed mid-session | `Latest()` fails ⇒ sync-turn **Omit**; recovery resumes; never crashes. Long block time alone ⇒ **degraded Anchor** (`tip_stale_after_ms`), not Omit | ✅ §4 feed stop and recovery, ✅ §2 quiet oracle |
| Validator-set rotation (Strong) | Pinned + epoch-bound check (Step 3b); monotonic `confirmed` does not regress | ⏳ S7, S9 |
| Tampered `LightBlock` on the wire | Step 2/3/5/6 of CometBFT verification | ⏳ S4 |
| User never heartbeats on a quiet session (spec attack 14) | Heartbeat is mandatory in *height* cadence; after `T_idle` served-nothing hosts arm close-ready and finalization closes via `USER_TIMEOUT` | ✅ H1, H21 |
| User omits a host's ack, or the host never sent one (15) | `Diff` cannot distinguish the two; the probe fetches a height so alignment continues but attributes nothing; arming keys on user **silence** | ✅ H16, H17, H18 |
| `sync_vector` contradicts the log (16) | The vector is covered by the user's diff signature, so `ACKED` against a log without that ack is self-contradiction; other statuses stay inconclusive | ✅ H15 |
| Host never acks (down / broken oracle / refusing) (17) | Turn goes `degraded` identically for every verifier; probe returns `HEIGHT` or `UNREACHABLE`; omission unattributed either way | ✅ H7, ✅ H17, H18 |
| Host's ack contradicts its own response Anchor (18) | L4 self-contradiction under one identity ⇒ `DISPUTE_ORIGINATOR` on sight, no oracle lookup, mark persisted verbatim | ✅ H12 |
| Host reports `SYNCED` with a stale oracle (19) | L6 reconciliation ⇒ `DEFERRED_FAIL`; the honest alternatives carry no penalty, so lying is strictly worse | ✅ H14 |
| Repair-probe amplification (20) | One probe per `(turn, slot)` per prober, one HEIGHT per `(turn, requester)` per responder, `R_max` per `Interval` both sides, unknown-turn reject before the oracle, stagger, backoff, zero probes on the healthy path, armed hosts stop | ✅ H19, H20, H68, H69 |
| Partitioned minority tries to close a healthy escrow (21) | Arming emits nothing; closing needs finalization's `2f + 1`; unarmed hosts reject `USER_TIMEOUT` | ✅ H23 |
| Drip-fed late acks to fake a complete turn (22) | Late acks count for height only, never clear `degraded`, and never clear `complete` either — a settled turn is history in both directions. Lateness is judged on the ack's own host-signed stamp, which the sequencer cannot backdate; arming keys on `last_signal_height` toward this host | ✅ H8, ✅ H60 |
| Sequencer rewrites a host's stamp on `MsgConfirmStart` (23) | The pair lives in `ExecutorReceiptContent` and is copied into the rebuilt content before recovery, so any edit fails `executor_sig` | ✅ H28 |
| Stamp regression to widen a band or backdate a duration (24) | L0 against `F(m)` for every Diff-resident height, L0b within one executor; both pure functions of `Diff` | ✅ H13d, ✅ H13f, ✅ H13g, ✅ H13h, ✅ H30 |
| Floor poisoning — an implausibly high reference height no honest producer can clear (24b) | The defence is **who signed**, not how far: a self-signed sequencer stamp never becomes logical time (`MARK(height_unbacked)`, §10.3.1), and a host-signed height had to clear `\|Δ\| > D` ⇒ Strong at envelope admission, which is far tighter than any log-side distance bound could be. The old `W_conf` raise cap, its `Q` corroboration, the `FLOOR_OUT_OF_BAND` mark, and the producer's omit escape are all **removed** — they broke honest repair worse than they slowed the attack. The diff itself still applies: L0 asks only `≥ F(m)`. A host-signed lie that does become `F` is 24f | ✅ H54, ✅ H55, ✅ H56, ✅ H13h, ✅ H13g, ✅ H12 |
| Dirty floor after L6 — a garbage host-signed pair became `F`; L6 later fails it (24f) | L6 names the originator and does **not** rewind `F` (lagging oracles must not split). Producers keep carrying it at any distance, so the escrow stays live while logical time stays dirty. **Phase F** MUST clean the floor without `INVALID` | ⏳ H109 |
| Divergence itself used as a liveness weapon — a lagging host makes every diff carrying its stamp INVALID (24c) | The producer rule is always satisfiable (`F(m)` is already in the log), so a diverged host can serve without lying; `sync_state` and the envelope anchors record the gap, and no log-plane verdict rests on it. A verdict that a lagging host cannot avoid would be a DoS against the escrow | ✅ H50, ✅ H52, ✅ §4 courier mode (roster `1000/998/500/5`) |
| Reorg wedge — the chain reorgs below the floor, so nobody holds a first-party height that clears it (24d) | The floor never falls, and does not need to: carriers keep the escrow applying diffs while the live branch is below it, L6 attributes the stale pair to the floor's author rather than to the carriers, and stamping is first-party again once the live branch passes it. Depth is irrelevant — carrying has no distance escape, so a deep reorg does not stall stamping either | ✅ H57 |
| Splitting the floor by refusing a diff at admission (24e) | The floor folds applied diffs and nothing else, so an L5a refusal — which the same diff would not even face when it arrives by catch-up — cannot make two verifiers disagree about `F(m)` or about any later L0 verdict | ✅ H58 |
| Pre-signing a future height (25) | `observed_block_hash` cannot be produced for an unmined block; L6 never confirms the pair | ✅ H13e |
| Replay-time invalidation of an honest session (26) | Only pure-`Diff` checks may invalidate; L5a is admission-only and L4 is skipped without an envelope | ✅ H13a, H13c |
| Gateway mints `(H, hash)` from its own chain read (27) | Courier scheduler (`PeerTipOracleSource`); `DEVSHARD_GATEWAY_CHAIN_ORACLE` default off and log-oracle only; seed still required so disputes name a host | ✅ H105, H106, H107, H108 |
| dapi unavailable or too old to serve `/block/*` | Failover to the direct-chain adapter (hash-only); a missing or down dapi degrades capability and never fails a session | ✅ D4, ✅ D5, ✅ D7, ✅ D10, ✅ D11 |

---

## Maintenance notes

- When a new behaviour lands, add a one-line statement to the appropriate section above.
- When a planned behaviour (⏳) lands, flip its status to ✅ and keep the row in place — the catalog is the historical record.
- When a behaviour is withdrawn, mark it ❌ for one milestone, then drop it.
- Protocol-level "what does this mean" lives in [`HEIGHT_SYNC_PROTOCOL_PROPOSAL.md`](./proposals/HEIGHT_SYNC_PROTOCOL_PROPOSAL.md); do not duplicate spec text here.
- Planned rows in §6 and §7 keep the plan's `D*` / `H*` identifiers. When one lands, flip ⏳ to ✅; keep the identifier so the plan and the catalog stay joinable.
- A new log-plane check needs a row in §7.2 **and** a statement of its tier (pure `Diff`, same-exchange edge, or deferrable oracle). A check that can invalidate a diff without frozen inputs is a bug, and H13a / H13c cover it.
