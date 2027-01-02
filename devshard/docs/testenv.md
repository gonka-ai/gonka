# testenv: constraints to keep when changing it

The testenv stack, its mocks, the Docker scenarios and the load-test judge encode rules that the code alone does not show. A change that breaks one of them usually still compiles and passes unit tests, then fails a stack run or, worse, makes a run pass for the wrong reason. The design of the stack is in [testenv-v2.md](./testenv-v2.md) and the scenario catalogue in [scenarios.md](../testenv/docs/scenarios.md).

## Identity, replicas and slots

`config.yaml` feeds both mock-chain (the chain seed) and `gencompose` (hosts, users, network).

- **`KEY_NAME` is the identity.** Hosts that share one are replicas of a single participant. Slots, the router pool and the participant roster follow the name, not the container count. Tests: `TestThreeReplicasOfOneIdentity`, `TestOnChainHostCount_DistinctKeyNames`, `TestValidate_SlotsCountOnChainIdentitiesNotContainers`.
- **`stampKeyNames` resolves every name before it assigns one.** Resolution reads the roster, so writing names while iterating would let a later host inherit from an already rewritten one. It must stay idempotent. Test: `TestStampKeyNames_MakesGroupingExplicit`.
- **Multi mode places slots only on distinct identities** (`assignSlots`), never on a replica that owns no key. Lease scenarios need a solo identity that executes and a replicated participant that validates, and one identity never validates its own work. Tests: `TestAssignSlots_MultiTwoHostsHAOwnsAllSlots`, `TestAssignSlots_MultiFourHostsHAPlusTwoSolos`.
- **`inVersiondPool` and `versiondHosts` read the same list** (`config.RouterPoolHostIDs`): the replicas of the first replicated identity, or every host when none is replicated. Solo participants are reached by their own `InferenceURL`. `routingActivationMinReady` is 2 when the pool has more than one host.
- A host whose identity has more than one replica is declared `ha`, because a sibling can serve the same escrow.

## Generated compose and seed

- A host's `env` replaces the default of the same key, because YAML rejects duplicate keys. A few keys are fixed and rejected. Tests: `TestWriteCompose_PerHostEnvGolden`, `TestWriteCompose_PerHostEnvRejectsFixedKey`.
- Refusal, execution and header-clock settings apply to the params and to every seeded escrow, so the escrow that is live at boot has them. An unset header clock is the legacy wall clock. Tests: `TestFromFile_HeightsyncTimeoutClock`, `TestApplyHeightsyncTimeoutClockBindsTheEscrow`.
- A model mix needs one escrow per model, because the escrow `model_id` is the gateway runtime identity. Test: `TestWriteCompose_MultiModelEscrows`.
- With per-participant Postgres each identity has its own database, shared by its replicas. Test: `TestWriteCompose_PerParticipantPostgres`.
- Keyrings are materialised with enough newline-terminated passphrase copies that `gencompose` never prompts, and derived addresses must match the configured ones. Test: `TestFillConfig_MaterializesKeyrings`.
- Only the proxy overlay (`TESTENV_PROXY_OVERLAY`) puts a public proxy in front of the router, and then the pooled `InferenceUrl` is `http://proxy:8080`. By default peers dial `versiond-router:8080`, which speaks prior-knowledge HTTP/2 on the same listen as JSON.
- The load-test runner removes the `ipam` block and every `ipv4_address` line from the generated compose (`stripStaticNetworking`) so that Docker picks the subnet and runs cannot collide with an existing route. Keep the indentation of the template's network section in step with it: it matches exactly.
- `versiondDataDir` in `loadtest` must equal `VERSIOND_DATA_DIR` in the compose template; `devshardd` keeps payloads under `{data-dir}/payloads`.

## mock-chain

### gRPC face

- **The per-address `unavailable` participant mode answers `DeadlineExceeded`, not `Unavailable`.** `common/chain` reads `codes.Unavailable` as "gRPC is down" and moves every query to CometBFT RPC for 30 minutes, and the mock serves no such queries there. The switches that fault all escrow or all participant queries do answer `Unavailable`. Test: `TestMockChainGRPC_ParticipantUnavailableKeepsQueriesOnGRPC`.
- Auth and bank queries and the tx service are registered only when the RPC face is wired. The mock never refuses a transaction for lack of money.
- `GetNodeInfo` must answer the chain id as the network: the gateway reads it before signing anything.
- With RPC attached, a block has the same time and hash over gRPC as over CometBFT, so hosts that read either way stamp the same pair. Without it `GetBlockByHeight` is unimplemented. Test: `TestMockChainGRPC_BlocksCarryTheHashAndTimeTheRPCServes`.

