# Devshard v7 inference chain

Pull request for `devshard/v7-inference-chain` into `upgrade-v0.2.18`: https://github.com/gonka-ai/gonka/pull/2092

This branch lands the inference-chain half of devshard v7 on the `0.2.18` upgrade. Devshard runtime, gateway, and host binaries stay off this branch. The commit history is long because the branch also absorbed `upgrade-v0.2.17`, `main`, and later `upgrade-v0.2.18`. The diff against `upgrade-v0.2.18` is the v7 chain work.

## Merged into this branch

| PR | What landed |
| --- | --- |
| [#1794](https://github.com/gonka-ai/gonka/pull/1794) | Pass-count policy per protocol name |
| [#2174](https://github.com/gonka-ai/gonka/pull/2174) | Warm-key log and host-event feed |
| [#2038](https://github.com/gonka-ai/gonka/pull/2038) | Trim `InferenceUrl`, reject a blank worker key |
| [#2140](https://github.com/gonka-ai/gonka/pull/2140) | Pay the participant when a claim recipient is blocked |
| [#2245](https://github.com/gonka-ai/gonka/pull/2245) | Freeze `heightsync_timeout_clock` onto new escrows |
| [#2345](https://github.com/gonka-ai/gonka/pull/2345) | Cancelled and failed host counters |
| [#2285](https://github.com/gonka-ai/gonka/pull/2285) | Skip revoked or foreign settlement signatures |
| [#2372](https://github.com/gonka-ai/gonka/pull/2372) | Clone epoch data in broker node snapshots |
| [#2142](https://github.com/gonka-ai/gonka/pull/2142) | Seed escrow slots from the creation block |
| [#2393](https://github.com/gonka-ai/gonka/pull/2393) | Signed per-slot `assigned` counts |
| [#2403](https://github.com/gonka-ai/gonka/pull/2403) | Mainnet height and hash anchor on escrow create |
| [#2373](https://github.com/gonka-ai/gonka/pull/2373) | Validate the trimmed `InferenceUrl` |
| [#2424](https://github.com/gonka-ai/gonka/pull/2424) | Freeze chat-frame join and sign-every at create |
| [#2408](https://github.com/gonka-ai/gonka/pull/2408) | Tape thresholds on the model record |
| [#2404](https://github.com/gonka-ai/gonka/pull/2404) | Warm-key log hardening and authz hooks |
| [#2514](https://github.com/gonka-ai/gonka/pull/2514) | v7 fees from signed Start counts |
| [#2531](https://github.com/gonka-ai/gonka/pull/2531) | Warm-key log hardening and authz grant hooks |

Still open against this branch, and not included here: [#2470](https://github.com/gonka-ai/gonka/pull/2470) (token allowances). [#2294](https://github.com/gonka-ai/gonka/pull/2294) was closed; [#2424](https://github.com/gonka-ai/gonka/pull/2424) replaced it.

Two source descriptions no longer match the branch. [#2424](https://github.com/gonka-ai/gonka/pull/2424) says the sign-every default is 13; the compiled default is 61. [#2174](https://github.com/gonka-ai/gonka/pull/2174) describes a post-handler writer and an EndBlock expiry walk; [#2404](https://github.com/gonka-ai/gonka/pull/2404) moved writes to authz hooks and left expiry on `expires_at`.

## Settlement pass counts

Settlement scoring is chosen per protocol name, `state_root_and_protocol_version`, from a policy row in the store. The row survives `MsgDeleteDevshardApprovedVersion`, so a later re-approval with an omitted `pass_count` keeps the same scoring mode. A name with no row scores as `DERIVED`. An empty allowlist is still permissive about which names may settle.

Two counts are computed at settle:

- derived: `assigned − missed − invalid`
- sampled: `min(HostStats.validated, 2 × finished × validation_rate_bps / 10000 + 2)`

`finished` above `completed` is rejected for every policy. The sampled cap uses `finished`, bounded by `completed`.

| Policy | Verification | Punishment written to `ValidatedInferences` |
| --- | --- | --- |
| `DERIVED` | `missed ≤ assigned`, `invalid ≤ completed`, `finished ≤ completed`. `validated` may be omitted. | Always derived. `apply_sampled_pass_count` is ignored, and sampled is never logged. |
| `SAMPLED` | The derived checks, plus `validated ≤ completed × slots`. Omitted `validated` is 0, so older payloads still verify. | Derived while `apply_sampled_pass_count` is false. The capped `validated` count when that flag is true. Sampled is always logged, and the log warns when derived exceeds the SPRT cap. |

`apply_sampled_pass_count` is chain-wide and defaults to false. It changes punishment for `SAMPLED` names only. Devshard binaries do not read it.

Governance writes `pass_count` on `MsgPutDevshardApprovedVersion`:

- omitted or mistyped on a new name records `SAMPLED`
- omitted when a policy already exists keeps the stored value
- omitted for an already-approved name that has no policy row yet keeps `DERIVED`
- an explicit `SAMPLED` or `DERIVED` overwrites
- JSON accepts the proto names, case-insensitive `derived` / `sampled`, and `1` / `2`. Any other value is treated as omitted rather than failing the transaction. Out-of-range numeric values do not wrap into `SAMPLED` or `DERIVED`. Those JSON names, `1`/`2`, and the no-wrap guarantee are JSON-only; the typed enum path already holds an int32 and maps any value other than UNSPECIFIED, SAMPLED, or DERIVED to UNSPECIFIED.

The v0.2.18 handler stamps every already-approved name that has no policy row as `DERIVED`. Names approved before `pass_count` existed, including mainnet v4.1 and v4.2, stay `DERIVED`. The handler does not turn `apply_sampled_pass_count` on.

`MsgUpdateParams` does not change `apply_sampled_pass_count` or `heightsync_timeout_clock`. An omitted proto3 bool would otherwise be stored as false. A request whose values differ from stored is rejected. Those switches use `MsgSetApplySampledPassCount` and `MsgSetHeightsyncTimeoutClock` under the genesis-guardian permission. Each flip emits `apply_sampled_pass_count_set` or `heightsync_timeout_clock_set` (D1, 2026-12-21).

Store prefixes: version policies are prefix 120, the warm-key log is 121, and the live warm-key index is 122. Prefixes 117–119 belong to v0.2.17. Prefix 116 stays unused. The next-id counter is a string key, so seeding does not walk `stats/` records.

## Host stats, assigned counts, and fees

`DevshardHostStatsProto` and `DevshardSettlementHostStats` now carry:

- `validated` (7) and `finished` (8)
- `cancelled` (9) and `failed` (10)
- `assigned` (11), for numeric protocol majors v7 and later

A zero value stays omitted, so a settlement from a binary that does not send the new fields keeps the previous hash. A non-zero value changes the settlement hash the same way the devshard root changes. The settle CLI JSON carries the same fields. Epoch host-stat aggregation adds `validated` and `finished`. Cancelled and failed participate in the settlement hash; `assigned` also enters v7 accounting.

`devshardversion.UsesAssignedCount` is true for numeric tags whose leading major is 7 or later (`v7`, `7.1`, `v7r2`). Named tags and tags below v7 keep legacy accounting.

For a legacy tag, a nonzero `assigned` is rejected, and the nonce-derived per-slot count remains the assigned count used for miss and invalid bounds.

`ValidateDevshardSettlementAccounting` requires strictly increasing `host_stats` slot ids for every tag, including legacy and named tags, so the existing remainder payout cannot be steered by permuting the list. The state root is already order-independent.

For numeric v7 and later, `ValidateDevshardSettlementAccounting` requires:

- stats for every slot
- no duplicate slot ids
- `assigned` no greater than the routing upper bound for that slot
- `missed ≤ assigned` and `invalid ≤ assigned − missed`
- `fees = create_devshard_fee + sum(assigned) × fee_per_nonce`, with checked arithmetic
- `sum(cost) + fees` no greater than the escrow amount

A stored zero create fee or per-nonce fee resolves to `10_000` and `1_000`. Create, settlement verification, and runtime bind use that same rule. Create snapshots the resolved fees onto the escrow, so a later governance change does not rewrite that escrow. `MsgCreateDevshardEscrow` refuses an amount below the resolved create fee.

`VerifyDevshardSettlement` calls the shared accounting check after quorum, then applies the pass-count checks. `inferenced tx inference settle-devshard-escrow` reads the escrow and runs the same check before broadcast. `--offline` skips the query. `--generate-only` still validates when the node is reachable.

After upgrade, a v7 settlement whose `Fees` still follow the old per-diff rule is rejected.

## Settlement signatures

Devshard binds a host's warm key on first use and keeps it for the life of the escrow. The chain checks each signer against the live authz grant when the settlement is submitted.

A signature that recovers to neither the slot address nor a granted warm key is skipped. It does not count toward quorum, and verification continues. Duplicate slots, out-of-range slots, signatures of the wrong length, and recovery failures still reject the message. If the remaining signatures are below quorum, settlement fails with `insufficient quorum`.

A revoked or expired grant used to reject the whole settlement even when the other signatures already met quorum. Retries resubmitted the same set, the settlement window closed, and prune split the deposit across the slots with no refund of the creator's unspent remainder.

## Escrow create

New escrows freeze these values at create:

- `heightsync_timeout_clock`. False, the default, keeps legacy wall `started_at` / `confirmed_at`. True selects stamp and header time. Existing escrows without the field decode as false. A genesis-guardian operator flips the param for future creates with `MsgSetHeightsyncTimeoutClock`. Live escrows stay on the clock they were created with (D1, 2026-12-21).
- `chat_frame_join` and `chat_frame_sign_every`. Zero falls back to the compiled defaults, 5 and 61. Values above the caps, 64 and 4096, fail validation. Sign-every is a content-token count, not a chunk count. These fields are set through `MsgUpdateParams`.
- resolved create fee and per-nonce fee
- `mainnet_anchor_height` and `mainnet_anchor_hash`, the creation block height and consensus hash. The runtime uses this pair as its initial trusted checkpoint for mainnet height proofs.

Slots are seeded from the current block hash, which includes the create transaction, rather than from the previous app hash. Escrows stay immediately queryable. Settlement in the creation block is rejected, so a create-and-settle transaction cannot roll back an unfavorable draw. Later settlement, gas simulation, and creating a replacement while settling an older escrow remain supported. Existing escrows keep their stored slots and seeds. A block proposer can still influence the seed through block contents or transaction ordering.

Field numbers on `DevshardEscrow`: `heightsync_timeout_clock` is 19, the mainnet anchor is 20 and 21, `chat_frame_join` is 22, and `chat_frame_sign_every` is 23. On `DevshardEscrowParams`, `apply_sampled_pass_count` is 19, `heightsync_timeout_clock` is 20, `chat_frame_join` is 21, and `chat_frame_sign_every` is 22.

## Warm-key log

The chain keeps an append-only warm-key log. Each grant of the claim-rewards marker gets one entry: granter, id, grantee, grant height, revoke height, expiration, and how it ended. Ids increase per granter from 1. An entry is ended, never deleted, when the grant is revoked or replaced. Expiration stays on `expires_at_unix` and is not an end event. A grant is expired when that time is strictly before the block time, matching authz. A far-future expiration is capped at `math.MaxInt64` Unix nanoseconds in the log; authz keeps the original timestamp.

`WarmKeyEntry(granter, id)` and `WarmKeyLog(granter)` stay readable after the grant ends, so a host can confirm a binding by id later.

Writes use the authz grant hooks from the pinned cosmos-sdk, currently `v0.55.2-ps3`. `AfterGrantSaved` records a marker grant for a selected participant, including the current epoch and the upcoming epoch. A grant from an account that is not selected is ignored, except that replacing a previously logged binding still retires the old entry. `AfterGrantDeleted` ends the live entry on revoke. Authz deletes an expired grant without calling `DeleteGrant`, so expiry does not end the log entry. Group execution and governance execution go through the same hooks. A failed group execution leaves the log unchanged.

Inference consensus version 16 runs migration 15, `SeedWarmKeyLog`. The seed reads only the authz prefixes of selected participants, including an upcoming set already formed. It pages `GranterGrants` by 100, decodes authorizations with the SDK codec, and preserves ids already recorded by the hooks. At the end of PoC validation, `SeedNewWarmKeys` reconciles only participants joining or rejoining the upcoming set. A seed error fails the block. After the last page, grants that are no longer live are closed. A repeated seed keeps existing ids and grant heights.

`warm_key_granted` and `warm_key_revoked` events carry each change. A replace writes revoke, then grant, and the new id is the next one.

## Host events

`GetHostEvents` now emits:

- `WARM_KEY_GRANTED`
- `WARM_KEY_REVOKED`
- one `BLOCK` event per committed height, appended after that height's other host events

`after_height` applies only when `cursor` is 0. A nonzero cursor ignores `after_height`, so a retry of the previous sequence still returns that event. `needs_reset` is set on a generation mismatch, or when the cursor has fallen out of the retained window.

The feed keeps the current epoch and the previous one. The chain removes devshard escrows through `currentEpoch - 2`, so epoch `N-2` must not stay in the feed. A restart would otherwise replay `ESCROW_CREATED` rows whose `GetEscrow` returns not found.

A newly started epoch is labeled from the chain. The feed can wake before `LatestEpoch` moves, so a height in the new epoch is stored under that epoch rather than the previous one.

The feed writes the head marker when it is caught up, or every 64 committed heights, and does not fsync the directory. The store commit stays the durability anchor (D4, 2026-12-21).

dapi requires a host-event store at startup. `DAPI_HOST_EVENTS_STORE` selects `sqlite` (the default) or `postgres`. Startup fails if the store cannot be opened.

`inferenced init` on a new home sets `rpc.max_subscriptions_per_client` to 10, enough for NewBlock, the two escrow filters, and the two warm-key filters on one socket. Init against an existing `config.toml` leaves that file as it was.

The devshard client that consumes this feed is not on this branch.

## Models

`Model` and `MsgRegisterModel` gain `tape_flip_rate` and `tape_end_gap_limit`, both `Decimal`. They are the thresholds of devshard's seeded-sampling validation: the honest share of positions off the winner, and how far behind the winner the token that ends an answer may be, in logits.

`ValidateBasic` holds `tape_flip_rate` to `[0, 1)` and `tape_end_gap_limit` to a non-negative value, the bounds devshard holds an operator's settings to. An unset field keeps devshard's built-in value. A re-register that omits `tape_flip_rate` or `tape_end_gap_limit` keeps the stored values (D5, 2026-12-21).

The v0.2.18 handler writes the built-in values into models the chain already has:

- `deepseek-ai/DeepSeek-V4-Flash-0731`: flip rate 0.08
- `MiniMaxAI/MiniMax-M2.7`: flip rate 0.08
- `zai-org/GLM-5.3-Flash`: flip rate 0.09
- end gap limit 10 for each of those models

A model the chain does not already have is not created. The handler returns a store error from that write and logs each skipped model id (D5, 2026-12-21). The epoch model snapshot is the whole record, so the fields are present from the first epoch formed after the upgrade. Decentralized API does not carry the fields; devshard reads the model snapshot from the chain.

## Participant messages and claim recipients

`SubmitNewParticipant` stores `strings.TrimSpace` of `InferenceUrl` on create and on update. A whitespace-only URL follows the empty-string rule and does not replace a live address. `ValidateBasic` runs the SSRF check on that trimmed value, including Unicode spaces that `url.Parse` accepts inside a host. A padded public URL that used to fail `url.Parse` is now accepted and stored trimmed. The same trimmed check applies to the deprecated `MsgSubmitNewUnfundedParticipant`.

A whitespace-only worker key is rejected on both participant messages. The previous check ran only when the trimmed key was non-empty, so `"   "` was accepted and could overwrite a live `WorkerPublicKey`.

`MsgSetClaimRecipients` rejects a recipient blocked by the bank. Allowed module accounts such as `gov` are still accepted. `ResolveClaimRecipientAddress` falls back to the participant address when a stored recipient is blocked. That covers settle, prune, and claims, including overrides already in state and changes of the blocked set across upgrades. The check runs only when an override exists. Other payout errors still revert.

## Also on this branch

- Broker `GetNodes` returns a snapshot whose epoch model and ML-node maps are cloned, including the protobuf values inside those maps. A later update to live node state cannot change a response already returned.
- `devshardctl` keeps the v0.2.17 phase-gate client stub and adds the warm-key query stub, so the tool still compiles.
- The proto-generation workflow installs the Go version from `inference-chain/go.mod`, because Ignite runs `go mod tidy` with `GOTOOLCHAIN=local+path`.
- The v0.2.18 handler also keeps the upgrade steps that arrived with `upgrade-v0.2.18`: unwrap ICS-29 channel versions, sweep the feeibc balance, run module migrations, and enable the governance fee group after those migrations.
- Four join configs: `deploy/join/node-config-deepseekv4flash0731-B200-nvfp4-decode-max.json`, `...-B200-nvfp4-prefill-max.json`, `...-B300-nvfp4-decode-max.json`, and `...-B300-nvfp4-prefill-max.json`.
- `CreateEmptyUpgradeHandler` no longer writes `vm["capability"]`. v0.2.18 unregisters the capability module, so the old type assertion would panic on nil.
- The empty `handleMaintenanceLifecycleEvents` stub is deleted.

## Out of scope

- Devshard runtime, gateway, and host binaries, including the consumers of chat-frame params, height-sync clocks, tape thresholds, assigned counts, and the host-event feed.
- Turning `apply_sampled_pass_count` or `heightsync_timeout_clock` on.
- Open pull requests still targeting this branch: #2470.

## Rollout

Ship this chain support before creating v7 escrows with the gateway and host binaries that charge one fee per Start and sign `assigned` counts. After upgrade, a v7 settlement whose `Fees` still follow the old per-diff rule is rejected. After upgrade, `host_stats` slot ids must be strictly increasing for every tag, including legacy and named tags; a hand-built unsorted settlement that verified before the upgrade is rejected. Numeric tags below v7 keep legacy accounting. Leave `apply_sampled_pass_count` off until operators want sampled counts used for SPRT. Leave `heightsync_timeout_clock` off until stamp clocks are trusted for new escrows.
