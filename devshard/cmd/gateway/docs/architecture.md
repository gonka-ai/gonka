# Architecture

## The problem this shape solves

A normal API gateway forwards a request and forgets it. This one cannot, for three reasons:

1. **A nonce costs money the moment it is committed**, before anyone is served. A request that fails still leaves an obligation on the chain.
2. **Hosts are untrusted and uneven.** Any of them can be slow, wrong, or lying, so the answer a client gets is raced across several and the loser's cost still has to be accounted for.
3. **The network moves underneath.** Escrows deplete and rotate, epochs change phase, hosts join and leave — all while requests are in flight.

Every structural choice below follows from one of those.

## Layers

An arrow points from a package to one it imports. The diagram is a selection of those imports, the ones that show the layering; every import between gateway packages is listed under "Every import" below.

```mermaid
graph TD
    subgraph boundary["boundary"]
        API["api<br/>HTTP, auth, admission, cache"]
        FIL["filters<br/>request rules, response fold"]
    end
    subgraph routing["routing and execution"]
        SCH["scheduler<br/>escrow, host, nonce"]
        ENG["engine<br/>the speculative race"]
    end
    subgraph state["network state"]
        REG["registry<br/>live escrows + sessions"]
        TMO["timeouts<br/>vote and challenge schedule"]
        ESC["escrow<br/>rotation, settlement"]
        CHN["chain<br/>tx + phase snapshot"]
    end
    subgraph health["admission and health"]
        LIM["limits"]
        PRF["perf"]
    end
    subgraph ledger["accounting"]
        NON["nonces"]
        ACC["accounting"]
        WRM["warmup"]
        SHD["shadow"]
    end
    subgraph plumbing["plumbing"]
        CFG["config"]
        ENV["env"]
        STO["store"]
        MET["metrics"]
    end

    API --> FIL
    API --> SCH
    API --> ENG
    API --> ESC
    ENG --> SCH
    SCH --> LIM
    SCH --> CHN
    ENG --> LIM
    ENG --> FIL
    REG --> SCH
    REG --> TMO
    MET --> TMO
    REG --> CHN
    ESC --> CHN
    ESC --> STO
    NON --> ACC
    NON --> ENG
    NON --> CHN
    WRM --> REG
    SHD --> REG
    SHD --> SCH
    SHD --> WRM
    CFG --> ENV
    API --> CFG
    MET --> LIM
    ACC --> ENG
    ACC --> SCH
    CFG --> CHN
    CFG --> FIL
    STO --> CFG
```

`filters` depends on no layer package: it is pure, and its behaviour is pinned byte-for-byte against goldens. The rules a host, a verifier or the chain would judge, such as the settle message and its root, are not in a layer package either: `devshard/gatewayprotocol` holds them once, `api`, `chain`, `engine`, `escrow`, `registry` and `warmup` call it, and hosts never link it ([`gatewayprotocol/README.md`](../../../gatewayprotocol/README.md)). `env` is read once at startup and never again. Everything else reads an immutable `config` snapshot that is swapped whole on reconfiguration.

The graph shows the layer packages, so the composition root, `app`, is not on it: `app` imports every box above and `app/compose.go` wires them, and the six adapters that hand one event to two readers — a race outcome to the metrics recorder and the nonce ledger, a warmup's vote to that same recorder without a race's line, a burn to its log line, its metric and the ledger, a shadow probe's result to its metric and its log line, a phase poll to a line only when something changed, and usage challenge events to the counters and journal — live in `app/observers.go` rather than in a layer package. See the root [`app/README.md`](../app/README.md), "Two readers of one fact".

## Every import

The non-test imports between gateway packages, as `go list -f '{{.ImportPath}} {{.Imports}}' ./...` reports them from `devshard/cmd/gateway`, with the standard library, third-party and `devshard/...` libraries left out:

- `accounting` imports `engine`, `filters`, `scheduler`
- `api` imports `chain`, `config`, `engine`, `escrow`, `filters`, `internal/logkey`, `internal/safemath`, `internal/strictjson`, `journal`, `limits`, `perf`, `registry`, `scheduler`, `store`, `tokenizer`
- `app` imports `accounting`, `api`, `chain`, `config`, `engine`, `env`, `escrow`, `filters`, `heights`, `hostping`, `hostrpc`, `internal/logkey`, `internal/strictjson`, `journal`, `limits`, `metrics`, `nonces`, `perf`, `registry`, `scheduler`, `shadow`, `store`, `timeouts`, `tokenizer`, `warmup`
- `chain` imports `internal/safemath`, `internal/strictjson`
- `config` imports `chain`, `env`, `filters`
- `engine` imports `chain`, `config`, `filters`, `internal/strictjson`, `limits`, `perf`, `scheduler`
- `env` imports `internal/logkey`
- `escrow` imports `chain`, `config`, `filters`, `funding`, `internal/safemath`, `liquidity`, `scheduler`, `store`
- `filters` imports `internal/strictjson`, `internal/tokensource`
- `funding` imports `internal/safemath`, `liquidity`
- `heights` imports `config`, `internal/logkey`
- `hostping` imports `config`, `internal/logkey`, `registry`
- `hostrpc` imports `config`, `internal/logkey`, `registry`
- `internal/leakcheck` imports no gateway package
- `internal/logcapture` imports no gateway package
- `internal/logkey` imports no gateway package
- `internal/safemath` imports no gateway package
- `internal/strictjson` imports no gateway package
- `internal/tokensource` imports no gateway package
- `journal` imports `accounting`, `chain`, `engine`, `internal/logkey`, `perf`, `scheduler`, `shadow`, `store`
- `limits` imports `chain`, `config`, `internal/safemath`
- `liquidity` imports `internal/safemath`
- `metrics` imports `chain`, `engine`, `limits`, `perf`, `registry`, `store`, `timeouts`
- `nonces` imports `accounting`, `chain`, `config`, `engine`, `internal/logkey`, `registry`, `scheduler`
- `perf` imports `config`
- `registry` imports `chain`, `scheduler`, `timeouts`
- `scheduler` imports `chain`, `config`, `internal/tokensource`, `limits`
- `shadow` imports `accounting`, `registry`, `scheduler`, `warmup`
- `store` imports `config`, `internal/tokensource`
- `timeouts` imports `internal/logkey`
- `tokenizer` imports `internal/logkey`
- `warmup` imports `accounting`, `chain`, `config`, `engine`, `registry`
- `(root)` imports `app`

