# devshardd — execution and validation

Rules of `devshard/cmd/devshardd/inference`: how a request is executed and stored, how ML nodes are acquired, when a validator blames an executor, and how validations are paid for and deduplicated. The chain-side credit rules are in [validation-credits.md](./validation-credits.md).

## Execution

A request is rewritten, posted to `/v1/chat/completions`, processed, and the canonical payloads are stored. The executor checks stop-token ids itself instead of relying on the gateway, because an out-of-range id crashes the node. The vocabulary lookup runs only for requests that carry stop ids, since it can block on the chain, and a missing resolver refuses any.

### The stored bytes are the slim bytes

The processor slims each chunk as it parses it, so the stored payload is what the finish hashes. Keep: slimming precedes the hash; a slimmed payload under a hash of the whole body can never be verified. The stored copy keeps logprobs, while the caller gets them only if it asked, so the live relay uses the forwarded copy and not the stored one, including when a host answers with plain JSON to a streaming client.

### An earlier stored response wins

One inference can run twice: a host closed mid-generation leaves its detached run going while the reconnect runs the model again. Validators fetch the stored bytes, so the finish must commit the hashes and token counts of those bytes, computed the way verification computes them. A run whose store loses returns that result and writes nothing more to the client, and a late run must not replace the payload on either storage backend. With recovery requested, the stored response is returned without running the model; a failed read fails the execution, because running the model could commit a hash the stored payload contradicts.

Stored payloads are searched under the current phase epoch and the escrow epoch around it. Replay to a client strips logprobs unless asked for and keeps a strict events envelope with newlines inside one frame. The finish is owed whether or not the caller is still reading.

## Proxy

The ML client follows no redirects and times out at 32 minutes, matching the session execution timeout, so it does not abort a live inference. An event is flushed whole at its blank line.

- A client that leaves does not stop the work: the rest of the stream is still read, stored and committed.
- If the upstream fails after headers were sent, one sanitized error event is written, closing an open event first. Raw error text must never land inside the signed body.
- A partial answer is an error and is not stored, because what is stored is hashed and paid for.

## Node acquisition and fallback

The engine locks a node through the NodeManager, forwarding the escrow id so dapi can attribute load, posts to it and releases with the outcome. Each acquire is bounded at 2s so a dead dapi fails fast. If dapi has no free node (`ResourceExhausted`) it is still authoritative: the engine tries again every 2s, up to 10 attempts, which allows for node status to settle after an epoch change. Only an unreachable dapi, including an acquire that times out while the request is alive, falls back to the passively learned node cache, round-robin, without lock or release.

Fallback rotates on transport errors and 5xx, never on 4xx. When node capacity has been observed, each attempt takes a local in-flight slot per node and model; a node dapi never reported gets a synthetic budget rather than no bound, and if every node is at its bound the engine waits 100ms and retries.

### Session key and prefix hashes

An execution hands two routing hints to its node manager and to the ML node it calls, so that a node already holding the prompt's KV prefix can be picked. dapi in this tree reads neither. A validation sends neither.

- The session key is the request's `session_key`. It comes from the peer, so only 64 lowercase hex characters are accepted (`validSessionKey`); anything else, control characters included, goes neither into a header nor to the node manager. It travels as `AcquireMLNodeRequest.session_key` and as the `X-Session-Key` header.
- The prefix hashes are the chained xxhash64 of each full 256-byte block of the chat prompt, at most 512 of them: each block after the first is hashed after the previous hash. The prompt text is every message's role followed by its content, in order, where content is a string or the `text` parts of a part list; a request with no messages has none. They travel as `AcquireMLNodeRequest.prefix_block_hashes` and as the `X-Prefix-Hashes` header, the hashes as little-endian uint64s in padded standard base64.

The hashes are computed from the request map the modify step built (`completionapi.ModifiedRequest.RequestMap`), so the request is parsed once.

## Validation credits

A validation reserves one credit before node acquisition and holds it across node rotation, so concurrent workers cannot spend the same one. The credit is spent once a node answers 2xx or 4xx and refunded otherwise; other work costs nothing. Exhausted models are rejected before the payload is fetched, but that check is advisory and `reserve` is authoritative. A malformed prompt earns none. A reservation settles once: after `spend` or `refund` the other does nothing, and a refund out of order must keep the oldest-first order.