### Headers and epochs

- Headers are fabricated and signed by one validator generated at start, so a light client that checks signatures accepts them. `NewBlock`, `/header`, `/commit`, `/validators` and `BlockchainInfo` must serve the same chain. Tests: `TestMockChainRPC_VerifiedHeaderMatchesNewBlockEvent`, `TestMockChainRPC_VerifierRefusesACorruptedCommit`.
- A header is built once and kept, and its time is at least one microsecond after the previous one. A burst of N fast-forwarded blocks therefore runs at most N microseconds ahead of the clock.
- Block intervals are deterministic with symmetric jitter, the same formula as `observer.Mock`. Test: `TestIntervalForHeight_DeterministicJitter`.
- `/testenv/epoch` with `advance=true` fast-forwards blocks to the next PoC start before it commits the transition. Every model snapshot is carried into the new epoch unless one is already set. Tests: `TestAdvanceEpoch_FastForwardsBlocksAndUpdatesNextPoc`, `TestApplyEpochAdvance_CarriesModelSnapshotsForward`, `TestApplyEpochAdvance_KeepsSnapshotAlreadySetForTheNewEpoch`.
- `ledgerface` is a package of its own because `txexec` imports `rpcface`, which imports `adminface`; folding it into `adminface` creates an import cycle. One message is admitted per transaction.

### Admin routes and store

- Publishing params stamps `params_block_height` with the current tip, or with the previous value plus one when the tip is not higher. Test: `TestPatchDevshardEscrowParams_PublishesAtChainTip`.
- Escrow queries can be faulted or made to answer `found=false`, as a node behind the create height does. Test: `TestMockChainGRPC_EscrowQueryAbsent`.
- The participant query mode (`ok`, `unavailable`, `absent`) is per address. Listing participants shows every seeded one whatever its mode, like the chain's active set, which changes only at an epoch boundary. A published participant group keeps everyone preserved unless the scenario names the set that leaves one out, and stays empty until published.
- Setting grantees keeps the warm-key log in step: a new live grantee gets an entry at the current height, a removed one is ended, and ids are assigned in a fixed order. Seeds that write grantees directly must call the log sync.
- The seeded timeout clock is written to the params and to every escrow, since the bridge binds escrow rows.
- The ledger lists transactions in commit order, and identical bytes broadcast twice appear once.

## mock-dapi

### Block feed and headers

- Header lookups come from the mock chain, so a host that asks for a height it never observed gets the hash and time its peers carry. Heights above the tip are not found. Test: `TestChainBlocksServeTheHashesTheChainCarries`.
- With `OmitBlockRoutes` it emulates a dapi without `/block/*`: `GetBlockHeader` and `ProveBlockPath` answer `Unimplemented`, while `/healthz` and `/versions` keep working.
- `GetHostEvents` is an append-only in-memory ring with the production cursor behaviour. Bumping the generation starts a new one at the current tip with no rows below it; stalling returns `Unavailable`. While the dapi client is stopped, new heights are not appended although the `NewBlock` subscription keeps running. Tests: `TestHostEvents_GenerationBumpNeedsResetOnce`, `TestHostEvents_StallSameGeneration`, `TestHostEvents_AfterHeightTable`.

### ML node pool

- `MOCK_ML_NODE_HOSTS` binds nodes to hosts and `MOCK_DAPI_HOST_ADDRS` maps caller addresses (IPs or DNS names) to host ids, so that an ML fault lands on one participant, as in production where each participant's dapi owns its nodes.
- Names are resolved lazily, because hosts start later with dynamic IPs. An unknown caller triggers a re-resolve at most once a second per IP while it stays unmapped, and a name that fails keeps its previous addresses. Test: `TestAcquireMLNode_HostsMappedByName`.
- A mapped caller with bound nodes draws only from them; every other caller shares the unbound nodes, or all nodes when none are unbound. Test: `TestAcquireMLNode_HostBoundPools`.
- The first attempt allows only the next node of the host's own rotation (`hostPools.scope`), because the round-robin cursor behind the params server is shared by all callers. When that node has no capacity (`ResourceExhausted`), or every pool node is excluded, the request falls back to the host's whole pool. Test: `TestAcquireMLNode_ChallengedHostExhausted`.
- `GET /testenv/host-stats` reports counts per host, including unmapped callers.

### Tracing and gateway stubs

