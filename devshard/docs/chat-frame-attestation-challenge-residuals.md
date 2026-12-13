# Residual plan: chat-frame attestation challenges beyond live classify/log

**Status:** residual / not shipped on-chain yet.  
**Depends on:** event attestation + `ChatFrameEvidence.Validate` / `ChatFrameEventCountEvidence.Validate` (security-audit D1 o1).  
**Related finding (incomplete coverage):** security-audit [H1](./chat-frame-sparse-signature-security-audit.md#h1-chatframeverifier-allows-signing-only-event-1-and-leaving-the-entire-answer-unsigned).  
**Challenge apply home:** `ak/devshard-unified-gateway-challenge` (alongside count-open / span-open).  
**Spec:** [chat-frame-signature-design.md § live recount vs challenge](./chat-frame-signature-design.md#live-recount-vs-decentralized-challenge-why-the-gateway-only-logs) and [§ Evidence](./chat-frame-signature-design.md#evidence).

## Why this exists

Live gateways only **log / classify** attestation problems (`TokenCountMismatch`, `chat_frame_signature_invalid`, `chat_frame_evidence_invalid`, incomplete coverage). They do not slash alone: other participants need a **challenge** they can re-verify.

| Class | What is proven | Today | Decentralized strike |
| --- | --- | --- | --- |
| **Count lie** | Well-formed signed window + one finished open whose classifier ≠ `c_i` | log | count-open (`Validate` then `CountMismatch`) — in flight on challenge branch |
| **Malformed attestation** | Executor **signed** cleartext that is not a legal window shape | warn `chat_frame_evidence_invalid` | this residual (A) |
| **Incomplete coverage (H1)** | Signatures missing where schedule / tail required them; answer left unsigned after an early sig | **local classify** (`Invalid` / `chat_frame_signature_invalid`; landed) | this residual (B) |

Challenger-supplied **opens** that fail `ChatFrameEventCountEvidence.Validate` (multi-event `OpenEvent`, short sibling hashes, …) are **not** strikes against the executor — they are invalid proofs. Warn-log and reject.

---

## A. Malformed signed evidence → executor strike

Malformed attestation does **not** require opening SSE. The signed bytes themselves are the proof: the executor created the attestation wrongly (`c_i > 1`, empty / oversized `event_token_counts`, non-32B `content_hash`, sum of counts above `token_count`, etc.).

**Decision (locked):** strike when `ChatFrameEvidence.Verify(executorKey) == true` and `ChatFrameEvidence.Validate() != nil`. Any honest verifier sharing the same `Validate` rules can agree without the gzip body.

**Work left**

1. Msg / vote shape: compact “signed illegal chat-frame cleartext” (escrow, inference, signed fields, `sig`). No event open.
2. Apply: accept iff `Verify` && `Validate` error; map to executor attestation fault.
3. Gateway / tooling: on `Validate` fail after a verified frame, keep warn and enqueue this challenge class (in addition to count-open when `TokenCountMismatch` with legal `c`).
4. Tests: golden vectors per `Validate` failure with a valid compact `sig`; challenger-malformed opens must not count as executor guilt.
5. Docs sync once the msg lands.

---

## B. Missing / incomplete signatures (H1) → classify now, challenge later

**By example.** Honest hosts sign through the **tail** (and at `SignEvery`). A Byzantine host signs only event 1 (`devshard_receipt`, `token_count = 0`), then streams the entire answer + `[DONE]` with empty `sig`. The gateway saw unfinished attestation; others did not. The answer was never under a signature, so count-open / malformed-cleartext do not apply.

| Horizon | Behavior |
| --- | --- |
| **Now (landed)** | **Gateway-local classification.** If `verified > 0` and finished events remain after the last signed window (or overflow dropped an unsigned tail), `ChatFrameCheck.Invalid` + `chat_frame_signature_invalid`. `verify()` binds `stream_bytes` to the classified event-end prefix (stray blanks allowed; cursor must not reach the end of a later finished event). Serve the client; **do not** slash from this observation alone. |
| **Future** | **Challenge** when signatures are missing where the schedule required them (no tail sig, or fewer signed windows than expected for `SignEvery` / forced tail). Verifiers must not trust one gateway’s private wire log. |

**Why local-only now.** A missing signature is an **absence**. Decentralized proof needs a public binding, e.g. Finish / response (served) hash covering the full answer plus verified chat-frame windows showing gaps, and/or a schedule commitment with signed `token_count` checkpoints. Until that exists, only the observing gateway can claim “N frames were unsigned where a signature was expected.”

**Near-term (classification) — landed**

1. `ChatFrameVerifier` close: incomplete coverage → `Invalid` / `chat_frame_signature_invalid` (local, not network guilt); still sets `Signed` for verified frames.
2. Tests: `IncompleteCoverageAfterEarlySignature`, `IncompleteCoverageAfterOverflow`, `HonestTailSignedIsComplete`, `SignatureCursorMustEndAtEventPrefix`.

**Future challenge work**

1. Expected signature points from frozen session schedule + stream length / content-token total (mandatory tail).
2. Msg: prove expected ≥ K signatures (or a tail through `[DONE]`) but only these verified windows exist, via Finish hash / checkpoints.
3. Apply on unified-challenge; docs sync; mark residual Done for B.

---

## Out of scope here

- Unilateral slash from gateway logs.
- Changing live delivery (still serve the client).
- 33-byte `AddressFromPubKey` curve check (L7 remainder).
- Hash domain tags (`ChatFrameCombine` / `ChatFrameEventHash`) — security-audit **D4** Taken o1; implement on [M11](./chat-frame-sparse-signature-security-audit.md#m11-chatframecombine-lacks-domain-separation-and-32-byte-digest-checks-colliding-byte-for-byte-with-chatframeseed) (challenge branch must match once code lands).