## One request

```mermaid
sequenceDiagram
    participant C as client
    participant A as api
    participant F as filters
    participant S as scheduler
    participant E as engine
    participant H as hosts
    participant N as nonces

    C->>A: POST /v1/chat/completions
    A->>F: normalise (rules, profile, force stream)
    A->>A: admission slot + token budget
    A->>E: race this request
    E->>S: pick an escrow, host and nonce
    S-->>E: assignment (nonce committed in the escrow's local diff)
    E->>H: dispatch attempt 1
    Note over E: deadline elapses without a first token
    E->>S: pick again
    S-->>E: second assignment
    E->>H: dispatch attempt 2
    H-->>E: first content wins the crown
    E-->>A: winner's bytes only
    A->>F: fold and strip as chunks arrive
    A-->>C: the answer
    Note over E,N: the race is not over
    E->>N: one outcome, recorded
    E->>H: vote on every nonce left unfinished, once due
```

Two things in that diagram are the whole design:

- **The client is answered before the request is finished.** The crown goes to the first attempt producing content; the losers are still running, and their nonces still owe votes. A client hanging up does not cancel them.
- **The nonce is committed at pick time, not at success time.** That is why a burned nonce, a refused host and a stranded assignment all have names and all reach the ledger.

## A nonce's life

Every nonce ends in exactly one of these, and the ledger's job is to say which:

```mermaid
graph LR
    P["picked and<br/>committed"] --> SRV["served a client"]
    P --> LOST["lost the race"]
    P --> BURN["burned:<br/>nobody could serve it"]
    P --> STR["stranded:<br/>the race could not use it"]
    SRV --> FIN["finished on chain"]
    LOST --> FIN
    SRV --> OPEN["left unfinished<br/>by the race"]
    LOST --> OPEN
    STR --> OPEN
    OPEN --> VOTE["timeout vote or<br/>error-miss claim"]
    OPEN --> SKIP["vote skipped:<br/>phase aborted, or nonce already finished"]
    VOTE --> APP["applied"]
    VOTE --> FAIL["failed: retried or swept,<br/>otherwise settlement decides"]
    BURN --> REF["paid at settlement:<br/>a ghost stays pending and<br/>the drain credits its floor reserve"]
```

Losing the race is not a failure: a loser whose host finished its nonce owes no vote, and the race posts only for the nonces it left unfinished, after its outcome is recorded (`engine/engine.go`, `Engine.record`; `engine/settle.go`, `RaceOutcome.TimeoutPlan`). A posted vote is not a timeout applied either, so the ledger records each vote as completed, skipped or failed (`engine/settle.go`, `TimeoutOutcome`). A nonce the ledger cannot place on this graph is money the escrow paid for silence. That is the failure mode the whole accounting layer exists to make visible.

## Where the money is

Three places, each with its own guard:

| Risk | Guard |
| --- | --- |
| a committed nonce nobody settles | the race's drain barrier: shutdown posts the votes already due when it begins and waits for them within its grace period; a refusal vote not yet due is kept in the store with its prompt and posted by the next boot, and any other is left to the next boot's sweep ([race.md](./race.md), "Stop" and "Owed refusal votes across a restart") |
| an escrow that pays for work it did not receive | [`accounting`](../accounting/) cross-checks its own counts against the chain's |
| a reply held in memory until the process dies | a per-request cap, a process-wide ceiling, and folding as chunks arrive |

## What runs in the background

Beyond the request path, the process runs: the chain phase observer, the escrow lifecycle manager (rotation, depletion, settlement), the nonce ledger's sweep, the escrow warmup, the host pings, the runtime-params feed and, when it is on, the height follower. Each is started by the composition root and stopped by it in order — the race's drain barrier right after the HTTP server, before anything it may still need to pay the chain what it owes ([`operations.md`](./operations.md), "Shutdown").
