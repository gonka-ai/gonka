# The peer channel

Gateways on the chain find each other through a registry contract and exchange per-host load over mutual TLS. The load feeds one value, the discount, which `/metrics` reports and which routing applies to the escrow score only while load sharing is switched on. The package is `peerload`.

## Dark mode

The channel is off unless `GATEWAY_PEER_ENABLED` is true **and** `GATEWAY_PEER_REGISTRY_CONTRACT` is set. Off, `app/peers.go` returns a nil plugin before it reads any key or the chain: there is no listener, no dial, no goroutine, no subscriber and no metric family.

On, the channel serves and polls and computes the discount whether or not load sharing is on; with sharing off, which is the default, only `/metrics` reads the discount, and `limits.Capacity.EscrowWeight`, the scheduler and the limiters read none of it. `app/peers.go` reads this gateway's own state for it, so `peerload` imports neither `limits` nor `perf`. Only the metrics collector and `Plugin.SharedDiscount` read the view, and only `app` hands `Plugin.SharedDiscount` to the scheduler as a function, which applies it while the runtime switch is on; `peerload/boundary_test.go` parses the gateway's imports to keep both so.

When switched on, `GATEWAY_PEER_INSTANCE_ID`, `GATEWAY_PEER_ADVERTISE_URL` and `GATEWAY_PEER_IDENTITY_KEY_ENV` are required; a missing or invalid one refuses the boot. So does a listener that cannot bind. The advertised URL is held to the contract's own grammar: `https://host:port`, at most 256 bytes, a host of letters, digits, `.` and `-` or a bracketed IPv6, a port from 1 to 65535. The gateway takes 256 as the contract's `max_endpoint_len`; a contract set lower still refuses the write. The [contract's README](https://github.com/qdanik/gateway-registry) covers deploying it with an admin, upgrading it and changing its limits.

## The transport key

TLS in Go has no secp256k1, so the certificate carries an ed25519 key derived from the chain key that `GATEWAY_PEER_IDENTITY_KEY_ENV` names: the seed is HKDF-SHA256 of the chain key, with no salt and the info `gonka/gateway/peer-transport/v1/<address>/<instance_id>`. The same key and instance id give the same transport key across restarts, so the registered fingerprint stays valid. Another instance id gives another key, and the derivation does not lead back to the chain key. Changing the chain key or the instance id changes the fingerprint, and the instance writes its new entry at the next registry read.

## Membership

The allowlist is the chain parameter `DevshardEscrowParams.allowed_creator_addresses`, read with every chain poll as `chain.PhaseSnapshot.AllowedCreators`. It is authoritative: the contract only says how to reach and how to recognise an address's instances. An allowlist that is empty or was never read admits nobody, unlike the chain, where an empty list admits everyone.

The peers are the registry entries of allowlisted addresses, unexpired, minus this instance. An entry expires 16200 blocks after its `updated_height`; the contract hides an expired entry from its queries, and the gateway applies the same rule itself because it keeps serving from its last good read when the contract cannot be reached.

Replicas of this gateway's address are peers. This instance is never one: an entry is excluded when it has the same address and instance id, the same key fingerprint, or the same endpoint as `GATEWAY_PEER_ADVERTISE_URL`. So a stale entry left under an old instance id cannot make an instance dial itself. Replicas that advertise one shared URL, such as a load balancer's, exclude each other, so each replica needs an advertise URL of its own.

The registry is read at start, every 300 s, and on any change of the allowlist, at most 100 addresses per call, each read within 10 s and one refresh within 60 s. Until a read of the allowlist has returned once, the next attempt comes after 10 s instead of 300 s, and each timer attempt with an address to read doubles that wait up to 300 s, so a mistyped or dead contract is not read every 10 s. A tick with an empty allowlist reads nothing and does not double it, and neither does a read an allowlist change triggers. The chain does not validate allowlist addresses, and one the contract cannot parse fails its whole batch, so a failed batch is read again per address: an address that still fails keeps its last good entries and the others follow the chain, and registration goes on. If every address fails the whole last good read stays and nothing is written. An unknown instance or fingerprint at a handshake rereads that one address, at most once per 30 s per address. Reads of an address land in the order they began: a read that began before the one already landed for that address is dropped.

Each instance writes its own entry with `RegisterInstance`, an unordered transaction signed by the key `GATEWAY_PEER_IDENTITY_KEY_ENV` names: when it is missing or differs, and after 4050 blocks (about 6 h) to keep it from expiring. The write has the longer of the commit poll and 45 s, plus 15 s, to finish. After a failed write the next waits 300 s, doubling up to 6 h, and a success clears the wait; a write that a failed transaction refuses still pays its fee, so it must not repeat at every read. For the same reason the gateway takes 100 blocks as the contract's `min_update_interval_blocks` and does not rewrite a differing entry until 100 blocks past its `updated_height`: the write waits for the first registry read after that. A contract set higher still refuses the write, and the wait above then applies. The write carries its own gas limit, `GATEWAY_REGISTRY_TX_GAS_LIMIT`, by default 300 000, above the gas of its worst write, the 16th instance of one address with a 256-byte endpoint and 10 expired entries pruned with it, and its own fee, `GATEWAY_REGISTRY_TX_FEE_AMOUNT`, by default 300 000 in `DEVSHARD_TX_FEE_DENOM`, which is a gas price of 1. `DEVSHARD_TX_FEE_AMOUNT` and `DEVSHARD_TX_GAS_LIMIT` do not apply to it. When the chain's `wasm` fee group is enabled, the fee must be at least the gas limit times that group's minimum price, and the denom must be `ngonka` once that group has a price; otherwise the chain refuses the write until the setting is changed. The limit holds for the contract as instantiated, with `prune_per_write` 10 and `max_instances_per_address` 16; a contract that raises either needs the gas limit, and the fee with it, raised too. A write that runs out of gas while executing pays the whole fee and rolls back its pruning, so it fails the same way on each retry until another client prunes the expired entries or `GATEWAY_REGISTRY_TX_GAS_LIMIT` is raised, with the fee raised to match.

The contract takes `RegisterInstance` only from an address on its own writers list, which its owner syncs apart from the chain allowlist, and not while it is paused; either refusal is a failed write that pays its fee and backs off as above. It refuses any attached funds, so the write carries none and costs the transaction fee alone. `MembersOf` answers with the unexpired instances of each address asked, so the gateway reads by allowlisted address and never pages the contract's `Members` query.

## The order of the checks

Both sides run the same check once per connection, as `tls.Config.VerifyConnection`, TLS 1.3 only, with no session resumption and no CA: certificates are self-signed and their dates are not read. Trust is the registry pin.

1. Exactly one certificate, carrying exactly one URI SAN `gonka:<address>/<instance_id>`.
2. It is not this instance, by name or by key.
3. The address is in the allowlist now.
4. SHA-256 of the certificate's `RawSubjectPublicKeyInfo` equals the registry entry of exactly that instance. On a miss the dialling side rereads the address once, under the rate limit, and the check repeats; a reread never turns into an accept by itself. The listener never rereads, because it runs the check before the client has proven its key: an instance it has not read yet is refused until this gateway's next registry refresh and gets in at its first poll after that refresh.
5. The entry's protocol is supported.

The dialling side also requires the certificate to name the instance it dialled. The registry accepts any host, so a peer's address goes through the dial guard that refuses private and link-local addresses, unless `DEVSHARD_ALLOW_PRIVATE_ADDRESSES` lifts it.

TLS runs `VerifyConnection` before it checks the peer's signature, so a refusal is counted there. A listener counts `accepted` once the connection is past its handshake, still passes the check at its preface and is inside its address's cap. A poller counts it at the first response on the connection, because under TLS 1.3 a client finishes its handshake before the listener checks its certificate; a TLS refusal is counted by the listener, a connection closed at its preface or at its address's cap is counted by neither side, and both reach the poller as a failed poll.

Every request repeats steps 1 to 5 from the connection's state, without touching the registry, so a request off a verified connection or from a peer removed a moment ago answers 403. A connection that no longer passes at its preface is closed without an answer. A poller applies these to a response before it reads the payload, in order: the body is read no further than the topic's cap; `topic` and `topic_version` match the request; `origin` and `instance` match the connection; `issued_at_ms` is within 30 s of now each way; `seq` is greater than the last one seen. The last `seq` lives as long as the poller's link, which a peer's restart under the same key and endpoint keeps: a peer that restarts with its clock behind the last `seq` is refused as a replay, as `peer poll failed` in the log, until its clock passes that `seq`, and one that sent a `seq` near the top of the range stays refused until this gateway restarts or the link is replaced. Only that peer's own load goes missing.

A failed poll is written as a `peer poll failed` warning within an allowance of each peer instance's own, a burst of 3 and then one per 5 min, and a line past it is dropped. A peer that stays down writes at most about 288 lines a day rather than one per 10 s poll. The allowance belongs to the link, so a peer that leaves and returns, or changes its key or endpoint, starts with a full one. The failed poll itself is not changed by it: the peer's last snapshot ages out as before.

### Removal

Each registry refresh, which an allowlist change triggers at once, closes server connections whose peer no longer passes and drops the poller's link to it, along with its snapshot, before this instance's own registry write, so a slow write does not hold it back, and again after the reread that follows the write. A removal that arrives while a write is open waits for that write to finish. A connection is authorized and recorded in one step, so a removal either refuses it at its preface or finds its record and closes it. A new key under the same instance id is a new link.

## Limits on the listener

Every request for a known topic, whatever its answer, spends one allowance held per peer instance, by the name in its verified certificate, and per topic: one request per topic interval, with a burst of 3, so a restart or a retry passes and a peer asking faster answers 429 until it slows down. A request for anything else holds no allowance and answers 404, which costs no more to answer than a 429, so a peer cannot grow the set of allowances by naming topics. A peer's allowances are forgotten at the registry refresh that finds it gone.

A topic's payload is built at most once per second, and concurrent requests wait for that one build. Each response is its own envelope around the shared payload: `seq` is new every time, so a second poll inside the second still passes the strictly increasing check, and `issued_at_ms` is when the payload was built, so its age stays honest. A failed build is not kept; the next request builds again.

The listener holds at most 1024 connections, room for 64 addresses of 16 instances each, and closes any further one at accept, before its handshake. That count includes connections not yet identified: a connection is identified when its HTTP/2 preface arrives, after a handshake of at most 5 s of reads, and at most 10 s after that handshake. One remote IP holds at most 8 connections not yet identified and any further one from it is closed at accept, so one source cannot fill the listener. Peers behind one IP stay inside 8 because a handshake and a preface take moments, and one that is refused connects again at its next poll. Filling an empty listener takes 128 sources, so a distributed flood can still keep new peers out while it lasts; this risk remains, and established connections keep working. One address holds at most 16 identified connections, the `max_instances_per_address` the contract is deployed with, and any further one is closed after its HTTP/2 preface, at most 10 s after its handshake, and stops counting against its address at once. The gateway keeps its own copy: past 16, an address's further instances are not peers, so raising the limit on the contract needs a gateway release first. A replacement instance can be refused until the old connection's 60 s idle timeout frees its place; its polls fail meanwhile and the channel recovers without action.

What the listener itself would log, a failed TLS handshake first of all, never reaches the process log directly: each line goes to the gateway's log as a `peer listener log` warning, at most one per 10 s with a burst of 3, and a line past that allowance is dropped. A source that cannot pass the handshake can open connections as fast as it likes, so without the allowance it would write one line per connection. A refused certificate is still counted in `devshard_gateway_peer_handshakes_total` whether or not its line is kept.

## Channel contract

`GET /v1/peer/{topic}`, HTTP/2, no request body. `/v1/` is `Instance.protocol` 1; an incompatible channel means `/v2/` and a new protocol number. A registry entry declares its topics as `name@version`, and a peer is polled only for the topics both sides have.

| Answer | When |
| --- | --- |
| 200, `application/x-protobuf`, an Envelope | the topic is known |
| 403, `Gonka-Peer-Error: refused` | the connection does not pass the check |
| 404, `Gonka-Peer-Error: unknown_topic`, empty body | the topic is unknown |
| 404, no `Gonka-Peer-Error`, a plain-text body | the path is not `/v1/peer/{topic}`, such as one with a second segment after the topic |
| 400, `Gonka-Peer-Error: body_forbidden` | the request carries a body |
| 405 | any other method |
| 429, `Gonka-Peer-Error: rate_limited` | the peer is over its request allowance |
| 500, empty body | the topic could not be built within its cap |

A new topic is an implementation of the `peerTopic` interface in `peerload/topic.go`, shipped in a gateway release, and needs no contract change. Each sets its name, version, byte cap, interval and maximum age.

Topic `load@1` serves this instance's own state: at most 64 KiB, 512 rows, 32 models and 128-byte strings, every 10 s, for at most 30 s. Rows are taken by the larger of their input and output token counts, then by requests in flight, and a row that does not fit a cap is skipped, so a smaller row after it can still fit. Rows are ordered by the larger raw token count, not by the share of the priced window, so past the 512-row cap a nearly full small window can be dropped before a lightly used large one. A received payload past a cap is refused whole. In-flight counts round up to a multiple, 2 requests and 2048 tokens by default, so a peer sees less of the sender's volume, and saturate at the largest multiple a uint32 holds. The rounding is kept and it is not neutral on a narrow window: the discount reads the token counts, so one short request is reported as 2048 input and 2048 output tokens. On an output window of 4096 tokens the discount is then 0.50 instead of nearly 1, and on 8192 it is 0.75 (`peerload/view_test.go` pins these). The request count does not reach the discount. `inflight_requests` comes from `perf.Tracker.InflightPairs`, the requests in flight to that host on that model, so a host with requests in flight has a row before `perf` holds a sample of it.

### Wire schema

Flat protobuf, encoded and decoded by hand in `peerload`: a group is refused, because a peer's bytes never reach a recursive parser. An unknown field is skipped.

| Message | Field | Number | Type |
| --- | --- | --- | --- |
| Envelope | `topic` | 1 | string |
| | `topic_version` | 2 | uint32 |
| | `origin`, the address | 3 | string |
| | `seq`, unix nanoseconds, strictly increasing | 4 | uint64 |
| | `issued_at_ms` | 5 | int64 |
| | `payload` | 8 | bytes |
| | `instance` | 9 | string |
| LoadPayload | `interval_ms` | 1 | uint32 |
| | `models`, the index table | 2 | repeated string |
| | `hosts` | 3 | repeated HostLoad |
| HostLoad | `participant` | 1 | string |
| | `model`, an index into `models` | 2 | uint32 |
| | `inflight_requests` | 3 | uint32 |
| | `inflight_input_tokens` | 4 | uint32 |
| | `inflight_output_tokens` | 5 | uint32 |
| | `cutoff`: 0 closed, 1 half open, 2 open | 6 | uint32 |
| | `ejected` | 7 | bool |
| | `pressure_first_content`, 0 is unknown | 8 | float |
| | `pressure_decode`, 0 is unknown | 9 | float |

## The discount

```
in(a,p,m)    = sum over fresh instances i of address a  inflight_input_tokens[i,p,m]
out(a,p,m)   = sum over fresh instances i of address a  inflight_output_tokens[i,p,m]
share(a,p,m) = min(max(in(a,p,m) / Win(p,m), out(a,p,m) / Wout(p,m)), 1)
foreign(p,m) = sum over addresses a  share(a,p,m)
d(p,m)       = clamp(1 - foreign(p,m), 0.25, 1)
```

`Win(p,m)` and `Wout(p,m)` are the input and output token windows the limiter prices for that host and model (`ParticipantLimiter.PricedWindows`): the starting size that the host's weight, the model's budgets and context length and the PoC ceiling give ([capacity.md](./capacity.md)), not the window this gateway has since earned or narrowed, because a peer's load is compared with the host's capacity and not with this gateway's history. A host this gateway has never sent to is priced the same way. The windows are unknown when the chain view does not name the model or `Capacity.ParticipantWeight` is zero. An address is summed before it is clamped, so replicas give it no extra weight. A pair with unknown windows, or no fresh peer, is 1 and has no metric series. A snapshot stops counting 30 s after the earlier of its `issued_at_ms` and its arrival. The view holds one snapshot per peer, and a peer's rows only produce a metric series for a pair this gateway has windows for, which needs a model its chain view names, so a peer cannot grow the label set.

The token counts are the limiter's reservations, the prompt and the full output allowance of each request in flight, not the tokens generated so far.

The divisor is the starting priced window. A host whose live window has grown ([capacity.md](./capacity.md)) therefore reaches the 0.25 floor sooner than its free room would justify. Before turning sharing on, compare the live windows (`input_window_tokens` and `output_window_tokens` in `/v1/admin/hosts`) with the priced ones (`input.initial_tokens` and `output.initial_tokens` in `/v1/admin/capacity?model=M`).

## Sharing the load

`GATEWAY_PEER_LOAD_SHARING_ENABLED` (default false), or the admin setting `peer_load_sharing_enabled`, makes routing apply the discount. The admin value wins over the environment, and removing it falls back to the environment. A change reaches the next pick of a running gateway: there is no restart, the plugin is not rebuilt, and the channel keeps running in either state. With the channel off the setting changes nothing, since there is no discount to read, and `devshard_gateway_peer_load_sharing_enabled` is not exported.

The discount multiplies each host's share of an escrow's weight, and only in the load ratio of the pick:

```
escrowWeight'(e,m) = sum over hosts h of e  currentWeight[h,m] * hostShare[e,h] * available(h) * d(h,m)
rank(e)            = ( expectedBurns(e), (activeUsers(e) + queued(e)) / escrowWeight'(e,m) )
```

`limits.Capacity.DiscountedEscrowWeight` computes it and `scheduler/shared_load.go` chooses it, once per pick. `EscrowWeight`, which the `devshard_gateway_escrow_weight` gauge reads, is unchanged. The gateway-wide concurrency limit reads `ModelWeights` and the discount's own windows are priced from the chain's weights and PoC phase, so neither sees the discount and the discount cannot feed itself. A pinned request ranks nothing and never reads it, and neither do `expectedBurns`, the burn cap, the balance tiers or the limiters.

The discount re-weights preference and removes nothing. It is at least 0.25, so a usable weight stays usable; the scheduler counts a value outside (0, 1], NaN included, as 1, and falls back to the plain weight if the discounted one were unusable. It reorders only escrows that tie on burns and already carry load, so an idle escrow ranks the same either way. The two weight reads of a pick can straddle a chain update, and the pick uses what each saw. The only escrow for a model is still picked, and no nonce is skipped, burned or ghosted for it.

Who pays: an escrow whose hosts other gateways keep busy takes up to four times fewer of this gateway's new requests than its load alone would give it, until the in-flight count falls, and the escrows on hosts nobody else loads take more of them, so they draw their balance and reach the nonce ceiling sooner. A peer that keeps reporting a host busy holds it at the floor for as long as it keeps reporting: a peer polled every 10 s renews its snapshot with each answer. Four things bound it. A snapshot stops counting 30 s after it was issued, so a peer that stops answering, or whose report no longer names the host, releases the host within 30 s. Each peer address is clamped to a share of 1, so no address can weigh more than the host's own windows. The discount is never under 0.25, which is the four-times limit above. And only allowlisted addresses with an unexpired registry entry are heard, so a peer that leaves the allowlist or the registry is forgotten at the next refresh.

Every gateway sees the same reports, so all of them can move off a host together and back together once it is quiet. The floor and the burns-first rank bound that swing, and nothing damps it.
