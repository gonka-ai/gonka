# devshardd inference

Execution and validation engines of `devshardd`: node acquisition, the ML proxy, payload fetching and verdicts.

## Execution

A request is rewritten, posted to `/v1/chat/completions`, processed, and the canonical payloads are stored. The executor checks stop-token ids itself instead of relying on the gateway's check; the vocabulary lookup runs only for requests that carry stop ids, since it can block on the chain, and a missing resolver refuses any.

An earlier run that already stored a response wins: validators fetch those bytes, so the finish commits their hashes and token counts, computed as verification computes them. A response the store loses to an earlier run is treated the same way and not written to the client again. With recovery requested, the stored response is returned without running the model; a read failure fails the execution, because running it could commit a hash the stored payload contradicts. Stored payloads are searched under the current phase epoch and the escrow epoch around it. Replay to a client strips logprobs unless asked for and keeps a strict events envelope.

## Node acquisition and fallback

The engine locks a node through the NodeManager, posts to it and releases with the outcome. Each acquire is bounded at 2s, so a dead dapi fails fast. If dapi has no free node (`ResourceExhausted`) it is still authoritative, so the engine tries again every 2s, up to 10 attempts in total, allowing for node status to settle after an epoch change. Only an unreachable dapi, including an acquire that times out while the request is alive, falls back to the passively learned node cache, round-robin, without lock or release.

Fallback rotates on transport errors and 5xx, never on 4xx. When node capacity has been observed, each attempt takes a local in-flight slot per node and model; a node dapi never reported gets a synthetic budget, and if every node is at its bound the engine waits 100ms and retries.

## Proxy

The client timeout is 32 minutes, matching the session execution timeout. An event is flushed whole at its blank line. If the client leaves, the rest of the stream is still read, stored and committed. If the upstream fails after headers were sent, one sanitized error event is written, closing an open event first, so that raw error text never lands inside the signed body; a partial answer is not stored.

## Validation credits

A validation reserves one credit before node acquisition, across node rotation, so concurrent workers cannot spend the same one. The credit is spent once a node answers 2xx or 4xx and refunded otherwise; other work costs nothing. Exhausted models are rejected before the payload is fetched. Credits expire individually and are spent oldest first, shared by all escrows in the process. Replicas of one participant share a Postgres credit store, so a credit outlives the process that earned it; a held credit is renewed while an ML call runs and returns to the others when a dead replica stops renewing. A lookup of shared credits is reused for a second, because the check runs under the host lock.

## Payload fetch

The payload is fetched from the executor over Connect `GetPayload`. The executor URL is its on-chain `InferenceUrl`, which it controls. A transient failure is retried once, 500ms later, with the same signed request. The fetches that follow a refused attach door or a `429` each sign a fresh timestamp, since the executor refuses one older than 60s and a `429` wait is 30s or more. Payload attach is bounded by a header budget (10s) and each `GetPayload` call by 30s; retries and `429` waits can take the whole fetch past that.

A `429`, including `escrow_lookup_limited`, describes the caller's rate and says nothing about the payload: the engine waits and tries once more, keeping its lease, and only a `429` on that retry counts against the executor. A fetch whose attach budget runs out while the last attach was refused with `429` follows the same rule. The waits are in [the transport rate limits](../../../docs/grpc-transport-connection.md#per-peer-child). A refused attach door on an escrow this host's chain says is open is retried until the header budget ends, then blamed on the executor.

## Fault attribution

A failure is the executor's when the chain or the payload says so: a blank or unreadable `InferenceUrl` (only the executor can set it, including a record too large to query), grants too large to scan, HTTP or signature errors, hash mismatch, a missing or oversized payload, or an executor that never finished attach for a reason other than a first `429`. With the vote-false-on-fetch switch on, these become `Valid:false` verdicts, with the cause truncated to 512 bytes because it may quote executor-supplied text. A failure of this process (its peer closed, a missing Connect client, a cancelled context) is untagged, so the lease is released and another attempt can fetch. The epoch used is the request's escrow epoch, falling back to the current phase; escrows of epoch E keep serving while the phase is E+1 during PoC, so a 404 there is not proof of an honest prune.

Similarity results are judged against the per-model threshold from the long-poll snapshot for that exact epoch, falling back to a cached chain query; length, token and invalid outcomes fail without a lookup. Cached verdicts of completed work are kept in two rotating windows, so a host can publish a vote without rerunning the job.

## Leases

With Postgres, a lease per escrow and inference keeps replicas from validating the same work twice. A refused acquire explains what held it. Before publishing, both the time since acquire and current ownership must still hold, otherwise the lease is released. Release ignores the cancelled request context and is bounded at 5s, so shutdown does not leave a row pending until its TTL. Executor clients are cached per escrow and dropped two epochs behind, as the chain has pruned them and a stale door would be counted against this host's address.
