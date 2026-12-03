# Validation lease PendingStretch — two-knob SlowMockOpenAI plan

Status: implemented.  
Related: citest `TestValidationLeaseRacePendingStretch` (`streamClient` + `nonStreamClientAlwaysStream` subtests), mock-openai `TestLatencyAppliesToJSONNotStream`.

## Goal

Make the §7a PendingStretch fault production-shaped under **always-stream upstream**:

- **Validate** stays slow long enough to hold Postgres lease rows in `pending`.
- **Execute** still emits a **first stream chunk immediately** so the gateway first-token floor stays green.
- Assertions prove a real pending **hold** (stretch + exclusivity + drain), not a one-shot poll flash.

Hard constraint: **do not put Validate’s `latency_ms` in front of the first stream chunk.**

## Mock-openai knobs (implemented)

| Knob | Applies to | Role |
|---|---|---|
| `latency_ms` | non-stream JSON only | Validate hold |
| `stream_ttft_ms` | before first SSE chunk | Execute TTFT (load-test `MOCK_OPENAI_TTFT`) |
| `stream_chunk_delay_ms` | after each flushed chunk | optional post-first-token stall |

`SlowMockOpenAI` sets high `latency_ms` and zeros both stream knobs.

**Historical bug:** `streamCompletion` used to apply `latency_ms` before the first chunk (unit test `TestLatencyAppliesToJSONAndFirstStreamChunk`). That recreated PendingStretch 502 under always-stream. Fixed: streams use `stream_ttft_ms` only.

## Citest shape (implemented)

One shared stack (`TestValidationLeaseRacePendingStretch`):

1. Pin `ForceUpstreamStreaming=true`.
2. `SlowMockOpenAI(12s)` → N concurrent chats.
3. Wait `pending≥1`, then **hold ≥3s** with `DuplicateGroups==0` and **one owner per inference**.
4. Require **full chat OK** and **first content token** (incremental SSE timing, under ~1s floor) **while `pending≥1`**.
5. Reset fault → wait `pending→0` and terminal (`submitted+skipped`) grew by ≥ peak pending.
6. Subtests on the same stack:
   - `streamClient` — stream client API + timed first-token on each chat
   - `nonStreamClientAlwaysStream` — non-stream client load + dedicated stream TTFT probes

§7b uses the same `SlowMockOpenAI` helper (non-stream client OK).

## Implementation checklist

- [x] Split `latency_ms` (JSON) from `stream_ttft_ms` / `stream_chunk_delay_ms`.
- [x] Unit coverage: `TestLatencyAppliesToJSONNotStream`, `TestStreamTTFTDelaysFirstChunkOnly`, `TestStreamChunkDelayAfterFirstChunk`.
- [x] Stretch + one-owner exclusivity + drain (terminal growth).
- [x] First-token probe via `TryPostGatewayChatCompletionStreamTimed`.
- [x] Shared stack subtests (stream + non-stream always-stream) — no second compose boot.
- [x] Pin `ForceUpstreamStreaming`; align hold (3s) under Validate latency (12s).
- [ ] Manual / CI: run `citest-validation-lease-race`; confirm no first-token 502.

## Non-goals

- Changing Validate to stream.
- Putting `latency_ms` on SSE paths.
- Using HTTP 503 / pause faults for pending stretch (those DELETE the row after local ML failure).