Credits expire individually, are spent oldest first and are shared by all escrows in the process; the process-local budget starts empty on restart, and `live` runs with the budget mutex held. Replicas of one participant share a Postgres credit store, so a credit outlives the process that earned it. A held credit is renewed while an ML call runs, and returns to the others when a dead replica stops renewing. A lookup of shared credits is reused for one second, because the check runs under the host lock and must not query once per inference.

## Payload fetch

The payload is fetched from the executor over Connect `GetPayload`. A missing Connect client is a local configuration failure and never an executor fault. The executor URL is its on-chain `InferenceUrl`, which it controls, so dials go through the SSRF guard. A transient failure is retried once, 500ms later, with the same signed request. Fetches that follow a refused attach door or a `429` sign a fresh timestamp, since the executor refuses one older than 60s and a `429` wait is 30s or more. Payload attach is bounded by a header budget (10s) and each `GetPayload` call by 30s; retries and `429` waits can take the whole fetch past that. A failure that `rpcRetry` already spent its budget on is not retried again at this layer.

### Rate limits are not verdicts

A `429`, including `escrow_lookup_limited`, describes the caller's rate and says nothing about the payload: the engine waits and tries once more, keeping its lease so that no sibling starts a second deferral, and only a `429` on that retry counts against the executor. A fetch whose attach budget runs out while the last attach was refused with `429` follows the same rule. The wait is the default, the lookup window, or the executor's longer `Retry-After`, capped ([transport rate limits](./grpc-transport-connection.md#per-peer-child)). The read cap and a `429` share one Connect code; only an oversized body is "too large".

### Refused attach door

A refusal with "escrow settled / not found" on an escrow this host's chain says is open is retried until the header budget ends, then blamed on the executor (`fetchPastRefusedDoor`). The chain is asked again before voting, because this host's node may have lagged the settlement. Once refused, the attempt keeps retrying even if a concurrent fetch revives the shared door. A cancelled caller or a released peer generation is this process stopping, not a silent executor.

## Fault attribution

A failure is the executor's only when the chain or the payload says so:

- a blank (including whitespace) or unreadable `InferenceUrl`, including a record too large to query, because only the executor can set it;
- grants from its address too large to scan within query gas (reported over the ABCI fallback as a recovered panic), because only it can add them;
- HTTP or signature errors, hash mismatch, a missing or oversized payload, or an executor that never finished attach for a reason other than a first `429`.

A node that is merely unavailable says nothing. A failure of this process (its peer closed, a missing Connect client, a cancelled context) stays untagged, so the lease is released and another attempt can fetch.

With the vote-false-on-fetch switch on, executor faults become `Valid:false` verdicts. The cause is truncated to 512 bytes, in the log and in the published details, because it may quote executor-supplied text. The verdict counts the stage as successful; do not also count an error stage.

The epoch used for the payload fetch and for the lease comes from one place (`resolveValidationEpoch`): the request's escrow epoch, or the current phase when unset. Escrows of epoch E keep serving while the phase is E+1 during PoC, and the executor stores under its phase, so a 404 there is not proof of an honest prune.

Similarity results are judged against the per-model threshold from the long-poll snapshot for that exact epoch, falling back to a cached chain query; length, token and invalid outcomes fail without a lookup. Cached verdicts of completed work live in two rotating windows, so a host can publish a vote without rerunning the job; a failed attempt is not cached.

## Leases

With Postgres, a lease per escrow and inference keeps replicas from validating the same work twice. A lease-store error fails closed: validation does not run without deduplication. A refused acquire explains what held it by reading the row back; it must not claim another instance holds it, because the acquire cannot tell, and it must not report a status it did not read. Callers that branch on `ErrValidationAlreadyLeased` keep working through the richer error.

A successful `Validate` does not complete the lease; submitting `MsgValidation` does. Before publishing, both the time since acquire and current ownership must still hold (`AllowValidationSubmit`); on failure the caller must call `ReleaseValidationLease`, which is why the local acquire stays recorded. Release ignores the cancelled request context and is bounded at 5s, so shutdown does not leave a row pending until its TTL and block the sibling.

Executor clients are cached per escrow and dropped two epochs behind, because the chain has pruned those escrows and a cached attach door would re-attach, hit `escrow_not_found` and be counted against this host's address. A client for an escrow already past that point is not cached, so the caller closes it after the fetch.