- The W3C propagator is installed even when export is off, so an inbound `traceparent` reaches the acquire and release log lines. Logs default to JSON so the `stage` field is queryable in Loki, and the service name must match the compose label that Alloy stamps. Test: `TestMockDapiNodeManagerJoinsCallerTrace`.
- `gatewayphase` serves `/v1/epochs/latest` and current participants for the gateway's phase gate. It follows the mock chain unless a phase schedule (`MOCK_DAPI_PHASE_SCHEDULE`, `POST /testenv/phase`) overrides the phase; `Inference` blocks nothing. Test: `TestMockDAPI_GatewayPhaseFollowsChain`.
- Each stub participant has one ML node with PoC weight 10,000,000 (`participantPoCWeight`), while a published participant group defaults to 1000. The gateway scales token limits by weight, so lowering the stub weight throttles every scenario.

## mock-openai and mock heights

- `latency_ms` delays only Validate (non-stream JSON or an enforced-token replay). The stream first-token delay is a separate knob, so a lease can be held open while execution stays fast. Test: `TestLatencyAppliesToJSONNotStream`.
- TTFT and token-interval p99 settings turn the fixed delays into lognormal draws around the median, seeded by the seed mixed with the request body. A request gets the same delays on every run whatever the arrival order. Failure rates select requests by a hash of the body in the same way. Tests: `TestStreamJitter_ReproducibleUnderSeed`, `TestChatCompletions_DeterministicFailureRate`.
- Replies are padded to `max_tokens`, and stream options must not change the text. Logprob tokens are numeric ids: a validator rejects decoded-text tokens before the ML replay, and then no lease stays pending for a slow-ML scenario. Tests: `TestChatCompletions_StreamLogprobTokensAreNumericIDs`, `TestChatCompletions_HonestReplayPassesValidation`.
- The server drains the request body before it waits, so that a client hang-up cancels the request and frees its capacity slot. Test: `TestChatCompletions_HangReleasesSlotWhenClientGivesUp`.
- A paused stream holds after two content tokens, because a signed host forwards a token only when the next one arrives. The error-envelope fault answers HTTP 200 SSE with an OpenAI error and `[DONE]` and no content, as a vLLM engine failure does. An empty stream ends cleanly with no content.
- `mockheights` keeps the first stamp of a height; a lower height starts a new series. `ProgressAt` ages the clock so that tests need no sleep. Tests: `TestChain_RepeatKeepsTheFirstStamp`, `TestChain_LowerHeightStartsANewSeries`.

## Observability configs

High-cardinality ids (request, trace, escrow) must never become Loki labels in the Promtail or Alloy configs; they stay fields of the log line. Tests: `TestPromtailConfig_OnlyLowCardinalityLabels`, `TestAlloyConfig_NoHighCardinalityLabels`.

## Docker harness (`citest/harness`)

### Stack lifecycle

- A stack is a generated compose workdir under `testenv/`, removed on cleanup. Host ports are random Docker-assigned localhost ports, so runs coexist with other stacks. Restarting a service can move its published port.
- `Up` reuses built images and pulls missing hub images; `TESTENV_CITEST_BUILD=1` adds `--build`.
- **The gateway starts only after the router admits the version catalog** (`GET /{version}/healthz`). Its height-sync heartbeats begin as soon as the process is up, so an early start quarantines hosts. A router `/health` 200 is not admission.
- `StopService` passes a timeout (`composeFaultStopTimeout`), because versiond declares a 30-minute stop grace for operator evacuation and a fault injection must not wait it out. `StopServiceGracefully` reports the terminal state; exit 137 means Docker needed SIGKILL.
- Compose paths are rewritten for a workdir outside `testenv/`, including overlay mounts such as the proxy's. A wrong mount makes HAProxy exit and the proxy port is never published.

### Compose patching

- Patch helpers edit the generated file, either across all versiond services or inside one service block (a line indented by two or less ends the block), so a scenario can run two child generations side by side. Image pinning drops the `build:` block so that compose cannot overwrite the pin.
- `EnableHeightSyncCompose` copies the mock-dapi HTTP port out of the generated file. Do not hardcode `:9100`, which is usually not listening in citest.
- `PatchRouterHADeployment(false)` is not enough on its own: the router also detects several hosts at run time, so keep only one pool host usable and recreate the router.
- `LowerProxyRPCRates` must move the connection and session ceilings together: connection rules key direct clients, session rules key a PROXY client after its preamble. Tests rewrite ceilings only in the booted stack's copy.

### Readiness and waiting

