# Kimi-K2.6 (`moonshotai/Kimi-K2.6`) — overrides & extensions

Provider: Moonshot AI. This doc documents how Kimi-K2.6 deviates from the [universal contract](README.md). For params that behave the same as universal, see the universal contract directly.

## Model facts

| Property | Value | Source |
|----------|-------|--------|
| Provider | Moonshot AI | [[Moonshot-1]](references.md#moonshot) |
| vLLM route id | `moonshotai/Kimi-K2.6` | — |
| Context window | 256K tokens | [[Moonshot-2]](references.md#moonshot) |
| Tool-call parser (vLLM) | `kimi_k2` | [[vLLM-1]](references.md#vllm) |
| Native thinking | yes (via `chat_template_kwargs.thinking`) | [[Moonshot-3]](references.md#moonshot) |

## Deployment requirements

Infrastructure-level constraints that must hold BEFORE this route is served — these are enforced by vLLM engine configuration / flags, NOT by the gateway:

- **Pin vLLM ≥ 0.20.0** — earlier versions crash `EngineCore` with `extract_hidden_states` when penalty fields are forwarded ([[CVE-11]](references.md#security-advisories)). Gateway fallback: if pinned vLLM version is older, also reject `repetition_penalty ≠ 1.0` at the gateway boundary.
- **Disable `pythonic` tool-call parser** — ReDoS via crafted Python-syntax tool calls ([[CVE-1]](references.md#security-advisories)). The Kimi-K2.6 route MUST use `--tool-call-parser kimi_k2`.
- **Images and video are off by default.** The chat template accepts `image_url` / `video_url` content parts; an operator turns each on for the model through `/v1/admin/filters/{model}` ([operations.md](../../devshard/cmd/gateway/docs/operations.md), "Media and text files"). The hosts must then run vLLM ≥ 0.28.0: earlier versions fail on an image that came with a refused request when it is sent again ([[CVE-16]](references.md#security-advisories)), and versions before 0.20.0 crash on special-token literals, which the gateway does not sanitize ([[CVE-10]](references.md#security-advisories)).

## Parameter overrides

*Delta from [chat-api.md universal contract](README.md#supported-parameters-universal-behavior). Listed params behave differently on this route; everything else matches universal.*

| Param | Universal | On Kimi-K2.6 | Why |
|-------|-----------|--------------|-----|
| `safety_identifier` | strip | **pass-through** (string, ≤512 B) | Moonshot consumes the field for abuse tracking on their hosted backend [[Moonshot-1]](references.md#moonshot) |
| `frequency_penalty` | clamp [-2, 2] | **force-rewrite to `0.0`** | Moonshot's K2.6 wire accepts only `0.0`; model-side constraint [[Moonshot-1]](references.md#moonshot) |
| `presence_penalty` | clamp [-2, 2] | **force-rewrite to `0.0`** | same as above [[Moonshot-1]](references.md#moonshot) |
| `max_tokens` / `max_completion_tokens` | pass-through (capped) | global floor | Below 16 the model emits only `</think>` (vLLM strips it as a special token) — see [troubleshooting](troubleshooting.md#kimi-empty-content-think-burn). PR [#1227](https://github.com/gonka-ai/gonka/pull/1227). The global `max_tokens` floor sits far above 16, so the burn is out of reach on this route. |
| `tools[].function.strict` | (silent-strip in universal via `ToolsValidator`) | silent-strip — vLLM `kimi_k2` parser ignores | [[vLLM-1]](references.md#vllm) |

## Native extensions

*Params unique to this route — no equivalent in the universal contract.*

| Param | Type | Behavior | Source |
|-------|------|----------|--------|
| `thinking` | object | `{type: "enabled"\|"disabled"\|"adaptive"\|"auto"}`. `adaptive`/`auto` are client-side opt-in (Claude Code CLI / Kimi clients) and resolve to enabled. Validator mirrors the resolved boolean into `chat_template_kwargs.thinking` and **drops top-level `thinking`** — the chat template only reads from kwargs. Sibling `display` field is silent-stripped ([why](troubleshooting.md#strip-display-thinking-sibling)). | [[Anthropic-1]](references.md#anthropic), [[Moonshot-1]](references.md#moonshot) |
| `thinking_token_budget` | int | Resolution order: (1) if `max_tokens < 256`, force `0` **and** set `chat_template_kwargs.thinking = false`, so thinking is off in the template as well as in the sampler; (2) else if absent, default to `max_tokens / 2`; (3) cap at 96 000 (Moonshot HLE/AIME budget); (4) clamp to `max_tokens − 64` so visible content always has headroom after `</think>`. The budget alone is a vLLM logits processor and is discarded wholesale when the serving node runs speculative decoding [[vLLM-29]](references.md#vllm) [[vLLM-30]](references.md#vllm); the template branch does not depend on one [[Moonshot-6]](references.md#moonshot). Stays top-level — it is a declared vLLM request field [[vLLM-32]](references.md#vllm). See [troubleshooting](troubleshooting.md#kimi-empty-content-think-burn). | [[Moonshot-3]](references.md#moonshot), [[OpenAI-4]](references.md#openai) |
| `messages[].reasoning_content` | string | Pass-through on assistant turns (Kimi multi-turn replay convention) | [[Moonshot-1]](references.md#moonshot) |

<details>
<summary>Thinking sub-shape details</summary>

Accepted values for `thinking.type`:
- `"enabled"` → `chat_template_kwargs.thinking = true`, top-level dropped
- `"disabled"` → `chat_template_kwargs.thinking = false`, top-level dropped
- `"adaptive"` → resolves to enabled. Claude Code CLI and Anthropic extended-thinking SDKs use this as a client-side budget extension; the canonical Anthropic wire enum is enabled|disabled only ([[Anthropic-1]](references.md#anthropic)) — the SDK is meant to resolve `adaptive` into a concrete budget before the HTTP call, but some forwarding paths leak it through.
- `"auto"` → resolves to enabled (synonym for `adaptive`).

Sibling `display` field (Claude Code UI hint, e.g. `"summarized"`) is silent-stripped because it has no vLLM semantics — the value never reaches the chat template.

Pre-existing `chat_template_kwargs.thinking` wins on conflict (no overwrite of explicit caller intent) — with one exception: `max_tokens < 256` force-zeroes the budget and overwrites the kwarg to `false`, the same force the budget itself is set with. A template still asking to think with a zero budget produces the empty-content burn the force-zero exists to prevent, so the two must move together ([why](troubleshooting.md#kimi-empty-content-think-burn)).

**`thinking:disabled` does NOT zero out `thinking_token_budget`.** Kimi-K2.6 empirically ignores the disable hint on hard prompts (math, code) and still emits a `<think>` block ([PR #1202 live measurements](https://github.com/gonka-ai/gonka/pull/1202)), so the validator keeps `ttb = max_tokens / 2` as a safety net — without it, the model burns the entire `max_tokens` on hidden reasoning and the client gets empty content. If the model ever honors the disable hint cleanly, the unused budget has no downside. To genuinely opt out of thinking, send `thinking_token_budget: 0` explicitly — the validator preserves client-set zero. Sending `max_tokens < 256` also force-zeroes ttb (see [troubleshooting](troubleshooting.md#kimi-empty-content-think-burn)).
</details>

## Structured outputs

| Field | Status | Note |
|-------|--------|------|
| `response_format` | ✅ supported (see universal) | xgrammar via vLLM; full schema bounds enforced |
| `structured_outputs` | ❌ **rejected on this route** | Moonshot API does not declare the field — see [why](troubleshooting.md#reject-structured_outputs-kimi) |

## Known model-side bugs we work around

- **Duplicate `tool_calls[].id` emission**: vLLM `kimi_k2` parser has a confirmed counter-collision bug when running with `n>1` — `history_tool_call_cnt` recomputed inside the per-choice loop produces colliding `functions.<name>:<idx>` ids. See [vLLM PR #21259](https://github.com/vllm-project/vllm/pull/21259) review thread. The gateway forces `n: 1` on the wire, so this cannot fire on new completions; duplicate ids in *history* messages are still rejected per OpenAI spec — see [troubleshooting](troubleshooting.md#reject-duplicate-tool-call-id). Clients must rewrite ids client-side per Moonshot's official guidance [[Moonshot-3]](references.md#moonshot).
- **Empty content + `finish_reason=length` when thinking eats the budget**: at small `max_tokens` Kimi-K2.6 burns the entire budget inside `<think>...</think>` and vLLM strips `</think>` as a special token, leaving `content=null`. Mitigated on **two layers**:
  - **Request side**: `thinking_token_budget` resolver (above) — force-zero below 256, default `max_tokens / 2`, content-headroom clamp.
  - **Response side**: hosts that empty-stream while `usage.completion_tokens > 0` are classified as model burn ([[OpenAI-4]](references.md#openai)) — telemetry-only, no quarantine. See [troubleshooting](troubleshooting.md#kimi-empty-content-think-burn).

## See also
- [Troubleshooting](troubleshooting.md)
- [References](references.md)
- [Universal contract](README.md)