- Waits assert on observable state, not on elapsed time.
- `WaitGatewaySessionSettled` gates only on pending and started records. Challenged records are already charged, and finished ones stay in the live map until auto-seal, so `live_inferences` is not a settle signal. Its 90 s bound covers the 60 s refusal timeout plus the vote.
- After a restart `RequireGatewaySessionStable` allows the producer nonce and durable tip to advance, since heartbeats run while a replica drains, but never to go backwards.
- A durable nonce is read by paging host diffs. A mempool length is not a catch-up signal.
- Session routes have no `/healthz`, so warm-up uses `/mempool`, which lazy-loads the host; warm each replica separately.
- Chat waits that expect failure make each attempt's body unique, and scenarios use unique prompts, because the gateway caches responses and a cache hit never reaches a host.

### Lease and fault helpers

- A released lease row may exist only briefly, so sampling polls while traffic is in flight and bounds each query (`leaseSnapshotExecTimeout`).
- Paused ML returns 503, which deletes the lease row. Use `SlowMockOpenAI` to hold one.
- `RequireMockValidationsPassed` fails a fault-free run on any invalid vote: lease waits cover an in-flight Validate only while every mock reply reaches the ML replay and passes it.
- `ChildClockFaultFile` must equal the testenv `devshardd` default, and the executor fault file names must equal those in `transport/executor_fault_testenv.go`. `TestenvAdminAPIKey` and `GatewayEscrowKeyEnv` must equal what `gencompose` renders.

### Observability profile

`TESTENV_OBS_PROFILE` (default `tempo-alloy`) selects the compose fragments, OTLP endpoint and trace backend. Alloy accepts one settings file, so the base and exporter files are merged. Tempo returns unpadded trace ids that are normalised to 32 hex characters, and a search that must cover a whole run asks for a large limit because Tempo returns the first matches, not the newest. Per-version metrics are scraped from each versiond, never through the sticky path, which may hit an idle replica.

## Stack scenarios (`citest`)

- Height-sync stacks need two identities or more. The default two-container stack is one identity that owns every slot, so stopping a replica proves nothing about an unreachable slot; stopping the solo identity does.
- The timeout-evidence and error-miss rosters need three distinct identities, so that two non-executor verifiers can exceed the vote threshold.
- **Stop the gateway while the router or the children are recreated.** Its heartbeats get connection refused and persist a 30-minute participant quarantine that survives a gateway restart.
- A legacy single-host pin must name the running version; a made-up one makes HAProxy health-check a child that does not exist. A `devshardd` whose storage is not Postgres must be pinned to that pool, or `/healthz` answers 503 under HA.
- A versiond child caps `Watch` streams per signer (`maxWatchesPerPeer`), and the gateway's peer connection already holds one. A peer-RPC scenario keeps one client per protocol instead of closing and dialing again, which can leave the old stream counted.
- An epoch-advance scenario waits for the settled epoch and height instead of asserting on the first long-poll wake, which can arrive mid-catch-up.
- Sticky-failover and replica tests warm both replicas and always stop the same one, whichever the search found first.
- Host evacuation compresses production's shutdown contract but keeps the phase order, reads the declared version's own router pool, and allows nothing to fail while the host leaves. A restarted router may rebuild its pool in any address order.
- The HTTP/2 fail-closed check pins a versiond commit (`baselineVersiondPin`) and fetches it with `git fetch --depth=1` when a shallow checkout lacks it.

## In-process scenarios (`scenarios`)

- The echo servers are pinned to the HTTP client: an environment-selected RPC set would wrap every peer call in Connect, `Attach` would never become ready and the seed loop would run until the package timeout.
- The package permits loopback dials past the SSRF guard. The protocol pin is `v6`, which accepts an empty first start before any floor exists, and these stacks skip gateway warm-up, so each test runs the session-open seed itself.
- A heartbeat's height is the floor, and only a host stamp seeds it, so a session that never inferred has nothing to heartbeat with.
- Courier tests record verified-shaped blobs, because the peer-tip cache requires them by default. Replay tests widen the courier freshness while the host keeps the default, since the attack is the replay. `SeedHeightSync` returns at half quorum, so wait for a host's tip to be cached before asserting on it.
- The held-response helpers need `go test -tags=dev`.
- Divergence of hundreds of blocks must never block inference: lag is not blame, and the spread survives in the response envelope, not in the log, which lifts to the floor. Only admission marks may appear.

## Load test (`loadtest`)

### Traffic and events

- The generator schedules each slot from the previous slot, so late ticks catch up by at most one second (`maxCatchUp`); slots further behind are counted as dropped. A request's parameters depend only on the seed and its index, and `pickWeighted` consumes one draw even for an unconfigured dimension, so a rerun sends the same mix.
- Events in one lane (a host, or global) run in order and must not overlap; an instant event counts as a 1 ns window. A background marker (a condition held all run) has its own lane, may overlap other events and yields to their windows.
- A fault's window opens when its apply starts. The revert runs even when apply failed or was cancelled, since a failure can be ambiguous, and uses its own context. A throttle restores the limit read before it; lifting a limit needs the host CPU count, because `docker update --cpus 0` changes nothing.
- One Docker step may take up to `dockerEventTimeout` (90 s): under load a pause took longer than 15 s.
- Compose commands use the same environment as `up`, so the project resolves the same way.
- Every key of an `events.json` record is always present: the invariant evaluators share the schema.
- The runner refuses to start beside another load-test stack (memory and skew), checks that the mounted `devshardd` matches the image architecture, and enables the v6 peer-RPC transport only for its own stack.

### Collecting samples

- An absent metric stays absent instead of becoming zero, and a counter that decreases is a process restart. `/proc` start ticks, not boot wall time, identify a process.
- The gateway registry does not serve the `peer_rpc_budget` series; they come from `devshardd`.
- Probes read only `comm`, `stat` and `status` under `/proc`, never a command line or environment. Shell diagnostics are never parsed as metrics.
- `extractPayloadTar` refuses archive entries that would land outside the destination.
- A lease table that cannot be read fails the lease check. `sqlite` hosts have no lease store and are excluded, but a Postgres service shared with an included host is still probed.

### Burns, stalls and attribution

- The miss rate is protocol misses over newly assigned nonces, never mock ML HTTP failures.
- A nonce the gateway committed and never sent (a burn) leaves the ghost rate only when an event explains it for that host: an ejection or cut-off inside a non-background window plus grace, or a peer-budget throttle inside the window plus grace of an event with `observe: host_rate_limited`. Test: `TestGhostRateLeavesOutEjectedBurnsInsideFaultWindows`.
- A heartbeat gap longer than both `stallFactor` (3) times the median period and `minStallGap` (10 s), not overlapping a fault injected into that source, is a harness stall. A check whose every judged window overlaps a stall, extended by grace, is `INVALID` whether it passed or failed. Tests: `TestHeartbeatStalls`, `TestInvariantHarnessStallMarksInvalid`.
- A request belongs to every fault active while it ran; under several faults it is reported for the overlap and judged by none. A gateway restart lasts until the first successful request after it, capped. Recovery is judged only before the next fault begins. Tests: `TestInvariantReportsOverlappingFaultsApart`, `TestInvariantRestartWindowEndsWhenTheGatewayServesAgain`.
- `rotation_gap_errors` and `max_nonce_errors` are allowed none anywhere in the run, because the error-rate bounds would absorb them.

### Invariant bounds

- The default grace is refusal plus execution timeout plus the gateway's sweep grace and tick, because a stuck nonce is voted out only that long after its window; a scenario's `grace` overrides it.
- A burned nonce stays open until its escrow closes, so pending-age leaves it out. An open nonce with no block-time anchor is never due and counts as stuck. Test: `TestInvariantPendingAgeFailsAnOpenNonceWithNoTimeAnchor`.
- Heap growth is fitted over the live heap after GC (the minimum of each time bucket, median over shifted bucket grids), after the chat cache and validation queues are subtracted, and only after a process has served for a while. A restarted process is cold again. Tests: `TestInvariantHeapSlopeIgnoresTheBucketPhase`, `TestInvariantHeapSlopeWaitsOutARestartedProcessWarmUp`.
- The orphan check judges by escrow state. An unsettled or unknown escrow may still fold challenge votes, so a challenged record is judged by age; a sealed or parked one gets no further diff. Test: `TestJudgeOrphansSealsChallengedRecordsOnlyOnceTheEscrowIsFinal`.
- `no-admission-during-poc` trims a second from each window edge (`started_at` has one-second resolution) and one gateway phase poll from the start.

### Verdicts across runs

- A `known_bug` check suggests dropping its marker only after `knownBugXPassRuns` (5) consecutive `XPASS` results, and a fix-on-repeat failure counts only when it fails twice within `repeatRuns`. The history file has one writer at a time: runs on a machine are serial. Test: `TestCheckHistoryFixesMaxPendingAgeOnlyWhenItRepeats`.
- A fault that never fired fails the run and carries no case, so a `known_bug` marker cannot turn it into `XFAIL`.
- The live run and `EvaluateSavedRun` go through the same `recheckRun`, which reads only files the run wrote. Test: `TestRecheckJudgesASavedRunLikeTheLiveEvaluation`.
