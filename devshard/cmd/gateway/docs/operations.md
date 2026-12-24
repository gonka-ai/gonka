# Operating the gateway

One binary, one SQLite file, one HTTP port. Everything else — escrows, hosts, epochs — is read from the chain and rebuilt at boot. This document is what an operator needs: what is exposed, what can be changed at runtime, what the process does on the way up and down, and what to look at when it misbehaves.

## What is exposed

Three tiers, and the tier decides both who may call it and whether the kill switch applies:

| Route | Auth | Survives the kill switch |
| --- | --- | --- |
| `/v1/chat/completions` | per-model (below) | no |
| `/v1/videos`, `/v1/videos/{id}`, `/v1/videos/{id}/content` | per-model for an order; a video is read and deleted by its caller or the admin ("Video generation") | no |
| `/v1/models` | none — it lists what is routable, nothing caller-specific | no |
| `/v1/status` | none, as above | yes — a gateway disabled on purpose is not unhealthy |
| `/devshard/{id}/v1/chat/completions`, `.../models`, `.../status` | as above, pinned to one escrow | no |
| `/metrics`, `/healthz` | none | yes — the gateway's compose healthcheck reads `/healthz`, which answers 200 without checking anything else ([`deploy/README.md`](../deploy/README.md)); at most 4 scrapes run at once and each is cut at 10 s, both answered 503 ([`metrics/README.md`](../metrics/README.md), "Scrapes") |
| `/v1/requests/{id}` | admin | yes |
| `/devshard/{id}/v1/finalize`, `.../state`, `.../debug/*` | admin | yes |
| `/v1/admin/*`, `/v1/debug/rotation`, `/v1/debug/memstats`, `/v1/debug/heightsync` | admin | yes |
| `/debug/pprof/*` | admin | yes |

The `/devshard/{id}/…` prefix pins a request to one escrow instead of letting the scheduler choose — the recovery surface for an escrow that needs attention on its own. A pinned chat to an escrow the gateway no longer routes answers 404, as an unknown devshard.

`GET /devshard/{id}/v1/debug/signatures` lists the slots that signed each nonce the session still holds signatures for — the retained window plus each validator's highest — so the view stays bounded on a long-lived escrow (`user/session.go`, `dropSignaturesThroughLocked`).

`POST /devshard/{id}/v1/debug/signatures/collect?nonce=N` asks the escrow's group again for its signatures at nonce `N`, which must not be ahead of the session's own, and answers `sig_weight`, `quorum_threshold`, `total_slots` and `has_quorum`. It reaches a live or draining escrow only: the signatures land in that session, which is the one a settlement builds its payload from; a settled or non-resident escrow answers 404. The call is written to the admin audit log.

`/devshard/{id}/v1/debug/inferences` lists every record of the escrow, the sealed ones included: an escrow that settled has sealed all of them, and a live-only view reads as one that served nothing. Sealed records are read back from storage under the state's read lock, so on a large escrow it is a slow call; `/devshard/{id}/v1/debug/pending` reads the live records alone, since a sealed record is never unresolved.

`/debug/pprof/` is the Go runtime profiler (`net/http/pprof`) behind the admin key: the index and every named profile (`goroutine`, `heap`, `allocs`, `mutex`, `block`, `threadcreate`), plus `cmdline`, `profile`, `symbol` and `trace`. It carries no route label, so profiling never shows in the request metrics. A binary profile is fetched with the admin header and read with `go tool pprof`, since the tool cannot send the header itself; `?debug=1` or `?debug=2` on a named profile answers plain text. `profile` and `trace` hold the request for their `seconds` and load the process while they run. `mutex` and `block` stay empty unless `DEVSHARD_ENABLE_CONTENTION_PROFILES` is on.

`/v1/debug/memstats` reads the heap, stack and GC figures through `runtime/metrics` (`api/memory.go`, `readMemory`), which never stops the world, so polling it under load costs no pause; a runtime sample of an unexpected kind answers 500 rather than a zero.

### Configuring a model's filters

Each model's request filters are a preset, filters set over it, or both (`api/admin_filters.go`). A model nobody configured runs its built-in binding — Kimi-K2.6 `kimi`, MiniMax-M2.7 `minimax`, MiniMax-H3 `minimax_h3`, GLM-5.3-Flash `glm_flash` — or `default`. A setting applies to the next request; no restart.

```sh
curl -X PUT -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" \
  "$GATEWAY/v1/admin/filters/Qwen/Qwen3-235B-A22B-Instruct-2507-FP8" \
  -d '{"preset":"glm_flash","filters":{"output_tokens_floor":32}}'
```

The answer is the model's entry: `source` (`stored`, `built_in`, `default`, or `unreadable` for a stored setting the gateway could not read at boot, with its `problem`), `preset`, the `filters` as stored, the `effective` filters, `on_chain`, `updated_at`, the read-only `limits` and any `warnings`. `GET /v1/admin/filters` lists every model the gateway knows of — stored, built-in and every model the chain registers — and `GET /v1/admin/filters/presets` the presets. `DELETE /v1/admin/filters/{model}` returns the model to its built-in binding.

Every filter a built-in preset uses is a knob; [`filters/README.md`](../filters/README.md), "Knobs", lists all of them with their bounds. The ones a new model most often needs:

| Filter | Values | What it does |
| --- | --- | --- |
| `thinking` | `normalize`, `mirror_to_kwargs`, `strip`, `force_on` | where `thinking` / `enable_thinking` go: normalised in place, mirrored into `chat_template_kwargs`, removed, or forced on |
| `thinking_template_key` | a kwargs key | which `chat_template_kwargs` key the template reads thinking from (`thinking` for Kimi, `enable_thinking` otherwise) |
| `thinking_token_budget` | `{force_zero_below, default_divisor, absolute_max, content_headroom}` | lets `thinking_token_budget` through and resolves it; registered models only |
| `empty_answer_counts_tokens` | bool | an empty answer that reports completion tokens counts as the model's, not the host's; registered models only |
| `reasoning_effort` | `{mode: forward or strip, allowed: [...]}` | forwards, strips or narrows `reasoning_effort` |
| `sampling` | `temperature_max`, `top_p_max`, `top_k_max`, `min_p_max`, `repetition_penalty_max` | lowers the global ranges for this model |
| `template_kwargs` | `{forced: {...}, denied: [...]}` | kwargs the template always gets, or never sees |
| `tools`, `parallel_tool_calls`, `reject_json_schema` | `allow`/`reject`, `keep`/`strip`, bool | for a model served without tool calling or schema-guided decoding |
| `force_zero_penalties`, `reject_structured_outputs`, `allow_safety_identifier`, `keep_reasoning_split`, `default_reasoning_split`, `output_tokens_floor` | as named | Kimi's and MiniMax's deltas, open to any model |
| `images`, `videos`, `audio`, `files`, `images_max_count`, `videos_max_count`, `audio_max_count`, `files_max_count`, `images_max_pixels`, `image_tokens_cap`, `video_tokens_estimate`, `audio_tokens_estimate` | `allow`/`reject`, integers | whether a request may carry images, video, audio or text files, off for every model, and how much of them ("Media and text files") |
| `video_generation`, `video_generation_max_per_host`, `video_generation_max_tokens` | `allow`/`reject`, integers | whether the model generates videos through `/v1/videos`, off for every model, how many one host makes at once and the dearest one ("Video generation") |
| `video_generation_min_seconds`, `video_generation_max_seconds`, `video_generation_min_fps`, `video_generation_max_fps`, `video_generation_min_width`, `video_generation_max_width`, `video_generation_min_height`, `video_generation_max_height`, `video_generation_aspect_ratios` | integers, a list of ratios | the length, frame rate, size and shape of a video the model takes ("Video generation") |
| `tools_max_count`, `pattern_budget_bytes` | integers, 1 to 256 and 1 to 8192 | how many entries `tools` may carry (default 256) and how many bytes of distinct regular-expression text one request's schemas may carry (default 4096); any value from 1 up to the ceiling is accepted and a value outside that range is a 400; a setting that stores either knob is unreadable to a gateway release that predates it, which runs the model's built-in filters instead |

A new model with a Kimi-like template but its own key and a cooler temperature is one call:

```sh
curl -X PUT -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" \
  "$GATEWAY/v1/admin/filters/acme/Reasoner-2" \
  -d '{"preset":"kimi","filters":{"thinking_template_key":"enable_thinking","sampling":{"temperature_max":1.2}}}'
```

A PUT that names no preset changes the model's own preset: `{"filters":{"output_tokens_floor":32}}` on Kimi keeps everything else Kimi's preset does. Name `"preset":"default"` to start from the default instead.

A PUT replaces the whole setting. A PATCH (a JSON merge patch) changes only what it names, key by key inside nested filters such as `sampling`, and `null` removes a key. A PATCH that would leave the model no setting is a 400, and one over a stored setting the gateway could not read is a 409 `stored_filter_unreadable`; replace that one with PUT or remove it with DELETE.

```sh
curl -X PATCH -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" \
  "$GATEWAY/v1/admin/filters/moonshotai/Kimi-K2.6" \
  -d '{"filters":{"images":"allow"}}'
```

The entry also shows the model's token limits under `limits`, with `"source": "models"` when the model's default or cap differs from the gateway-wide one (set under `models` in `/v1/admin/settings` or `GATEWAY_MODELS_JSON`) and `"global"` when it runs the gateway-wide default and cap (`GATEWAY_DEFAULT_MAX_TOKENS`, `GATEWAY_MAX_TOKENS_CAP` or their settings keys). A filter PUT cannot change them.

A PUT or PATCH checks that the chain registers the model. An unknown model answers 404 `model_not_on_chain`, and a gateway that has not read the chain's model list yet answers 503 `chain_models_unavailable`. `?allow_off_chain=true` skips the check, for a model that is not registered yet; the answer then carries `on_chain: false`. A setting with `thinking_token_budget` or `empty_answer_counts_tokens` is refused off chain even with the flag, and its audit line carries `engine_crash_risk=true` when the model has no built-in budget. A model that leaves the chain keeps its setting.

#### Media and text files

Images, video, audio and text files are off for every model until an operator turns them on, one model and one kind at a time. A PATCH of `/v1/admin/filters/{model}` does that; a change applies to the next request, without a restart, and is kept across one.

```sh
# what every model takes: the media filters under `effective`
curl -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" "$GATEWAY/v1/admin/filters"

# turn images on for one model, at most 8 in a request
curl -X PATCH -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" \
  "$GATEWAY/v1/admin/filters/moonshotai/Kimi-K2.6" \
  -d '{"filters":{"images":"allow","images_max_count":8}}'

# turn them off again; the other filters stay as they were set
curl -X PATCH -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" \
  "$GATEWAY/v1/admin/filters/moonshotai/Kimi-K2.6" \
  -d '{"filters":{"images":"reject"}}'
```

`GET` and `PATCH` of one model answer its entry, and the list holds one entry per model. What holds for the model is under `effective`, whether its preset or its stored setting put it there. An entry, trimmed to the media filters and the token limits:

```json
{
  "model": "moonshotai/Kimi-K2.6",
  "on_chain": true,
  "effective": {
    "images": "allow", "images_max_count": 8, "images_max_pixels": 178956970, "image_tokens_cap": 4096,
    "videos": "reject", "videos_max_count": 10, "video_tokens_estimate": 8192,
    "audio": "reject", "audio_max_count": 10, "audio_tokens_estimate": 8192,
    "files": "reject", "files_max_count": 10,
    "video_generation": "reject", "video_generation_max_per_host": 2, "video_generation_max_tokens": 500000,
    "video_generation_min_seconds": 1, "video_generation_max_seconds": 120, "video_generation_min_fps": 1, "video_generation_max_fps": 120,
    "video_generation_min_width": 16, "video_generation_max_width": 4096, "video_generation_min_height": 16, "video_generation_max_height": 4096,
    "video_generation_aspect_ratios": []
  },
  "limits": {"default_max_tokens": 4096, "max_tokens_cap": 4096, "max_model_len": 262144, "source": "global"}
}
```

`videos` is video a client sends; `video_generation` is video a host makes ("Video generation" below).

| Filter | Default | Range | What it does |
| --- | --- | --- | --- |
| `images`, `videos`, `audio`, `files`: `allow` or `reject` | `reject` | | a request with a kind that is off is a 400 |
| `images_max_count`, `videos_max_count`, `audio_max_count`, `files_max_count` | 600, 10, 10, 10 | 1 to 999 | the most files of the kind in one request |
| `images_max_pixels` | 178 956 970 | 1 to 178 956 970 | the most pixels the images of one request have together, which bounds the memory a host decodes them in |
| `image_tokens_cap` | 4096 | 1 to 1 048 576 | the most prompt tokens the limiters and the ledgers count for one image, marked `media_estimate`, before its 2 marker tokens; a smaller image counts one token per 28 × 28 pixels, at least 64. 4096 is Kimi-K2.6's limit; set 16384 for a Qwen vision model |
| `video_tokens_estimate` | 8192 | 1 to 1 048 576 | the prompt tokens one video is counted as in the same places. Neither estimate prices the request, and this one refuses nothing |
| `audio_tokens_estimate` | 8192 | 1 to 1 048 576 | the same for one audio clip |

The model's context length sets two more limits: how many images a request may carry and how many pixels one image may have. They hold beside `images_max_count` and `images_max_pixels`, and a request past any of the four is a 400 that names the limit. The entry does not show these two. To find them, look up the entry's `limits.max_model_len` in the table of [`modalities/README.md`](../modalities/README.md), "The context window". When the entry has no `max_model_len`, the gateway does not know the context length and neither applies.

To give a filter back to its preset, set it to `null`; when the setting holds nothing else that is a 400, so use `DELETE /v1/admin/filters/{model}`, which drops the model's whole setting, media included. `/v1/models` lists what is on in the model's `input_modalities`. A default for several models at once belongs in their preset file ([`filters/README.md`](../filters/README.md), "Presets live in `presets/`").

**Turn a kind on only for a model whose hosts take it.** Check first that:

- the model reads that kind of file, and its hosts run vLLM 0.28.0 or later. On an older one an image that came with a refused request fails when it is sent again (CVE-2026-105753), and the gateway cannot prevent that;
- its hosts run devshard v6.2.0 or later. On an older build the executor signs no finish for a file its ML node refuses, so an honest host is charged a miss for a client's unreadable picture ([`docs/race.md`](./race.md), "Error misses");
- its hosts take the kind at all. A host that answers it takes none is passed over for another, and the client gets its 400 only when every host asked said the same; `media_refusals` in `/v1/admin/hosts` counts those answers per host;
- every host's vLLM can decode audio, checked with one clip per host before `audio` is turned on. An engine `5xx` other than `502`, `503` and `504` on a request with files ends in a finish at zero cost; on text it stays a miss. When that finish is sampled, other hosts run the request, and the host gets an invalid result if they can serve it ([`inference-lifecycle.md`](../../../docs/inference-lifecycle.md#7-a-refused-request-finishes-at-zero-cost), section 7). A failure that passes by itself can therefore be judged invalid when other hosts serve the file. `media_refusals` does not count an engine failure;
- one real request is answered, and the validation verdicts on it are clean;
- the model tells pictures apart: ask it about a few pictures whose content you know.

**Leave video off for clients you do not trust.** The gateway bounds a video's bytes and count, never its length or dimensions, which it cannot read without decoding, so a small file can cost a host a lot of memory. vLLM bounds that memory for one request only from 0.35.0 (GHSA-7rxr-ww25-94x6, GHSA-f5pj-75hm-7f5c), so hosts on 0.30 are still exposed.

**Leave audio off for clients you do not trust, and try the model first.** No real audio model has been tried with this gateway. A clip's length is not read, so a small MP3 can hold hours of sound that a host decodes; vLLM's main branch bounds that with `VLLM_MAX_AUDIO_DECODE_DURATION_S` and `VLLM_MAX_AUDIO_DECODE_BYTES`, which the hosts set, not the gateway; check that their release has them.

What a client may send, and what it costs:

- Files come inside the request, as `data:image/png;base64,...`; a remote URL is a 400.
- Audio comes as `{"type":"input_audio","input_audio":{"data":"<base64>","format":"wav"}}`, WAV or MP3, with no `data:` prefix; `audio_url` is a 400.
- A text file comes as `{"type":"file","file":{"filename":"notes.md","file_data":"data:text/markdown;base64,..."}}`: plain text, Markdown, CSV, JSON, source code, anything that is UTF-8. A PDF or another binary file is a 400, and so is `file_id`. The gateway puts the file's name and text into the message, so any model reads it, it needs nothing of the hosts, and it counts, costs and is refused as the same text pasted. A capture of a request whose attempts all failed holds that text, as it holds pasted text ([`api/README.md`](../api/README.md), "Request capture").
- Images are PNG, JPEG, WebP or GIF, 200:1 in sides at most; videos are MP4 or WebM. A file that is cut off or malformed is a 400 ([`modalities/README.md`](../modalities/README.md), "Files").
- A picture may have at most 784 pixels for each byte of its file, because a host is paid at most for the request's bytes. Photos and screenshots pass; a nearly blank page at a high resolution is a 400 that asks for a smaller one.
- The whole request must fit about 9.4 MB, so a file is at most about 7 MB.
- The escrow reserve is priced by the request's bytes, so a large file holds that much of the balance until the request finishes, and the surplus then returns. Size the escrow `amount` for it: the balance an escrow keeps to stay in service covers the model's context as text, about 1 MB for a 262 144-token model, not a 9.4 MB body.
- The bodies of all requests with media, from admission until their race and its refusal votes are over, fit in `GATEWAY_MAX_MEDIA_REQUEST_BYTES` (256 MiB). A request past it is a 503 with `Retry-After`, reason `media_budget_full`; one caller holds at most half of it, and past that gets a 429, reason `media_share_full`. Every key's requests are one caller, and all keyless ones together are one, so a broker behind a single key needs a budget twice the size it means to use.
- A gateway release that predates these filters reads a setting that stores any of them as unreadable and runs the model's built-in filters.

#### Video generation

Generating videos is off for every model until an operator turns it on for one, through the same route as images:

```sh
curl -X PATCH -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" \
  "$GATEWAY/v1/admin/filters/$VIDEO_MODEL" \
  -d '{"filters":{"video_generation":"allow","video_generation_max_per_host":2,"video_generation_max_tokens":500000}}'
```

| Filter | Default | Range | What it does |
| --- | --- | --- | --- |
| `video_generation`: `allow` or `reject` | `reject` | | an order for a model that is off is a 400 |
| `video_generation_max_per_host` | 2 | 1 to 64 | how many videos one host makes for this gateway at once; with every host full an order is a 503 with `Retry-After: 30` |
| `video_generation_max_tokens` | 500 000 | 1 to 235 929 600 | the dearest video a client may order; a dearer one is a 400 that names both numbers |
| `video_generation_min_seconds`, `video_generation_max_seconds` | 1, 120 | 1 to 120 | how long a video may be |
| `video_generation_min_fps`, `video_generation_max_fps` | 1, 120 | 1 to 120 | its frame rate |
| `video_generation_min_width`, `video_generation_max_width` | 16, 4096 | 16 to 4096 | its width in pixels |
| `video_generation_min_height`, `video_generation_max_height` | 16, 4096 | 16 to 4096 | its height in pixels |
| `video_generation_aspect_ratios` | `[]`, any shape | `W:H`, each part 1 to 4096 | the shapes a video may have |

An order outside these is a 400 before any host is asked, for example `model "MiniMaxAI/MiniMax-H3" does not make this video: seconds must be between 4 and 15, got 20`. An order that leaves out `size`, `seconds` or `fps` asks for 1280x720, 4 s and 24 fps, and these are checked like given values. A minimum above its maximum is refused. A size has a ratio when its shape is within 5% of it: 1344x768 and 832x480 count as 16:9, 1280x768 does not. The host sends the engine the nearest of `21:9`, `16:9`, `4:3`, `1:1`, `3:4` and `9:16`, so a model allowed another ratio still gets one of these names.

`MiniMaxAI/MiniMax-H3` has a built-in preset with 4 to 15 seconds, 24 fps, sides of at least 32 pixels and those six ratios; generation stays off until an operator turns it on. 1920x1080 for 15 seconds costs 729 000 tokens, above the default `video_generation_max_tokens`. The engine rounds each side of an H3 video down to a multiple of 32, so 1280x720 is made as 1280x704 and 1920x1080 as 1920x1056, while the gateway checks, prices and shows the size that was ordered; a side under 32 would round to 0.

```sh
curl -X PATCH -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" \
  "$GATEWAY/v1/admin/filters/MiniMaxAI/MiniMax-H3" \
  -d '{"filters":{"video_generation":"allow","video_generation_max_tokens":750000}}'
```

A gateway older than these filters reads a stored setting that carries one as unreadable and runs the model on its built-in preset, which has video generation off; its PATCH of that model answers 409 until a PUT or DELETE replaces or removes the setting.

With generation on, `video` is among the model's `output_modalities` in `GET /v1/models`.

A client orders a video, asks for it until its `status` is `completed` or `failed`, and fetches the file. An order's body may be 64 KiB; a larger one is a 413:

```sh
curl -H "Authorization: Bearer $API_KEY" -H "Content-Type: application/json" "$GATEWAY/v1/videos" \
  -d "{\"model\":\"$VIDEO_MODEL\",\"prompt\":\"a cat on a windowsill\",\"size\":\"1280x720\",\"seconds\":4,\"fps\":24}"

curl -H "Authorization: Bearer $API_KEY" "$GATEWAY/v1/videos/$VIDEO_ID"
curl -H "Authorization: Bearer $API_KEY" -o cat.mp4 "$GATEWAY/v1/videos/$VIDEO_ID/content"
curl -X DELETE -H "Authorization: Bearer $API_KEY" "$GATEWAY/v1/videos/$VIDEO_ID"
```

The first two answer the same object:

```json
{"id":"video_4f0c...","object":"video","model":"wan","status":"in_progress","progress":40,"created_at":1797982790,"size":"1280x720","seconds":"4","fps":24,"error":null}
```

`progress` is the percentage the host's ML node reports, and 100 once the video is `completed`.

**The same order again.** While a video is `queued` or `in_progress`, the same order with the same key answers 200 with that video and its id, and is not charged again; the order is compared by its fields, `seed` included. To get two variants at once, send different seeds. Once the video is `completed`, `failed` or deleted, the same order makes a new one. Orders without a key are never matched, because all such callers share one identity: each makes its own video. The `X-Request-Id` of a repeat is the first video's id, and a repeat writes no log line.

**What it costs.** `width × height × fps × seconds / 1024` tokens at the escrow's price per token: 86 400 tokens for the order above, 500 000 for about 23 seconds of the same. The price is reserved in the escrow while the video is made, so an escrow must hold it several times over to make videos in parallel. A video that was not made costs nothing, except when the gateway restarts before a host has acknowledged the order, or the escrow closes before the order is sent: that nonce is paid in full.

**Before turning it on**, check that:

- the model's hosts run devshard v6.2.0 or later, with an ML node that has the video plugin for vLLM-Omni ([`devshard/docs/video-generation.md`](../../../docs/video-generation.md), "What the ML node has to serve"). An older devshard refuses the body as a malformed chat;
- no shadow host applies to the model. A video order cannot be repeated as a probe, so the nonce of a shadow host would wait for a chat that never comes and the escrow would serve nobody. Where the network names shadow hosts, give the model an empty list: `{"models":{"<model>":{"participants":{"shadow":[]}}}}` ("The participants setting").

**Decide who may order.** No limit is per caller: one caller can take every place on the hosts and spend the escrows up to `max_tokens` a video. Keep the model's `access` at `api_key` or `admin_only`, never `open` ("Who may call what").

**A host's file is not verified.** Validators check the tokens a host claims and one step of the generation, and in this version a failed step is only logged. Nobody checks what the file shows, so turn generation on for a model whose hosts you know. The file stays on the host for 24 hours, and is gone if the host is.

`video generated` (Info) and `video not generated` (Warn) carry the video's id as `request`, its `escrow`, `nonce`, `host`, `model` and `duration_ms`, and the second a `reason`: `request_refused`, `generation_failed`, `host_unavailable` or `interrupted`. An `error` on it holds only the status when a host refused the nonce, never the host's text. `video request failed` (Warn) is a client's call that failed on a host or on the store: the client reads a general sentence, the line has the cause. `a video's state was not saved` (Error) carries the `escrow` and `nonce`: the store refused the write, so a restart may follow the video from an older state.

### Which setting wins

A model's request is shaped by several sources. Each owns its own part, and where two touch the same value, the order below decides. Nothing here is a tie: the first source that applies wins.

**Which filters a model runs** (`filters.ProfileSet.For`):

| Order | Source | Applies when |
| --- | --- | --- |
| 1 | the operator's stored setting (`PUT` or `PATCH /v1/admin/filters/{model}`) | a row exists and the gateway could read it at boot |
| 2 | the model's built-in preset (`models` in `filters/presets/<name>.json`) | no readable row |
| 3 | `filters/presets/default.json` | neither |

Within one setting: a knob the setting sets beats the preset it names; a setting that names no preset is composed over the model's built-in preset (order 2), else `default`. A setting the gateway could not read at boot is not applied at all: the model runs order 2 or 3, and the entry shows `source: unreadable` with the `problem`, until the operator replaces or deletes it.

**What a request finally carries:**

| Value | Who decides, highest first | Why |
| --- | --- | --- |
| request invariants: `n`, `top_logprobs` ≤ 5, `return_token_ids`, `stop_token_ids` vocabulary, schema and `chat_template_kwargs` bounds, unknown-parameter refusal | the gateway's own rules, then the host, which re-pins the same values | they protect reservation accounting, validation and vLLM; no setting can loosen them |
| `max_tokens` the client named | `max_tokens_cap` (`models.<id>.max_tokens_cap` in `/v1/admin/settings`, else `GATEWAY_MAX_TOKENS_CAP`), then `output_tokens_floor` | the floor raises first and the cap clamps after, so **the cap wins**: it prices the reservation. An admin key skips the cap but not the floor |
| `max_tokens` the client left out | `default_max_tokens` (`models.<id>.default_max_tokens`, else `GATEWAY_DEFAULT_MAX_TOKENS`), raised to `output_tokens_floor` but never by the floor above the cap | a default below the floor would hand the model the budget the floor exists to prevent; the floor still cannot reserve more than the cap prices. A default set above the cap is the operator's own choice and is kept. An admin key skips the cap here too |
| `thinking_token_budget` | the model's budget, resolved against the final `max_tokens` | it reads the resolved value: a cap below `force_zero_below` silences thinking on every request that names a budget, and a default below it on every request that names none |
| sampling ranges | the global bound, then the model's `sampling` limit | a model limit only narrows |
| who may call the model, whether it is routed | `models.<id>.access`, `rotation_models_json`, escrows | filters never open or route a model; a filter refusal (for example `tools: reject`) is answered before the access check, as every filter refusal is |
| context length | the chain's `--max-model-len`, else `models.<id>.max_model_len` | filters do not read it; a host refuses an over-long request and the engine retries elsewhere |
| streaming upstream, logprobs handling | `GATEWAY_FORCE_UPSTREAM_STREAMING`, `GATEWAY_LOGPROBS_OPTIMIZATION_OVERRIDE` and their settings keys | independent of filters |

A filter entry lists `warnings` when the settings' limits override its filters — a cap below the floor, a cap below the budget's `force_zero_below`, or a default budget below it — so the conflict is visible where the filters are edited. Neither PUT refuses it: the two are edited separately and either order must be possible.

A cached reply is keyed on the normalized body, the model and the empty-answer exemption, so a filter change never serves a reply produced under the old filters; entries also expire within the cache TTL. A cached reply is also removed when its nonce is voted invalid (seen only while the nonce ledger, `DEVSHARD_STATS_ENABLED`, is on), when the chain's effective epoch changes, and when its participant is marked suspicious; a reply a suspicious host wins is not stored; a client can skip it per request with `Cache-Control: no-cache` or `no-store` ([`api/README.md`](../api/README.md), "What the client controls").

### When a release changes the presets

Presets are code: a release can change them, and the gateway applies the change at boot.

- **A model on its built-in preset** runs the new values at once.
- **A stored setting** keeps only its preset name and the knobs it sets. At boot it is recomposed over the release's preset, so it follows every value it does not set itself and keeps every value it does. A setting that named no preset follows the model's current built-in preset; if a release rebinds the model, the setting's base moves with it.
- **A stored setting that no longer reads** — its preset was renamed or removed, a knob it sets was renamed, or a new rule refuses its combination — is not applied. The gateway logs a warning at boot, the model runs its built-in preset, and the entry shows `source: unreadable` with the reason. Re-PUT the setting in the new form or DELETE it.
- **A preset file the release cannot load** stops the release at its own tests; it never reaches a gateway.

To pin a model to exact values across releases, PUT every knob that matters to you; a preset you name only sets the values you leave out.

### A new version of a model

The chain names a new version with a new model id. Every setting is keyed by the exact id — filter settings, built-in bindings, the `models` block — so nothing carries over: the new id runs the `default` preset and is admin-only until it is configured. Configure it with one PUT that names the preset of the version it replaces, and give it its `models.<id>` block, with its `access`, in `/v1/admin/settings`.

### Who may call what

`api/routes.go`, `authorizeModel`. Three tiers per model, from `access` under `models.<id>` (or the network `access` for a model with no block of its own):

| Tier | Who |
| --- | --- |
| `open` | anyone |
| `api_key` | a caller presenting an active client key ("Client API keys" below) |
| `admin_only` | a caller presenting `DEVSHARD_ADMIN_API_KEY` |

**Two behaviours to know before editing it:**

- A model with no `access` of its own and no network `access` is `admin_only`. A deployment starts with no entries, so until the operator names a model `open` or `api_key` only the admin reaches it, and creating a client key alone opens nothing. While any model is `open` the gateway logs a warning naming it, at startup and after every admin override, since an open model spends the operator's escrows for any caller.
- With `DEVSHARD_ADMIN_API_KEY` unset the whole admin surface answers **404, not 401** — the routes do not exist rather than rejecting the caller. A "route not found" on `/v1/admin/…` usually means the key is missing, not the path. Without it no one can set `access` either, so every model stays admin-only and the gateway serves no client.

An admin key satisfies every tier, so admin calls never need a second key. A `PUT` of the settings replaces the whole override set, so a `PUT` that leaves out `models` drops every model's admin block, and a model with no `access` of its own is then reachable only as the network `access` and `GATEWAY_MODELS_JSON` allow; a `POST` changes only the fields it names ("Configuration").

The `models` setting is also the list of models the gateway offers (`config.Config.Offers`): a model named in it answers 503 when nothing currently routes to it, and a model named in it nowhere answers 400 while any model is routable — an empty registry answers 503 for every model instead.

### Per-model settings

Every setting that applies to the whole network can also be set for one model, under `models.<id>` in `/v1/admin/settings`, with the same key as the network setting: `{"max_burns_per_request": 16, "models": {"MiniMaxAI/MiniMax-M2.7": {"max_burns_per_request": 8, "host_cutoff_max_ms": 60000}}}`. A field a model leaves out inherits the network value, and `max_model_len` is the one key only a model has. The same JSON in `GATEWAY_MODELS_JSON` sets them at boot; the admin value wins per model and per field. The whole configuration is validated again with each model's values laid over it, so a model that raises `host_cutoff_max_ms` past its own `perf_ejection_max_seconds` is refused as `models[<id>].host_cutoff_max_ms`. Process-wide keys (the kill switch, the buffers, the funding loop, `engine_max_concurrent_timeout_votes`, `perf_host_staleness_seconds`) are not accepted under `models`: a 400. A stored block for a model `rotation_models_json` no longer lists does not stop the gateway starting, and does not stop a key being created or revoked: the boot logs a warning and the block is ignored. Every settings write is then refused with a 400 naming the model until `{"models": {"<id>": null}}` clears it. `config/README.md` has the key rules.

### Client API keys

Client keys live in the `api_keys` table of `gateway.db`, **in plain text**: the storage directory and every archive of it are as secret as the keys. They are managed through the admin API and apply on the next request, with no restart.

| Call | What it does |
| --- | --- |
| `GET /v1/admin/api-keys` | lists every key as `id`, `source`, `label`, `created_at`, `revoked` and `revoked_at`, never a key value |
| `POST /v1/admin/api-keys` | creates a key from `{"label": "...", "key": "..."}`, both optional; without `key` the gateway generates one; the answer carries the key |
| `GET /v1/admin/api-keys/{id}` | one key with its value, audit-logged without it; a legacy environment key has no value |
| `DELETE /v1/admin/api-keys/{id}` | revokes the key; the row stays, and a second revoke answers 200 with the first revoked time |

```
curl -X POST -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" -d '{"label":"billing"}' "$GATEWAY/v1/admin/api-keys"
{"id":"3f9a1c2e","label":"billing","created_at":"2026-01-02T03:04:05.000000000Z","revoked":false,"key":"sk-..."}
```

The `id` is the first eight hex characters of the key's SHA-256, the `api_key_id` the request record carries ("The request record"). A create whose `id` exists, revoked or not, answers 409, so an id is never reused. A supplied key shorter than 16 characters, containing whitespace (no `Bearer` header can carry it) or equal to the admin key answers 400. To rotate a key, create the new one and revoke the old one.

An `api_key` model needs an active key. Revoking the last active key while the network `access` or any model's `access` is `api_key` answers 409, and a settings write that leaves such a model with no active key answers 400. A gateway whose database holds no key and whose settings put a model on `api_key` still starts, and logs a warning that an `api_key` model has no active key, so the first key can be created. A settings write is refused only when it creates that state, so the kill switch and every other setting stay writable until a key exists, and the rule binds again once a key does. A stored block for a model `rotation_models_json` no longer lists is ignored, so it never counts as an `api_key` model. A `DEVSHARD_ADMIN_API_KEY` equal to an active client key fails the boot: a client key must differ from the admin key. The `api key created`, `api key read` and `api key revoked` audit lines carry the `api_key_id` and `api_key_label`.

### Legacy inputs

- Legacy `model_limits` (deprecated, removal planned for v7 or v8): the settings key is still accepted and read as `models.<id>` with the same field names; set `models.<id>` instead, which wins field by field, and a boot or a write holding the key logs a warning.
- Legacy `model_access` (deprecated, removal planned for v7 or v8): the settings key is still read as `models.<id>.access`; set `models.<id>.access` instead, which wins when both name the model, and a boot or a write holding the key logs a warning.
- Legacy `DEVSHARD_API_KEYS` (deprecated, removal planned for v7 or v8): the variable is still read, comma-separated and each key at least 16 characters, and its keys are active beside the database keys; create them through `POST /v1/admin/api-keys` instead. The list and a read by id show them with `source` `env`, no value and no `created_at`, and they cannot be revoked or created again through the API (409): to remove one, move its clients to a new key, then unset the variable.

### The kill switch

`modes.disabled` (env `DEVSHARD_GATEWAY_DISABLED`, or `disabled` through the admin settings endpoint) stops serving clients while leaving `/metrics`, `/healthz`, `/v1/status`, the admin surface and the recovery surface up — so a gateway can be taken out of service and still be inspected, settled and drained.

With `disabled_redirect_url` set it answers **308** with the new URL in both the header and the body; without one, **503** with `disabled_message`. The distinction matters to clients: a 308 is a permanent move, a 503 is "come back later".

## Configuration

Three layers, later wins:

1. **Defaults** — `config/defaults.go`, `Defaults()`. The only place a default lives.
2. **Environment** — read once at boot, in `env/` and nowhere else. `env.Load` returns *what is set* (a nil pointer is unset), so an unset variable can never overwrite a default with a zero.
3. **Admin overrides** — the fields of `config.Overrides`, written through `/v1/admin/settings`, persisted in the store and reloaded at boot. A `POST` is a patch over the stored overrides (`Overrides.Merged`): a field it names replaces the stored one, a field it sets to `null` is cleared back to the layers below, and every other field stays. A `PUT` is the whole document and replaces the stored one. Writes are applied one at a time, so two operators patching at once cannot lose each other's fields. They take effect without a restart: the config is an immutable snapshot swapped whole, and every reader loads it per request. The `settings written` audit line carries the method, the open models, the kill switch and the three `participants` lists as they stand after the call. A `POST` patches `models` per model and per field, and a model set to `null` drops its admin block.

Parse failures are accumulated, so a boot reports **every** misconfigured variable at once rather than one per restart.

### Variable names

Each variable is read under one name only. `DEVSHARD_CHAIN_GRPC` and `DEVSHARD_CHAIN_RPC` fall back to `NODE_GRPC_URL` and `NODE_RPC_URL`. Two grammars apply. The lenient one covers every `DEVSHARD_*` variable and eight `GATEWAY_*` limits — `GATEWAY_DEFAULT_MAX_TOKENS`, `GATEWAY_MAX_TOKENS_CAP`, `GATEWAY_MAX_CONCURRENT_REQUESTS`, the four `_TOKENS_PER_10000_WEIGHT` limits and `GATEWAY_MAX_INPUT_TOKENS_IN_FLIGHT`. It reads booleans in devshard's shared grammar (`on`, `off`, `yes`, `no` as well as `true` and `false`), `DEVSHARD_STATS_TOKENIZER` among them, except the three height-sync switches, which keep their own spellings: `DEVSHARD_GATEWAY_CHAIN_ORACLE` and `DEVSHARD_HEIGHTSYNC_HEARTBEAT` are on only for `true`, `1` or `on`, and `DEVSHARD_REQUIRE_HEIGHT_SEED` is off only for `0`, `false`, `off` or `no`; `DEVSHARD_GATEWAY_HOST_PING_INTERVAL`, `_TIMEOUT` and `DEVSHARD_QUIET_SETTLE_DELAY` as durations (`15s`); `DEVSHARD_POC_REQUEST_MODE` in any letter case. A lenient value that is unparsable, negative, or zero where zero means the default (`GATEWAY_DEFAULT_MAX_TOKENS`, `GATEWAY_MAX_TOKENS_CAP`, the four `_TOKENS_PER_10000_WEIGHT` limits, the transaction, cache, port and snapshot settings, `DEVSHARD_MAX_CONCURRENT_RUNTIME_BUILDS`, `DEVSHARD_MAX_CONCURRENT_PROMPT_COUNTS` and `DEVSHARD_GATEWAY_HOST_PING_CONCURRENCY`) is ignored with a warning naming the variable, so the default applies. A `GATEWAY_INPUT_TOKENS_PER_10000_WEIGHT` or `GATEWAY_OUTPUT_TOKENS_PER_10000_WEIGHT` set alone also sets its PoC limit unless it equals the default. Every other `GATEWAY_*` variable is strict and refuses a bad value at boot. An **empty** value counts as unset.

Four defaults shape a first deployment: the nonce ledger (`DEVSHARD_STATS_ENABLED`) is off, `DEVSHARD_POC_REQUEST_MODE` is `relaxed`, `DEVSHARD_LOG_FORMAT` is `json`, and `GATEWAY_MAX_CONCURRENT_REQUESTS` is 2048. These variables are not read, and setting one has no effect:

- `DEVSHARD_CAPACITY_AWARE_LIMITS` — the weight model is always on;
- `DEVSHARD_ROUTE_PREFIX` — a prefix is set per escrow, through `route_prefix` in `DEVSHARDS_JSON`;
- `DEVSHARD_ESCROW_ID`, `DEVSHARD_MODEL`, `DEVSHARD_STORAGE_PATH` and a raw `DEVSHARD_PRIVATE_KEY` — escrows come from `DEVSHARDS_JSON`, whose entries also need `model` and `private_key_env`;
- `LOG_FORMAT` (only `DEVSHARD_LOG_FORMAT` is), `DEVSHARD_LOG_LEVEL`, `DEVSHARD_HEIGHTSYNC_PROBE_INTERVAL`, `DEVSHARD_GATEWAY_HEIGHTSYNC_PEER_MATRIX`, `DEVSHARD_META_DRAIN_TIMEOUT_SECONDS`, `DEVSHARD_CAPTURE_SHORT_CONTENT_*`;
- `GATEWAY_AGGREGATE_*`, `GATEWAY_CLASSIFY_*` and `GATEWAY_ERROR_STREAM_MAX_ATTEMPT_BYTES` — buffered replies are bounded by `GATEWAY_MAX_BUFFERED_RESPONSE_BYTES`.

`DEVSHARD_PUBLIC_API=none` is refused: the phase observer needs the public API.

Signing keys are addressed **by the name of the variable that holds them**, never by value: `escrows_json` and `rotation.models_json` carry `private_key_env`. Log lines and errors name the variable, never the key.

### The knobs that decide behaviour

| Variable | Default | What it decides |
| --- | --- | --- |
| `DEVSHARD_PORT` | 8080 | the listening port |
| `DEVSHARD_CHAIN_ID` | empty | the chain id the gateway signs its transactions for; empty asks the node over `DEVSHARD_CHAIN_GRPC` or its RPC fallback, and a configured value wins over the node; a node whose `app.toml` has `grpc.enable` and `api.enable` both false cannot answer it, so set it there ([`chain/README.md`](../chain/README.md), "The gRPC transport") |
| `DEVSHARD_STORAGE_DIR` | `$HOME/.cache/gonka-gateway` | where `gateway.db` and the escrow storage live |
| `DEVSHARD_SESSION_RETENTION_EPOCHS` | 2 | how many epochs before the effective one an escrow's session directory stays on disk; `0` keeps every one, and `1` is raised to 2, the hosts' own horizon ("Session storage" below) |
| `GATEWAY_MAX_CONCURRENT_REQUESTS` | 2048 | the hard admission ceiling; `0` sets no static cap and lets the weight model decide alone |
| `GATEWAY_ADMISSION_QUEUE_WAIT_MS` | 300000 | how long a request waits for a slot before 429 |
| `GATEWAY_ADMISSION_QUEUE_PER_SLOT` | 4 | how deep the queue is allowed to grow per slot |
| `GATEWAY_MAX_BUFFERED_RESPONSE_BYTES` | 512 MiB | **every** reply being assembled or recorded for the response cache, at once, including each live stream log until its race ends |
| `GATEWAY_MAX_BUFFERED_REQUEST_BYTES` | 128 MiB | **every** chat body being read and normalised, at once, until its normalisation returns; a request waiting at the limiter holds none of it (`GATEWAY_MAX_QUEUED_REQUEST_BYTES` bounds those); a body past it is answered 503, except the admin key's, which it never refuses though its bodies count in it; at least 10 MiB ([`request.md`](request.md), "Order of operations") |
| `GATEWAY_MAX_BUFFERED_REQUEST_BYTES_PER_CALLER` | 32 MiB | the share of that budget one caller (one API key, or every keyless and unknown-key request together) may hold at once while its bodies are read and normalised; the admin key takes no share and counts only against the whole budget; a body past it is answered 429 with `Retry-After` (a body past the whole budget is answered 503); a caller's requests waiting at the limiter hold none of the share; at least 10 MiB; a value above `GATEWAY_MAX_BUFFERED_REQUEST_BYTES` is the whole budget, so lowering only the budget below 32 MiB boots with a share equal to the budget ([`request.md`](request.md), "Order of operations") |
| `GATEWAY_RESERVED_BUFFERED_REQUEST_BYTES` | 32 MiB | the last part of `GATEWAY_MAX_BUFFERED_REQUEST_BYTES` that only a request that is its caller's only body in flight may fill, so one caller's further bodies cannot reach into it, though distinct callers sending one body each can still fill it and then only the admin key passes the full budget; a body that would reach into it otherwise is answered 503; it never leaves less than one caller's share outside it; 0 turns it off ([`request.md`](request.md), "Order of operations") |
| `GATEWAY_MAX_CONCURRENT_NORMALIZATIONS` | 64 | how many chat bodies may be normalised at once across all callers; one past it is answered 503 with `Retry-After` at once instead of waiting, except for the admin key, which is never turned away; 0 means unlimited ([`request.md`](request.md), "Order of operations") |
| `GATEWAY_MAX_QUEUED_REQUEST_BYTES` | 4 GiB | the normalised bodies of **every** request waiting in the admission queue, at once, across all models and callers, with no share per caller: a request is charged its body when it starts waiting and gives it back when its wait ends, admitted or not, and a request that does not wait is never charged; a request that would pass it is refused at once with 503, `Retry-After: 1`, the text "the gateway is holding as many queued request bodies as it can" and the rejection label `queue_bytes`, and a full queue (`GATEWAY_ADMISSION_QUEUE_PER_SLOT`) is judged first; the default holds 2,680 waiting bodies of 1,602,104 bytes (400k tokens), 1,073 of 4,002,104 bytes (1M tokens) or 455 of the largest body a host takes (9,435,136 bytes); between 10 MiB, so one largest body can always wait, and 1 TiB; retuned live ([`request.md`](request.md), "Order of operations") |
| `GATEWAY_MAX_MEDIA_REQUEST_BYTES` | 256 MiB | the normalised bodies of **every** request with an image, a video or audio, at once, from before the limiter until the race has reported and no refusal vote still needs the prompt; text requests never count; a request past it is answered 503 with `Retry-After`, and one caller past half of it, or past one largest body when that is more, is answered 429, the admin key excepted; hosts are sent copies, so the heap this bounds is a multiple of it; at least 10 MiB; retuned live ("Media and text files") |
| `GATEWAY_MIN_CLIENT_READ_BYTES_PER_SECOND` | 64 KiB/s | the slowest average a client may read one reply at, after a 30-second allowance, before its write fails; between 1 B/s and 1 GiB/s ([`api/README.md`](../api/README.md), "Streaming the reply") |
| `DEVSHARD_CHAT_CACHE_MAX_BYTES` | 256 MiB | the response cache |
| `GATEWAY_DEFAULT_MAX_TOKENS` / `GATEWAY_MAX_TOKENS_CAP` | from `filters` | the output budget a request gets and may ask for |
| `DEVSHARD_ESCROW_ROTATION_ENABLED` | false | whether the epoch bridge creates and retires escrows |
| `DEVSHARD_ESCROW_ROTATION_SETTLEMENT_ENABLED` | false | whether retirement settles or only parks; a model's own `settlement_enabled` in the models JSON overrides it |
| `DEVSHARD_ESCROW_ROTATION_PREVIOUS_EPOCH_SETTLEMENT_ENABLED` | false | settles parked and deadline escrows once their chain epoch is over, never inside it; a model's own `previous_epoch_settlement_enabled` in the models JSON overrides it |
| `GATEWAY_ROTATION_SETTLE_MARGIN_BLOCKS` | 600 | blocks before an escrow's settlement deadline at which it is parked for settling; at least 1; a margin the measured block time (over at least 100 blocks) makes shorter than two settle windows is journalled as `settle margin shorter than two settle windows`, once per episode; the margin is never refused |
| `DEVSHARD_ESCROW_ROTATION_PRE_POC_BLOCKS` | 300 | how early the bridge starts |
| `DEVSHARD_ESCROW_ROTATION_MODELS_JSON` | empty | the models rotation keeps escrows for, each with `model_id`, `temp_count`, `amount` and `private_key_env`; optional are `target_count` (1), `reserve_count` (1, `0` turns reserves off), `max_unsettled` (the target, temp and reserve counts plus 4), `full_context_slots` (2) and the model's own `settlement_enabled` and `previous_epoch_settlement_enabled`; empty rotates no model |
| `GATEWAY_WARM_NEW_ESCROWS` | true | whether a new escrow is taught to its group before serving |
| `GATEWAY_CHAIN_SNAPSHOT_MAX_AGE_SECONDS` | 60 | how stale the chain snapshot may be before requests are refused 503; `0` disables the gate |
| `GATEWAY_CHAIN_VERSIONS_POLL_INTERVAL_SECONDS` | 15 | how often each candidate host's `/v1/versions` is polled for PoC-validation capability; 1 to 86 400; a host's last good answer lives three intervals |
| `GATEWAY_ENGINE_RECEIPT_TIMEOUT_MS` | 5 000 | receipt deadline; doubled when the body's byte estimate is above 100 000 tokens |
| `GATEWAY_ENGINE_FIRST_TOKEN_FLOOR_MS` | 6 000 | lower bound on the first-token curve |
| `GATEWAY_ENGINE_FIRST_TOKEN_CEILING_MS` | 30 000 | upper bound, whatever the host's own p75 asks for; the first-token deadline itself for a request with images, video or audio, so a higher value makes such a request wait that long for a silent host |
| `GATEWAY_ENGINE_INTER_CHUNK_STALL_MS` | 30 000 | silence after first content before an attempt is stalled |
| `GATEWAY_ENGINE_LOSER_GRACE_MS` | 600 000 | how long a loser may keep running after the crown |
| `GATEWAY_ENGINE_HEDGE_FIRST_TOKEN_FLOOR_MS` | 1 500 | lower bound on the slow-start hedge that starts a second attempt before the judged deadline; never for a request with images, video or audio; `0` turns it off |
| `GATEWAY_ENGINE_MAX_STARTED_ATTEMPTS_PER_REQUEST` | 3 | attempts one request may start in all, hedges and retries included; past it no hedge or retry starts, and the request is answered overloaded when no attempt of it is alive; `0` never caps ([`routing.md`](routing.md), "The burn cap of a request") |
| `GATEWAY_ENGINE_MAX_ATTEMPTS_PER_REQUEST` | 2 | attempts one request may make at a host group's slots; `0` bounds it only by the group |
| `GATEWAY_DRAIN_TIMEOUT_SECONDS` | 2 400 | bound on a race after its client leaves; at least 1 200, the streaming hard timeout |
| `GATEWAY_MODELS_JSON` | unset | per-model overrides of the network settings, `{"<model id>": {"<setting>": value}}`; the admin value wins per model and per field. See "Configuration" |
| `GATEWAY_ENGINE_MAX_CONCURRENT_TIMEOUT_VOTES` | 64 | chain votes for unfinished nonces being posted at once, and as many again for refusals that carry media, not a bound on settling escrows; one past it waits for a poster rather than being dropped |
| `DEVSHARD_STATS_ENABLED` | false | the per-nonce ledger and its JSON API on `DEVSHARD_STATS_PORT` (9091), on every interface, with 10 s read, 60 s write and 120 s idle timeouts; the ledger's diff observer is also what removes a cached reply on a negative validation vote |
| `DEVSHARD_STATS_SNAPSHOT_SECONDS` | 60 | how often the nonce ledger writes its snapshot to disk, and so the most a crash can roll it back; a value below 1 is ignored with a warning |
| `DEVSHARD_STATS_RETENTION_EPOCHS` | 2 | how many epochs before the current one the nonce ledger keeps retired escrows; `0` keeps every epoch |
| `GATEWAY_PERF_EWMA_HALFLIFE_SECONDS` | 600 | how fast a host's history forgets |
| `GATEWAY_TIMEOUT_SWEEP_BUDGET_PER_TICK` | 8 | execution-timeout votes one tick may retry across every escrow, the most overdue first; `0` turns the sweep off |
| `GATEWAY_TIMEOUT_SWEEP_GRACE_SECONDS` | 120 | how far past its deadline a nonce must be before the sweep claims it from its own race |
| `DEVSHARD_POC_REQUEST_MODE` | relaxed | `relaxed` keeps serving through proof-of-compute; `off` refuses new requests while the chain blocks them; in either mode the funding planner funds through a confirmation PoC and pauses only for an epoch PoC (in `relaxed` mode outside the bridge window) |
| `GATEWAY_HEIGHT_SYNC_ENABLED` | true | whether the escrow's heartbeat cadence runs. Turn it off for a fleet whose hosts do not carry height sync, or every interval logs a heartbeat it could not stamp ([`docs/escrows.md`](escrows.md), "Height sync") |
| `DEVSHARD_HEIGHTSYNC_HEARTBEAT` | false | whether a quiet escrow composes heartbeat turns; on only for true/1/on. A finished request's leftovers settle either way ([`docs/escrows.md`](escrows.md), "Height sync") |
| `DEVSHARD_REQUIRE_HEIGHT_SEED` | true | whether a session chases a host-signed tip from the moment it opens and reports `seed_incomplete` when it cannot. It does not refuse requests — see [`docs/escrows.md`](escrows.md), "Height sync". Off in the e2e stand |
| `DEVSHARD_HEIGHTSYNC_K` / `DEVSHARD_HEIGHTSYNC_SLOTS` | 10 / 1 | the anchor cadence carried on the height-sync envelope |
| `DEVSHARD_QUIET_SETTLE_DELAY` | 5m | how long a session keeps a finished request's leftovers for the next request before composing them on its own nonce; devshardctl reads the same variable, and the test stand sets `5s` |
| `DEVSHARD_GATEWAY_CHAIN_ORACLE` | false | whether the gateway follows mainnet itself, from `NODE_MANAGER_ADDR`, the chain RPC and gRPC. It is not what the gateway stamps from — it only labels how much a carried tip is trusted ([`heights/README.md`](../heights/README.md)) |
| `DEVSHARD_NODE_MANAGER_ADDR` / `NODE_MANAGER_ADDR` | localhost:9400 | node-manager's address, resolved once (`runtimeparams.SettingsFromEnv`) for both its readers: the runtime-params feed and, when it is on, the height follower. Unreachable is not fatal to either — the feed polls the chain instead, less promptly, and the follower fails over to the chain RPC and gRPC |
| `DEVSHARD_PARAMS_SOURCE` | auto | which feed answers for governance: `auto` prefers the long poll with a chain fallback, `chain` polls the chain alone and dials no node manager |
| `DEVSHARD_GATEWAY_HOST_PING_DISABLED` | false | whether the hosts the live escrows use are pinged for reachability and clock drift. Observability only — a host that stops answering a ping keeps its routing weight ([`hostping/README.md`](../hostping/README.md)) |
| `DEVSHARD_GATEWAY_HOST_PING_INTERVAL` / `DEVSHARD_GATEWAY_HOST_PING_TIMEOUT` | 15s / 2s | the probe cadence and its patience; the timeout must be at most half the interval or the ping is refused and switched off |
| `DEVSHARD_GATEWAY_HOST_PING_CONCURRENCY` | 8 | hosts probed at once within one wave |
| `DEVSHARD_ALLOW_PRIVATE_ADDRESSES` | false | whether dials to private addresses are allowed. A host URL comes from chain state, so the guard is on in production and only a stand whose hosts are Docker names turns it off; turning it off is logged |
| `DEVSHARD_OTEL_ENABLED` | false | whether OpenTelemetry traces are exported; off is a no-op tracer ("Tracing" below) |
| `OTEL_ENDPOINT` / `OTEL_HEADERS` | unset | the OTLP gRPC collector and its headers as `key=value,key=value`; a malformed header is skipped with a warning |
| `DEVSHARD_LOG_FORMAT` | json | one JSON object per line, which promtail and the Loki panels read; any other value is the text form |

### The rest of the variables

These are read the same way and rarely need changing. Where a knob has a longer explanation, the last column points at it.

| Variable | Default | What it decides |
| --- | --- | --- |
| `DEVSHARD_GATEWAY_DISABLED` | false | the kill switch ("The kill switch" above) |
| `DEVSHARD_GATEWAY_DISABLED_MESSAGE` | empty | the text of the 503 a disabled gateway answers ("The kill switch" above) |
| `DEVSHARD_ENABLE_CONTENTION_PROFILES` | false | whether lock contention and blocking are sampled, so `/debug/pprof/mutex` and `/debug/pprof/block` hold data; it costs a little on every contended lock, so it stays off outside a diagnosis, and turning it on is logged |
| `DEVSHARD_GATEWAY_DISABLED_NEW_URL` | empty | the URL a disabled gateway redirects to with 308; empty means 503 |
| `DEVSHARD_ADMIN_API_KEY` | empty | the admin key; a key shorter than 16 characters is refused, and an empty one leaves the admin surface unrouted ("Who may call what" above); client keys are not set here, bar the legacy variable ("Legacy inputs" above) |
| `DEVSHARDS_JSON` | empty | the escrows seeded into the store at boot, each naming its `id` (the chain escrow id in canonical decimal; any other fails the boot), `model` and `private_key_env` ("Boot" below) |
| `DEVSHARD_CHAIN_GRPC` / `DEVSHARD_CHAIN_RPC` | `localhost:9090` / empty | the chain's gRPC endpoint, and the CometBFT RPC every chain call falls back to when gRPC is unreachable, queries and transactions alike; the gateway runs with gRPC unreachable as long as `DEVSHARD_CHAIN_RPC` points at a live CometBFT RPC, and a transaction broadcast runs once on the transport the reads selected; an empty RPC endpoint is derived from the gRPC host at the standard port ([`README.md`](../README.md), "Escrow sessions and the chain connection") |
| `DEVSHARD_PUBLIC_API` | `http://localhost:9000` | the public API the phase observer polls; it must be an absolute URL |
| `DEVSHARD_RPC_H2_UPGRADE` | on | whether a session's connection to a host first tries HTTP/2 on the origin of the host's inference URL (h2c on `http`, TLS offering ALPN `gonka-rpc/1` on `https`) and drops to Connect over HTTP/1.1 on the same origin when the host does not speak it; `0`, `false`, `no` or `off` stays on HTTP/1.1 |
| `DEVSHARD_RPC_GRPC` | off | whether that HTTP/2 connection speaks native gRPC instead of Connect; on only for `1`, `true`, `yes` or `on`, and never used over HTTP/1.1 |
| `DEVSHARD_RPC_MAX_CONNS_PER_PEER` | 2 561 | the most HTTP connections the gateway keeps open to one host, of which at most 128 stay idle and the rest close after use; a value that is not a positive integer falls back to the default without a warning |
| `DEVSHARD_RPC_ENDPOINTS` | unset | not honoured: every peer method uses Connect, and a set value is logged once as ignored |
| `DEVSHARD_MAX_CONCURRENT_RUNTIME_BUILDS` | 16 | escrow sessions opened at once while the boot publishes the active escrows ("Boot" below) |
| `DEVSHARD_MAX_CONCURRENT_PROMPT_COUNTS` | half of `GOMAXPROCS`, at least 1 | prompts tokenized at once, after the cache lookup and at the context check; a request that finds every slot taken after the cache lookup is not held but carries the byte estimate instead, while the context check waits for a slot ([`request.md`](request.md), "The prompt token count") |
| `DEVSHARD_STATS_TOKENIZER` | off | whether every request that admission lets through and the cache does not answer is counted with the model's tokenizer after the cache lookup, through the gate above, with each pre-token's merge capped at 512 bytes; off, only a prompt the context check tokenizes carries a tokenizer count and every other request the byte estimate ([`request.md`](request.md), "The prompt token count") |
| `DEVSHARD_TX_FEE_DENOM` / `DEVSHARD_TX_FEE_AMOUNT` | `ngonka` / 1 000 000 | the fee every chain transaction of the gateway carries; a fee in `ngonka` is added to what an escrow create must find in the wallet |
| `DEVSHARD_TX_GAS_LIMIT` | 700 000 | the gas limit of those transactions |
| `DEVSHARD_TX_POLL_INTERVAL_MS` / `DEVSHARD_TX_POLL_TIMEOUT_MS` | 2 000 / 45 000 | how often a broadcast transaction is looked up, and how long before the gateway stops waiting for it |
| `DEVSHARD_TX_CALL_TIMEOUT_MS` | 10 000 | the deadline of each chain call behind escrow creates, settlements and the escrow tick's lookups, so a node that never answers fails the call instead of holding the tick; at most `DEVSHARD_TX_POLL_TIMEOUT_MS` ([`chain/README.md`](../chain/README.md), "Transaction encoding") |
| `GATEWAY_INPUT_TOKENS_PER_10000_WEIGHT` | 500 000 | the input tokens a host may hold in flight for every 10 000 of its weight, and with them the fleet's own input ceiling ([`capacity.md`](capacity.md), "What a host's weight buys") |
| `GATEWAY_OUTPUT_TOKENS_PER_10000_WEIGHT` | 131 072 | the output tokens, counted at each request's reserved `max_tokens`, a host may hold in flight for every 10 000 of its weight, and with them the fleet's own output ceiling |
| `GATEWAY_POC_INPUT_TOKENS_PER_10000_WEIGHT` | 1 000 000 | the fleet's input figure while the chain reports requests blocked for proof-of-compute |
| `GATEWAY_POC_OUTPUT_TOKENS_PER_10000_WEIGHT` | 262 144 | the fleet's output figure while the chain reports requests blocked for proof-of-compute |
| `GATEWAY_MAX_INPUT_TOKENS_IN_FLIGHT` | 0 | the per-model budget of input tokens in flight, scaled by capacity, in tokenizer tokens for a request counted with the model's tokenizer and in byte-estimate tokens otherwise ([`request.md`](request.md), "The prompt token count"); `0` is unlimited |
| `GATEWAY_MATCH_WAIT_MS` | 2 000 | how long a bound nonce waits for a compatible request before it is burned; `0` burns at once, and 5 000 is the most it accepts |
| `GATEWAY_MAX_CONSECUTIVE_BURNS` | 2 | nonces one escrow may burn in a row before the next one is sent over a full congestion window; `0` never forces a send ([`routing.md`](routing.md), "The forced send") |
| `GATEWAY_MAX_BURNS_PER_REQUEST` | 16 | nonces one request may burn across all its attempts; an escrow whose walk to a usable host costs more burns than the request has left is not picked, and past it the next binding burns nothing and sends nothing; the request is answered overloaded when no attempt of it is alive; `0` never caps ([`routing.md`](routing.md), "The burn cap of a request") |
| `GATEWAY_DISPATCH_QUEUE_DEPTH` | 1 024 | waiters one escrow's dispatcher holds; past it an unpinned request walks to the next escrow, and when every escrow of the model is full it is refused busy (503); 1 to 65 536, read when an escrow's dispatcher starts |
| `GATEWAY_FORCE_UPSTREAM_STREAMING` | true | whether a non-streaming request is still streamed from the host and assembled by the gateway ([`request.md`](request.md)) |
| `GATEWAY_LOGPROBS_OPTIMIZATION_OVERRIDE` | unset | forces the hosts' logprobs optimization on or off for every inference; unset leaves each host on its own default (`DEVSHARD_LOGPROBS_OPTIMIZATION_ENABLED`, on). The admin override `logprobs_optimization` takes precedence, and removing it falls back to this value |
| `GATEWAY_REQUESTS_RETENTION_HOURS` / `GATEWAY_REQUESTS_RETENTION_MAX_ROWS` | 168 / 1 000 000 | how long and how many request records are kept; neither may be zero |
| `DEVSHARD_REQUEST_CAPTURE_ENABLED` | false | whether sampled requests are written to capture files, each without its body when it carries an image, a video or audio ([`api/README.md`](../api/README.md), "Request capture") |
| `DEVSHARD_REQUEST_CAPTURE_DIR` | `<storage dir>/captured-requests` | where the capture files go |
| `GATEWAY_CAPTURE_SAMPLE_RATE` | 0.01 | the share of requests captured, from `0` (none) to `1` (every one), taken as a fixed stride rather than at random |
| `GATEWAY_CAPTURE_MAX_BYTES` | 1 GiB | what the capture directory may hold; nothing deletes capture files, so at the cap capture stops until the directory is emptied |
| `GATEWAY_PERF_CONSECUTIVE_FAIL_THRESHOLD` | 5 | failures in a row that eject a host from routing ([`capacity.md`](capacity.md)) |
| `GATEWAY_PERF_FAILURE_RATE_THRESHOLD` / `GATEWAY_PERF_FAILURE_RATE_MIN_VOLUME` | 0.15 / 20 | the failure rate that ejects a host, and the volume it must have seen before the rate counts |
| `GATEWAY_PERF_EJECTION_BASE_SECONDS` / `GATEWAY_PERF_EJECTION_MAX_SECONDS` | 30 / 60 | how long an ejection lasts, the first time and at most; the maximum is at least the base and at least `host_cutoff_max_ms` |
| `GATEWAY_PERF_MAX_EJECTION_FRACTION` / `GATEWAY_PERF_MIN_AVAILABLE_HOSTS` | 0.5 / 4 | the share of a model's hosts that may be ejected at once, and the number that always stays routable |
| `GATEWAY_PERF_HOST_STALENESS_SECONDS` | 3 600 | how long an unseen host is remembered before its history and its participant-labelled metric series are dropped |

`env/env.go` remains the authoritative list and `config.Defaults()` the authoritative set of defaults; a variable added there belongs in one of the two tables above. Three sets sit outside `env/env.go`, because they are the same knobs every devshard binary honours: the runtime-params feed reads the fleet-shared `DEVSHARD_*` / `DEVSHARDD_*` knobs declared in `devshard/runtimeparams/env.go`, a session's connection to its hosts reads the four `DEVSHARD_RPC_*` knobs above, declared in `devshard/transport`, and tracing reads `DEVSHARD_OTEL_ENABLED` in `devshard/observability` and `OTEL_ENDPOINT` / `OTEL_HEADERS` in `common/observability`.

## Boot

`app/lifecycle.go`, `bootOrder` and `startAll`. The order is a declared list rather than a sequence of calls, so a test can read it back (`app/boot_order_test.go`), the way the shutdown order is. It is load-bearing:

1. the chain observer starts — nothing downstream can score a host before a snapshot exists;
2. the warmup prober starts;
3. the host pings start — observability alone, and they read the live set per wave, so starting before anything is published costs nothing ([`hostping/README.md`](../hostping/README.md));
4. `seedDevshards` applies `escrows_json` to the store — a seeded escrow that names no key variable is **refused**, not silently accepted. It leaves a row it already holds alone, but settlement deletes the row of an escrow it settled, so on every later boot the seed writes that escrow back as active;
5. `publishEscrows` opens a session per active escrow and publishes it for routing, bounded by `MaxConcurrentRuntimeBuilds` (16) so a large set does not open 200 sessions at once. An escrow the chain no longer has is marked inactive; one the chain reports settled is refused before its session opens (`bridge.ErrEscrowSettled`) and its row is deleted, as settlement deletes it, so a seed written back by step 4 is never published or routed; one whose key is missing, or whose session would not open for any other reason, stays active and unpublished, is logged as `devshard could not be opened, retrying`, and is retried every lifecycle tick (15 s) until it opens, so one escrow never keeps the others from serving. A group member the chain no longer lists does not stop a session opening: its slot fails every call as a down host's would (`user.ErrHostAbsentFromChain`) until the session is reopened, which step 11 does once the chain lists the participant again;
6. the nonce ledger starts, so nothing above it files a fact into a sink that is not yet reading;
7. the refusal votes a previous process left owed in the store are owed again, each holding its escrow until it posts, so the lifecycle below does not settle an escrow ahead of the vote; a vote whose escrow did not open in step 5 is dropped ([race.md](./race.md), "Owed refusal votes across a restart");
8. the videos a previous process left unfinished are followed again ([`videos/README.md`](../videos/README.md), "Restart");
9. the escrow lifecycle manager starts its 15 s tick;
10. the on-demand validations start their 30 s step, after the escrows they read are published;
11. the store's write notifications start republishing escrows on change, and on a timer while step 5 left an escrow unopened; the same loop probes the chain for participants absent when an escrow's session opened, and reopens that escrow once one is listed again, all of a model's such escrows in the same probe while another escrow of the model with no dead slot serves it ([routing.md](./routing.md), "A slot the chain did not list at open");
12. the HTTP listener opens — **last**, so the first request meets a gateway that is fully assembled.

`startAll` stops at the first step that fails and names it, and `serve` shuts down cleanly rather than serving half-built. Steps 4, 5, 7 and 8 are the only ones that can fail: the rest start a goroutine or a listener and return. Steps 7 and 8 fail only when the store cannot be read. Step 5 fails only when the store cannot be read or a row cannot be retired or marked inactive, not when an escrow's session will not open. A SIGINT or SIGTERM while the gateway is still composing or booting is an ordinary stop: the step it cut short is logged as `gateway stopped before its boot was over`, what was opened is closed, after a boot step by the shutdown below, and the process exits 0 (`bootFailure`). A step that fails for a reason of its own exits 1, before the signal or after it.

## Shutdown

`app/lifecycle.go`, `serve` and `shutdownOrder`. Before the first step, `serve` cancels the background context the chain observer, warmup prober, host pings, nonce ledger, escrow lifecycle, on-demand validation and devshard-write republish were started under (`stopThenShutDown`), after a boot that failed as after a signal. Then sixteen steps, in this order, bounded by the grace period, with up to one more second from the journal step's floor:

| # | Step | Why here |
| --- | --- | --- |
| 1 | http server | stop taking new work first; open requests get the grace period less the reserve the steps below keep (`laterStepsReserve`, 5 s) and less the cancelled wait to finish uncancelled (`httpGracefulShare`, 4 s of the 10 s), so a short answer or an operator call still running completes; only if the server is not idle by then is every request still open cancelled, and the step waits at most 1 s more for those handlers (`httpCancelledWait`), so a stream that would never end holds the step for 5 s at most and the steps below keep their reserve; a race whose client is cancelled this way drains in step 2 like any client departure |
| 2 | races | in-flight requests finish, and the losers post the votes they owe if those fall due inside the grace period (10 s); a refused nonce's vote falls due about 65 s after its refusal, so one refused in the last minute before a restart is left in the store and posted by the next boot (step 7 of "Boot"), unless its prompt was over 1 MiB or the store's queue was full, in which case finalize pays it in full |
| 3 | videos | the nonces committed last get up to 2 s to go out, then the waits for hosts end and nothing is voted; the hosts go on generating and the next boot follows them (step 8 of "Boot") |
| 4 | dispatchers | nothing new reaches a host |
| 5 | on-demand validation | the step in progress ends before the sessions and the store it uses go; open validations go on after the next start |
| 6 | escrow lifecycle | no rotation starts mid-drain |
| 7 | chain observer | nothing above still needs a snapshot |
| 8 | nonce sweep | the nonce ledger's sweep stops and the step waits for the sweep in progress, so no sweep reads a closing session or retires an escrow once the live set is emptied |
| 9 | escrow sessions | **destroys state** the steps above may still use; the nonce ledger takes its last reading of each escrow just before its session closes |
| 10 | journal | every producer with a shutdown step above has stopped; it drains its queue into the ledger below, waiting for whatever budget remains, or for one second when the steps above leave less, and counts anything later as a late event, such as a line from the warmup, which is only cancelled, or from the republish after a devshard write |
| 11 | nonce accounting | after every emitter, so the final snapshot holds the counters the run ended with |
| 12 | runtime params | after the sessions whose schedule it answers for. It cancels the feed and closes the node-manager connection without waiting for an in-flight poll; nothing above it still reads a schedule by then |
| 13 | height follower | after the sessions that carried its readings; it holds a block subscription and a dialled client |
| 14 | store | every step above may still write to it |
| 15 | public API connections | every step above can still reach it; closing earlier just forces a re-dial |
| 16 | chain connection | every step above can still reach the chain; it is the gRPC connection the gateway dialed for chain reads and transactions, plus the idle HTTP connections of the RPC query fallback |

`stopAll` runs every step **even after one fails**, except a step marked `needsQuiesced` (step 9): if anything above it failed, work may still be running, so closing the sessions would pull storage out from under it. That step is skipped and the skip is reported. A stream cancelled in step 1 hands its race off to keep running and step 2 waits for it, so a host still generating when the grace period left to step 2 runs out makes that drain overrun and step 9 is skipped (`TestShutdownSkipsEscrowSessionsWhenADrainOverran`).

Each drain is bounded by the grace period but **not cancelled** by it — a step that runs out of time is reported as "abandoned with work still running" rather than killed mid-vote.

The `journal` step (10) is bounded the same way, but with a floor: it waits for its queue for whatever budget remains, or for one second whenever the steps above it leave less than one second of the grace period, so its queue can still reach the ledger, and a close that outlasts that wait is reported as "abandoned with events still queued".

**Docker's stop timeout.** Docker sends SIGKILL ten seconds after SIGTERM unless the service sets `stop_grace_period`, and ten seconds is the grace period itself, so a gateway with a stream still open would be killed before the journal drains, the final accounting snapshot is written and the store closes. Both compose files that run the gateway (`deploy/docker-compose.devshard-gateway.yml` and the join stack's `deploy/join/docker-compose.devshard-gateway.yml`) set `stop_grace_period: 30s`, which covers the grace period, the journal's one-second floor and the steps after it. A deployment that raises the grace period raises this with it.

## Session storage

Each escrow keeps its session in `<storage dir>/escrow-<id>/epoch_<N>.db`, where N is the epoch the chain created the escrow in. On a production gateway a completed epoch leaves 5–7 GB of these behind, so the gateway removes them once the hosts have (`app/session_retention.go`). Hosts keep the current epoch and the two before it (`storage.DefaultEpochRetain`), and the chain settles an escrow only in its own epoch or the next (`MsgSettleDevshardEscrow` refuses any later one), so a session past that horizon can neither serve nor settle. `hostHorizonPreviousEpochs` is that horizon less the current epoch (`storage.DefaultEpochRetain - 1`): a session younger than it can still settle.

On the first chain snapshot and whenever the effective epoch moves forward, one background pass removes every `escrow-<id>` directory whose `epoch_<N>.db` is more than `DEVSHARD_SESSION_RETENTION_EPOCHS` epochs before the effective one. The effective epoch trails the latest by one during PoC, so a pass never runs ahead of the hosts. The pass leaves alone a directory with no `epoch_<N>.db` (a session still opening), an escrow the registry still holds, and one whose row is active or carries a settle transaction still being reconciled. A parked escrow is removed like any other: by then the chain refuses its settlement, and with settlement disabled nothing would ever clear the row. A directory the pass cannot read or remove is logged (`session storage left in place`) and skipped, so it does not hold back the rest; it is tried again next epoch. A pass that cannot list the rows or the storage dir, or that runs past a minute, is logged and runs again on the next snapshot, picking up where it stopped. The pass stops with the gateway. A value below the hosts' horizon is raised to it with a warning; `0` turns the pass off.

## Logs

The gateway writes a line for every event that **moves money, changes what it will serve, or is an operator's own doing** — and for very little else. Failures on the money path are not logged separately: each is returned as an error naming its own step (`resolving signer for escrow X`, `building settlement for escrow X`) and the escrow tick logs the joined result once as `escrow tick failed`. A busy or in-flight settle is deferred to a later tick, not a failure, and is not part of it. A success has no such carrier, which is why the successful transitions are the ones written down.

Lines are JSON objects by default. Promtail lifts `level` into a Loki label (`deploy/join/observability/promtail-config.yaml`), and the Loki panels parse the rest with `| json`, so a gateway switched to `DEVSHARD_LOG_FORMAT=text` empties those panels.

Every lifecycle line is written by the journal (`journal/`) in the order its steps happened. A file named beside a line below is the step's producer, unless it names a `journal/render_*.go` renderer or says "written by". A test fails on a lifecycle line written around the journal and on a key the log vocabulary does not declare (`journal/guard_test.go`, `journal/keys_test.go`).

### The trace

Always on, with no level knob — a trace that ships off by default is not there for the incident that already happened, and switching it on afterwards cannot recover what was not written. Roughly five lines per request.

| Line | Carries |
| --- | --- |
| `nonce committed` (emitted by `engine/pick.go`, written by `journal/render_race.go`) | request, escrow, nonce, participant, slot, role, why this attempt started, and the two sizes its reserve is made of: `input_bytes` (the body length the host checks as `input_length`) and `max_tokens`; the chain reserves `(input_bytes + max_tokens) × token_price + fee_per_nonce` for the nonce |
| `attempt finished` (emitted by `engine/report.go`, written by `journal/render_race.go`) | the same identity, the terminal verdict, the host's `usage_tokens` and `usage_prompt_tokens` as its stream reported them (what the chain charges is `(prompt + completion) × token_price`, never more than the reserve), whether the nonce was finished, whether the host diverged on state, and each deadline its host was narrowed for (`missed_receipt_deadline`, `missed_first_token_deadline`) |
| `served winner finish landed` (emitted by `engine/winner_sample.go`, written by `journal/render_race.go`) | request, escrow, nonce and participant of a winner whose nonce was still open when its stream ended, once its Finish is seen, with `finish_lag_ms` from the attempt's end ([race.md](./race.md), "A served winner's sample waits for its finish") |
| `nonce stranded` (emitted by `engine/race.go`, written by `journal/render_race.go`) | **Warn** — a committed nonce nobody will answer for; the shape every recurring settlement defect takes |

The journal's consumer writes these lines, so under load, or while the nonce ledger copies itself for a snapshot, it can drop `nonce committed`, `attempt finished` and `served winner finish landed` — counted in `devshard_gateway_journal_progress_dropped_total` and announced by `journal skipped progress lines` — while `nonce stranded` is refused only past the money ceiling.

A line the journal writes is stamped when the journal's consumer writes it, not when the event happened, so it can trail — for example, while the consumer waits for the nonce ledger's lock as `Book.Snapshot` copies the ledger. Journal lines keep their order among themselves. Lines written directly — the shared `devshard/user` session lines and the gateway's process, admin and store lines — are stamped when they happen, so the two can interleave out of order. `duration_ms` and the other `*_ms` fields are measured at the event, and are the timings to trust.

Follow one request by grepping its request id; follow one nonce through commit, dispatch and verdict by grepping the nonce.

`attempt finished` carries the coordinator's reading of the attempt at the moment it completed: `racedTerminal` (`engine/report.go`) makes a backstopped attempt read `hard_timeout`, a stalled one `stalled`, an answer its host closed with neither `[DONE]` nor a finished nonce — a loser's as well as the crowned one's — `sse_truncated`, and the winner `won`. Only a later `abandonedByHosts` reclassification, made once the whole race has finished, reaches the ledger without reaching this line.

### When a host stops taking work

Three mechanisms withhold work from a host, each on its own trigger, and each is a gauge in Prometheus. A gauge is sampled every 15 or 30 seconds while the first rung of two of them lasts 30 seconds and 5 seconds, so the shortest withholdings pass entirely between two scrapes. Each producer therefore also narrates each edge through the journal, which writes one line for it, and nothing in between: the volume follows the number of hosts and their own windows, never the request rate.

| Line | Trigger | Carries |
| --- | --- | --- |
| `host withheld from routing` (`perf/tracker.go`) | five failures in a row, or a failure rate from 15% over a volume from 20 | **Warn** — which trigger fired, the rung, the run length, the rate and its volume that tripped it, and how long the withholding lasts |
| `host back in routing` (`perf/tracker.go`) | first sample after the withholding lapsed, or the epoch boundary cleared it | the rung it decayed to |
| `host cut off after transport faults` (`limits/reaction.go`) | three cut-off faults in a row — a transport fault, an empty answer to a text request that left its nonce open, or a `429`/`503` from a host that carried nothing else of ours for this model when it refused — or one failed half-open probe | **Warn** — which of the two, the backoff depth, and how long the cut-off lasts. The line's name and its `consecutive_transport_faults` reason are what dashboards and log queries match on, so both keep the wording they have whatever the run was made of |
| `host back after its cut-off` (`limits/reaction.go`) | the probe answered, or the epoch boundary closed the cut-off | the backoff depth it decayed to |
| `host stats reset at epoch` (`app/epoch_reset.go`) | the effective epoch rose | the epoch, the pairs the windows held, how many hosts were withheld and how many cut off |
| `host denied the crown` (`engine/crown_strikes.go`) | three content-free answers in a row | **Warn** — the strike count. The host keeps drawing nonces and starts a second attempt beside itself, so this is a spend, not only a quality signal |
| `host crowned again` (`engine/crown_strikes.go`) | one answer with content | — |

One more line belongs to the same family, on the money side rather than the routing one: `execution timeouts swept` (`escrow/manager.go`), written by the escrow tick only when the sweep found nonces to re-vote, carrying how many were due, applied and failed. Silence means nothing was owed.

### The request record

`request finished` (`journal/render_request.go`), one line per completed race: Info when it went out clean, Warn when it did not. It answers what a finished request can no longer be asked:

| Field | What it settles |
| --- | --- |
| `api_key_id` | the client API key the request was made with: the first eight hex characters of the key's SHA-256 (`printf %s "$KEY" \| sha256sum \| cut -c1-8`), `admin` for the admin key, `none` when no configured client key matched (no key or an unknown one). The `request refused`, limiter and unread-body lines carry it too, so one key's share of the traffic and of the refusals can be read from the log |
| `escrow` | the escrow the race ran on; absent when no escrow was picked |
| `input_tokens` / `input_tokens_source` | the gateway's own prompt count and where it came from (`tokenizer_exact`, `tokenizer_sampled`, `bytes_estimate` or `media_estimate`), so a log answers whether the tokenizer counted a request |
| `messages` / `nodes` / `max_members` / `tools` | what the request body held, counted by the filters' single structural pass and never by a second look at the body: `messages` and `tools` are the lengths of those arrays as the client sent them, `nodes` is the number `MaxStructuralNodes` bounds, and `max_members` is the member count of the fullest object or array, the number `MaxContainerMembers` bounds. The `request refused` and limiter lines carry them too, with what was counted before the refusal and zero for what was not reached. Read a cap off them at about four times the p99.9 observed over real traffic |
| `normalize_us` | how long the request's normalization ran, in microseconds; zero when the request was refused before it. The `request refused` and limiter lines carry it too, so a body that is cheap to send and costly to normalize shows up next to its `api_key_id` |
| `host` / `hosts` | `host` is the crowned attempt's host; with nobody crowned, `hosts` lists every host tried, comma-separated; a race that ran no attempt carries neither |
| `bytes` | how much actually reached the client, counted at the socket — the strip rewrites events on the way out |
| `terminated` | whether the SSE terminator went with them; without it a client waits out its own timeout on a reply it already has |
| `outcome` | `served`, `failed_mid_stream`, or `failed_before_first_byte` — the last distinguishes a reply the client can retry from one it cannot; `served` with an `error` field is a host error the gateway answered in its own words |
| `deliver_error` | the failure that reached the client instead of the last bytes: the case no status code can express, because a stream commits 200 on its first byte; a write-deadline (`i/o timeout`) error here means the client stopped reading for `clientWriteTimeout`, or read the reply slower than `GATEWAY_MIN_CLIENT_READ_BYTES_PER_SECOND` allows (`api/README.md`, "Streaming the reply") |
| `nonce_finished` | whether the crowned attempt's nonce closed on the chain. A served request with `false` here answered the client and left the escrow owing a vote for that nonce. Absent when nobody was crowned |

The record carries no request or response body — capture files exist for that, sampled and bounded. Its `error` field is truncated at 256 bytes, and that is not tidiness: a host error with no message renders its raw upstream payload as the error text, so an untruncated field would write a whole SSE event, generated tokens included, once per failed request. The cap is `maxLoggedErrorBytes`, and the renderer reserves `loggedFieldSlots` keyvals up front, every one a finished request can carry, so the line is never copied to grow (`journal/render_request.go`).

`gateway limiter turned a request away` carries the `reason` and the `input_tokens` and `output_tokens` of the request it turned away, so a refusal for `output_tokens` shows the `max_tokens` that caused it. It sits on the journal's progress lane rather than this line's money lane, so it can be skipped when the progress backlog is full — the exact condition a refusal storm creates. A skipped line is counted in `devshard_gateway_journal_progress_dropped_total`; every refusal, logged or not, is still counted in `devshard_gateway_limit_rejections_total`.

`request refused` is the line for every other refusal `Server.chat` writes before a request races, and for a video order answered with an error (a request addressed to an unknown devshard id, or with a method the route does not take, writes none; in rare cases the order's nonce is already committed: the store failed, the escrow closed or the gateway was stopping): no credentials that reach a model, a body past a budget or the per-caller share, a request a filter rejects, an unsupported or unavailable model, a prompt past the context or a chain that admits no new work. It carries the `request`, the caller's `api_key_id` (the same eight-hex fingerprint of the API key as in the `request finished` record, `admin` for the admin key and `none` for a caller whose key matched nothing), the `model` once the body was normalised, the `status` the gateway answered, the `messages`, `nodes`, `max_members` and `tools` counted before the refusal (zero for what was not reached), the `normalize_us` the normalization took and a `reason`: `access_denied`, `body_share_full`, `body_budget_full`, `media_share_full`, `media_budget_full`, `normalizations_full`, `body_too_large` (a body past the ingest cap or past what a host can be sent), `filter_rejected`, `context_length`, `unsupported_model`, `model_unavailable`, `chain_blocked`, `chain_stale` (the chain snapshot is too old to serve under), `video_hosts_full` (every host already generates as many videos as it may) or `other`. It never carries the key, the body or the prompt. A request the limiter turns away writes `gateway limiter turned a request away` instead, which carries the same fields with the limiter's reason (always, whether or not the rejection counter is wired). Both lines sit on the progress lane like the one above, so a refusal storm can skip them; a skipped line is counted and the refusal itself is still answered.

`request body not received: connection closed` is the line for a request whose body did not arrive whole: the read deadline fired, the client left or its stream broke. The gateway answers that request 400, closes the connection, and writes the line once with the request, the caller's `api_key_id`, the `status` and the `error` that stopped the read, which carries the client's socket address, cut at `maxLoggedErrorBytes`. It sits on the progress lane like the limiter line above, so a backlog may drop it.

### Lines that mean something happened

| Line | Why it matters |
| --- | --- |
| `escrow created` / `escrow settled` | the moments funds were committed and left; the settle line is the audit record |
| `settled escrow record dropped` | that row named the only key able to settle the escrow — removal is irreversible |
| `session storage removed past the host horizon` / `session storage left in place` / `session retention pass failed` / `session retention raised to the host horizon` | `removed` escrow session directories left the disk for good; one directory could not be read or removed and is tried again next epoch; a pass that failed runs again on the next snapshot; a configured `DEVSHARD_SESSION_RETENTION_EPOCHS` below the hosts' horizon was raised to it ("Session storage" above) |
| `shadow probe served` / `shadow probe failed` | how a probe sent to a shadow participant ended: its outcome, duration, output tokens, the first-token time when a byte streamed, and the error when it failed |
| `escrow recovered from commitment` | a create landed while the gateway was down, so `escrow created` never ran; the escrow exists in no other line |
| `commitment cleared` | a creation intent was abandoned, with the reason — one of which (`transaction created no escrow`) means the transaction *did* commit |
| `escrow gone from chain, taken out of service` | `escrow retired` also fires for settlement parking, so this is the only line carrying the cause; it also fires for a row already out of service whose escrow the chain pruned past its settle deadline, which leaves the unsettled count with it |
| `escrow chain epoch and amount unresolved` | the row's `chain_epoch` and `amount` could not be read, with the reason; written once per row until it resolves, so the row's `chain_epoch: 0` in the admin JSON is the only sign it is still unresolved. A row out of service past its settle deadline whose escrow the chain pruned is marked gone from chain, and leaves this line for good |
| `escrow marked for replacement` | **Warn** — an escrow reached its nonce cap and is marked for the next escrow tick, with the `reason`; written once per escrow. A balance mark writes no line, since nothing replaces it: the funding planner's lines below say what happens to the money |
| `regular escrows promoted to temp` | the bridge funded fewer temps than `temp_count` — no room under `max_unsettled`, a model the network does not serve, or a failed create — so the regulars keep serving as temps instead of being retired; `rotation_status.create_error` names the cause (`bridge funded fewer temps than temp_count` for a partial fill) |
| `escrow parked at its settlement deadline` / `escrow deadline passes unsettled` / `settle margin shorter than two settle windows` / `escrow deadlines read past a stale chain height` | an escrow came within `rotation.settle_margin_blocks` of `settle_by`, the switch block by which its chain epoch must settle, and was parked; a row inside its margin that nothing is allowed to settle, or whose deadline has passed (Error, with `reason`: `settlement_disabled`, `operator_deactivated`, `key_missing`, `deadline_passed`; once per row while it lasts; `settle_by` is left out once the switch block is no longer known, as on `deadline_passed`), a margin shorter than two settle windows at the measured block time, and a chain snapshot older than `chain_snapshot_max_age_seconds` whose deadlines are read at `projected_height` (`height` plus `stale_for_ms` over the measured block time, or one block a second), once per episode |
| `escrow funding planned` / `funding guarantee broken` / `model amount cannot fund a full escrow` / `escrow budget reached` | the funding planner's decision for a model and the start of each episode. Progress lane, so a backlog may drop them |
| `nonce burned for nobody` (`journal/render_money.go`) | a committed nonce that will serve nobody, with the escrow and the reason, and under `burned_during_request` the request it was charged to, when there is one |
| `a host stopped mid-answer: reply served, not cached` (`journal/render_request.go`) | a reply served as an answer never reached a terminal `finish_reason`, so nothing replays it. An answer whose host closed the stream with neither `[DONE]` nor a finished nonce never gets here: it is a failed request, a 502 with an error body when buffered and an error event with no `[DONE]` when streamed (`engine/failure.go`, `ErrAnswerTruncated`). This line names the rest, a reply the host terminated or finished without a terminal reason, and only one the cache would otherwise have stored: with `chat_cache_max_bytes` at 0, for a body past the per-entry bound, when the client had already left, or when the request carried `Cache-Control: no-store`, it still passes unnamed |
| `escrow stopped burning nonces at its budget` | the escrow now queues callers rather than spending on requests it cannot serve |
| `escrow warmed` / `escrow warmup voted on its unfinished nonce` | a new escrow's group was taught the escrow, and the probe's own nonce was settled; the vote line is **Warn** when the vote failed, and `catch_up_error` appears only when the catch-up failed |
| `escrow warmup sent no probe` | the model has `video_generation` on, so its new escrow was opened in the ledger and no chat was sent to it; the line carries no nonce, because none was spent, and `catch_up_error` only when the catch-up failed. Switch `video_generation` on before the model's first escrow is created: it is off by default, and an escrow warmed before that is probed with a chat ([escrows.md](./escrows.md), "Height sync") |
| `read trimmed diffs from store` (`user/session.go`) | a host behind the diffs the session holds in memory could not be taught its gap, because the escrow's store read failed; nothing was sent, and the next request to that host retries |
| `heartbeat send failed` (`user/heartbeat.go`) | a heartbeat did not reach the host; `backoff` is how long the host is skipped for, doubling per failure up to eight intervals and cleared by any answer ([escrows.md](./escrows.md), "Height sync") |
| `host blocked for state divergence` (`journal/render_race.go`) | the block does not lift while the process runs and no metric exposes it — "why is this host never picked" is answerable only here |
| `chain snapshot stale` / `chain snapshot recovered` | written on the **edge** only; a failed refresh keeps routing on the previous participants until the last poll that read the epoch and the participants passes `chain_snapshot_max_age_seconds`, after which requests are refused 503. The nonce-ceiling and preserved-set reads fall back within the poll and do not hold that clock back |
| `chain epoch` / `chain blocked requests` / `chain unblocked requests` | written on the **edge** only: `phaseNarrator` (`app/observers.go`) decides the change and the journal writes it; a snapshot that carries no epoch — a first poll that failed — announces none |
| `models are open` (`app/compose.go`) | written at boot and after every config change while the network `access` or any model's `access` is `open`; `open_models` names the models any caller reaches without a key, and `*` when the network `access` is open, each spending the escrows that serve it |
| `admin request failed` / `admin request refused` (`api/errors.go`) | the operator mutation lines are written on the successful path only, so a failed operator action would otherwise be invisible |

`escrow` is always the escrow id as text. The chain carries the id behind `escrow created`, `escrow recovered from commitment` and `settle tx broadcast` as a number, and `escrow/` and `chain/` convert it to text before the journal writes it, because a JSON collector reads a number as a different type from every other line's `escrow`.

Admin lines carry the action and its subject, **never a request body and never a key value**. An unkeyed call on an operator route is refused 401 and written down: that is the shape an intrusion attempt takes.

## Metrics

`/metrics`, Prometheus: 99 gateway families beside the Go runtime and process collectors. One of them is the nonce ledger's, the facts it dropped for an escrow it does not hold; everything else it knows is served by its own JSON API (see [accounting.md](./accounting.md)). Grouped by the question they answer:

| Question | Series |
| --- | --- |
| is the gateway serving | `devshard_gateway_requests_total`, `devshard_http_request_duration_seconds`, `devshard_gateway_attempts_terminal_total{visibility="user_visible_winner"}` |
| is it hiding failures | `devshard_gateway_requests_total{outcome="failure"}`, `devshard_gateway_user_requests_with_hidden_failure_total`, `devshard_gateway_attempt_failures_total{visibility="no_winner"}` |
| is it admitting or refusing | `devshard_gateway_limit_rejections_total`, `devshard_gateway_prompt_count_gate_full_total` for a request `DEVSHARD_STATS_TOKENIZER` left on the byte estimate because every prompt count slot was taken, `devshard_gateway_limiter_queue_depth` with `devshard_gateway_limiter_queued_input_tokens_by_model` and `devshard_gateway_limiter_queued_output_tokens_by_model`, and `devshard_gateway_inflight_requests_by_model` against `devshard_gateway_enforced_max_concurrent_requests_by_model`, the model's `max_concurrent_requests` backstop after its own override, scaled by capacity only while no baseline weight is known (`devshard_gateway_effective_max_concurrent_requests` is the configured cap before either) |
| how are the hosts | `devshard_gateway_participant_*` (receipt, first content, inter-chunk, transport errors, missed deadlines), `devshard_gateway_host_ejected`, `devshard_gateway_participant_breaker_state`; a host's congestion windows are read from `GET /v1/admin/hosts`, not from `/metrics` |
| are the shadow hosts fit to be trusted | `devshard_gateway_shadow_probes_total`, `devshard_gateway_shadow_probe_first_token_seconds`, `devshard_gateway_shadow_probe_duration_seconds`, `devshard_gateway_shadow_probe_output_tokens_total`, and the `shadow probe served` / `shadow probe failed` lines ("The participants setting") |
| is money leaking | `devshard_gateway_ghost_nonces_burned_total`, `devshard_gateway_nonce_holds_total`, `devshard_gateway_timeout_actions_total`, `devshard_gateway_burn_budget_exhausted_total`, and `devshard_gateway_error_miss_verify_rejects_total` for an error the verifiers would not let the gateway claim back ([race.md](./race.md), "Error misses") |
| are the hosts reachable and on time | `devshard_gateway_host_ping_up`, `devshard_gateway_host_ping_rtt_seconds`, `devshard_gateway_host_ping_warm_rtt_seconds`, `devshard_gateway_host_clock_divergence_seconds`, with `devshard_gateway_host_ping_targets`, `devshard_gateway_host_ping_ticks_total` and `devshard_gateway_host_ping_last_probe_timestamp_seconds` saying the probe itself runs ([`hostping/README.md`](../hostping/README.md)) |
| is the shard behind on the votes it owes | `devshard_gateway_owed_timeout_votes`, against `engine_max_concurrent_timeout_votes` ([race.md](./race.md), "The timeout-vote queue"); `devshard_gateway_owed_vote_writes_lost_total` by `cause` (`shed`, `write_failed`), the saves and deletes of owed votes the store lost ([`store/README.md`](../store/README.md), "Owed refusal votes") |
| is the chain view healthy | `devshard_gateway_chain_snapshot_healthy`, `devshard_gateway_chain_snapshot_age_seconds`, `devshard_gateway_chain_epoch_phase`, `devshard_gateway_chain_requests_blocked` |
| is the escrow funding planner deciding sensibly | `devshard_gateway_escrow_money{model,class}`, `devshard_gateway_escrow_count{model,state}`, `devshard_gateway_planner_decisions_total{model,action,reason}` `devshard_gateway_funding_guarantee{model}` (below zero the guarantee is short), `devshard_gateway_planner_ignored_marks_total{model,reason}` (depletion marks the planner dropped; a rising `balance_floor` count is routing reporting what the planner already plans for) and `devshard_gateway_escrow_deadline_unsettled_total{model,reason}` (escrows narrated unsettled at or past their settle margin: `settlement_disabled`, `operator_deactivated`, `key_missing`, `deadline_passed`; any `deadline_passed` is money lost); the journal lines `escrow funding planned`, `escrow starved`, `funding guarantee broken` say why. |
| is memory bounded | `devshard_gateway_buffered_response_bytes`, `devshard_gateway_cache_bytes`, `devshard_gateway_stream_logs`, `devshard_gateway_capture_bytes_held` |
| are the request records keeping up | `devshard_gateway_accounting_rows_written_total`, `devshard_gateway_accounting_rows_lost_total`, `devshard_gateway_accounting_retention_sweeps_failed_total` |
| is the journal keeping up | `devshard_gateway_journal_money_refused_total`, `devshard_gateway_journal_progress_dropped_total`, `devshard_gateway_journal_late_events_total` |
| is the nonce ledger losing facts | `devshard_gateway_nonce_ledger_unknown_escrow_facts_total`: facts about an escrow the ledger does not hold — one its sweep has not opened yet, which a published escrow's wake keeps to the first sweep's latency, or one its retention pruned |
| where does a request wait inside the gateway | `devshard_gateway_escrow_queue_wait_seconds`, `devshard_gateway_session_step_seconds{step}` (below) |

A race the client left counts as `devshard_gateway_requests_total{reason="client_cancelled"}` unless the escrow itself failed first, which outranks a departure as `reason="escrow_missing"` or `reason="balance_exhausted"`; the faults of its hosts stay on `devshard_gateway_attempt_failures_total{reason}` instead. A race whose reply the gateway itself refused to carry (the reply buffer full, the reply or one event past its size bound) counts as `reason="reply_refused"` instead of `client_cancelled`, and the request line's `error` begins `the gateway refused to carry the reply`.

A served winner whose nonce is still open when its race ends is counted on `devshard_gateway_attempts_terminal_total` and `devshard_gateway_attempt_failures_total` only when its perf sample is decided ([race.md](./race.md), "A served winner's sample waits for its finish"): as a winner's success when its Finish lands first, and as `failed_not_finished` with reason `not_finished` when its nonce is still open at its vote. Its request is counted on `devshard_gateway_requests_total` at race end; the request's hidden failure is counted at race end when another attempt failed, and otherwise at that decision, once either way.

`devshard_gateway_chain_snapshot_healthy` is the one to alert on first: with a stale snapshot every score, weight and preserved-set decision below it is being made on old data.

### Where the gateway spends a request's time

An escrow hands out nonces one at a time, so its throughput is the inverse of the time one nonce holds its session. Two histograms take that time apart without a profiler, in production and in a load run alike.

`devshard_gateway_escrow_queue_wait_seconds` is how long a request waited in an escrow's dispatch queue before it was handed a nonce (`scheduler/dispatcher.go`, `recordAssigned`). A queue that keeps filling shows here first, before it refuses with `escrow dispatch queue full`.

`devshard_gateway_session_step_seconds{step}` times the session itself (`user/step_timer.go`):

| step | what it times |
| --- | --- |
| `lock_wait_prepare`, `lock_held_prepare` | waiting for and holding the session lock while a nonce is composed |
| `lock_wait_process`, `lock_held_process` | the same while a host's response is applied |
| `store_append_diff` | persisting the nonce's diff, retries included, under the session lock |
| `store_add_signature` | persisting one host signature, off the session lock |
| `host_catch_up` | a send waiting for its host to be caught up |

`lock_held_prepare` bounds the escrow's rate: a mean of 80 ms is at most about twelve nonces a second. When it is high, `store_append_diff` says whether the store is the cause. `step` takes only these values, so the family stays at seven series.

### Cardinality rules

Route labels are **templated** (`/devshard/{id}/…`), never per-escrow, so cardinality does not grow with the escrow set. `/v1/admin/devshards/import` reports under the `/v1/admin/devshards/{id}` label so it lands in the same panel. A recorder keeps every label value it writes non-empty (`metrics/labels.go`, `metricLabel`): an empty label silently merges unrelated series, and a status with no recoverable code reports as `0` (`metrics/vocabulary.go`, `statusNoCode`) rather than as blank. A collector, by contrast, passes its source's values through unchanged, empty ones included.

### Other families

The families no question above needs, with the help text each one exports.

| family | what it reports |
| --- | --- |
| `devshard_gateway_cache_entries` | Replies the response cache currently holds. |
| `devshard_gateway_cache_misses_total` | Requests the response cache could not serve. Against hits this is the only measure of whether the cache earns its memory. |
| `devshard_gateway_capacity_weights_unobserved_by_model` | 1 while escrow scoring for a model runs on the membership-share fallback because the chain has reported no weights. |
| `devshard_gateway_captured_requests_failed_total` | Captures the sink could not write: the directory is unwritable, out of space, or gone. Distinct from refused, which is the byte cap doing its job. |
| `devshard_gateway_captured_requests_refused_total` | Captures refused because the directory is at its byte cap. Nothing evicts capture files, so a rising count means capture is off until an operator empties the directory. |
| `devshard_gateway_captured_requests_total` | Requests written to the capture directory. |
| `devshard_gateway_chain_block_height` | Latest chain block height the observer published. |
| `devshard_gateway_chain_block_reason` | Current request-block reason (1 for the active one). |
| `devshard_gateway_chain_epoch_index` | Latest epoch index the observer published. |
| `devshard_gateway_chain_epoch_switch_block_height` | Block height at which the current epoch switches. |
| `devshard_gateway_chain_max_nonce` | Escrow max-nonce parameter; 0 means not yet fetched. |
| `devshard_gateway_effective_max_input_tokens_in_flight` | Configured input-token cap, before per-model overrides and capacity scaling. |
| `devshard_gateway_enforced_max_input_tokens_by_model` | Input-token cap a model's requests are judged against: the tighter of the configured cap and the weight-derived one. |
| `devshard_gateway_enforced_max_output_tokens_by_model` | Output-token cap a model's requests are judged against, derived from the model's weight. |
| `devshard_gateway_escrow_drain_close_failures_total` | Drained escrows whose snapshot flush or session close failed. |
| `devshard_gateway_escrow_weight` | Per-escrow effective host weight used by the capacity-aware picker. |
| `devshard_gateway_host_seconds_per_output_token` | Slow-quartile decode cost per output token, measured from the first content chunk. |
| `devshard_gateway_inflight_input_tokens` | Current in-flight input tokens tracked by the gateway limiter. |
| `devshard_gateway_inflight_input_tokens_by_model` | Current in-flight input tokens per model. |
| `devshard_gateway_inflight_output_tokens` | Current in-flight reserved output tokens tracked by the gateway limiter. |
| `devshard_gateway_inflight_output_tokens_by_model` | Current in-flight reserved output tokens per model. |
| `devshard_gateway_limiter_queued_input_tokens_by_model` | Input tokens of the requests waiting for a free slot, per model. |
| `devshard_gateway_limiter_queued_output_tokens_by_model` | Reserved output tokens of the requests waiting for a free slot, per model. |
| `devshard_gateway_participant_first_content_seconds` | Time from inference send until first content by participant and model. |
| `devshard_gateway_participant_inter_chunk_seconds` | Mean silence between streamed chunks within one attempt, by participant and model. |
| `devshard_gateway_participant_max_inter_chunk_seconds` | Longest silence between two streamed chunks within one attempt, by participant and model. |
| `devshard_gateway_participant_missed_deadlines_total` | Total receipt and first-token deadlines a participant missed on a model, each of which narrowed its window. |
| `devshard_gateway_participant_output_tokens_total` | Output tokens a participant generated on a model: the host's usage completion_tokens, else the logprob entries it streamed. |
| `devshard_gateway_participant_prefill_seconds_per_input_token` | Receipt-to-first-content time divided by input tokens, by participant and model. |
| `devshard_gateway_participant_receipt_seconds` | Time from inference send until receipt confirmation by participant and model. |
| `devshard_gateway_participant_total_attempt_seconds` | Total inference attempt time by participant and model. |
| `devshard_gateway_on_demand_validations_invalid_total` | On-demand validations in which the asked host found the participant's answer invalid. |
| `devshard_gateway_on_demand_validations_total` | On-demand validations by result. |
| `devshard_gateway_served_bindings_total` | Total served streams checked against the Finish their host signed, by verdict. |
| `devshard_gateway_stream_log_replays_total` | Repeated streamed requests that took over a live stream log, counted when the takeover starts. Like a cache hit it runs no race; it is not counted in the cache hits. |

### Metric changes

A dashboard or alert outside this repository may query a family this gateway does not emit; each row names the one to query instead, or says why none exists. devshardctl emits 95 families, and 19 `devshard_accounting_*` more with its stats on; 53 of the 95, and all 19, are not emitted here. The `participant_window_*` and `escalation_decisions_total` rows are this gateway's own former families.

| Not emitted | Query instead |
| --- | --- |
| `devshard_gateway_no_winner_attempts_total` | `devshard_gateway_attempt_failures_total{visibility="no_winner"}`; an answer that arrived complete and reached nobody is `devshard_gateway_attempts_terminal_total{visibility="no_winner",outcome="success"}` |
| `devshard_gateway_user_visible_wins_total` | `devshard_gateway_attempts_terminal_total{visibility="user_visible_winner"}` |
| `devshard_gateway_critical_user_failures_total` | `devshard_gateway_requests_total{outcome="failure"}` |
| `devshard_inference_timeouts_total` | `devshard_gateway_timeout_actions_total{action=~"completed\|failed"}` |
| `devshard_gateway_escrow_participant_limited` | `devshard_gateway_escrow_blocked_participants > bool 0` |
| `devshard_gateway_participant_window_size` | `GET /v1/admin/hosts`, `input_window_tokens` and `output_window_tokens`. A host's admission window is two windows counted in tokens, per model; a gauge for each would add a per-participant, per-model series to every scrape for a number an operator reads when a host is behaving oddly, so the window state lives on the admin view alone. |
| `devshard_gateway_participant_window_inflight` | `GET /v1/admin/hosts`, `inflight_input_tokens` and `inflight_output_tokens`, for the same reason. `devshard_gateway_participants_exhausted` is the scrape's answer to "how many pairs would refuse an attempt right now". |
| `devshard_gateway_escalation_decisions_total` | `devshard_gateway_attempts_started_total{role="speculative"}` by `reason`; that family carried the race's start plan, never what triggered an escalation |
| `devshard_gateway_heightsync_seconds_since_contact` | `GET /v1/debug/heightsync`, `escrows[].contacts[].since_contact` (milliseconds) |
| `devshard_gateway_heightsync_arming_predicted` | `GET /v1/debug/heightsync`: `contacts[].since_contact` past `idle_timeout` |
| `devshard_gateway_heightsync_host_height` | `GET /v1/debug/heightsync`, `tips[].height` with `originator`, where `fresh` is true |
| `devshard_gateway_heightsync_host_height_lag` | `GET /v1/debug/heightsync`: the highest fresh `tips[].height` minus each fresh slot's |
| `devshard_gateway_heightsync_height_spread` | `GET /v1/debug/heightsync`: highest minus lowest non-zero `tips[].height` |
| `devshard_gateway_heightsync_host_claim_age_seconds` | `GET /v1/debug/heightsync`, `tips[].age` (milliseconds) |
| `devshard_gateway_heightsync_host_sync_state` | `GET /v1/debug/heightsync`, `sync_states[].state` |
| `devshard_gateway_heightsync_cadence_events_total` | `GET /v1/debug/heightsync`, `cadence_counts` |
| `devshard_gateway_heightsync_seconds_since_turnover` | `GET /v1/debug/heightsync`, `seconds_since_turnover` |
| `devshard_gateway_heightsync_turns_abandoned_total` | `GET /v1/debug/heightsync`, `abandoned_turns` |
| `devshard_gateway_heightsync_anchors_last_block` | `GET /v1/debug/heightsync`, `anchors_last_sealed.by_kind` |
| `devshard_gateway_heightsync_anchors_per_block` | `GET /v1/debug/heightsync`, `anchors_per_block` |
| `devshard_gateway_heightsync_turnovers_per_block` | `GET /v1/debug/heightsync`, `turnovers_per_block` |
| `devshard_gateway_heightsync_blocks_without_anchor_total` | `GET /v1/debug/heightsync`, `blocks_without_anchor` |
| `devshard_gateway_heightsync_peer_seen` | `GET /v1/debug/heightsync`, `peer_seen[].bits`; `DEVSHARD_GATEWAY_HEIGHTSYNC_PEER_MATRIX` is not read |
| `devshard_gateway_heightsync_peer_seen_count` | `GET /v1/debug/heightsync`, `peer_seen[].count` |
| `devshard_gateway_heightsync_peer_seen_unseen_total` | `GET /v1/debug/heightsync`: observers whose `peer_seen[].bits` lack the slot |
| `devshard_gateway_heightsync_exchanges_total` | `GET /v1/debug/heightsync`, `overlap` (`total`, `with_section`, `with_stamp`, `agreed`) |
| `devshard_gateway_heightsync_gateway_tip` | `GET /v1/debug/heightsync`, `gateway_tip` |
| `devshard_gateway_rpc_requests_last_minute` | not emitted, non-goal: the gateway does not scrape the hosts' `GET /devshard/stats/rpc`; read it on the host |
| `devshard_gateway_rpc_banned_last_minute` | not emitted, non-goal: same, a host's own rate-limit counts |
| `devshard_gateway_rpc_endpoint_requests_last_minute` | not emitted, non-goal: same |
| `devshard_gateway_rpc_endpoint_banned_last_minute` | not emitted, non-goal: same |
| `devshard_gateway_rpc_zone_requests_last_minute` | not emitted, non-goal: same |
| `devshard_gateway_rpc_zone_banned_last_minute` | not emitted, non-goal: same |
| `devshard_gateway_rpc_attach_attempts_last_minute` | not emitted, non-goal: same |
| `devshard_gateway_rpc_attach_banned_last_minute` | not emitted, non-goal: same |
| `devshard_gateway_rpc_reconnects_last_minute` | not emitted, non-goal: same |
| `devshard_gateway_rpc_stats_up` | not emitted, non-goal: there is no scrape whose health to report |
| `devshard_gateway_rpc_minute_unix` | not emitted, non-goal: same |
| `devshard_gateway_rpc_stats_partial` | not emitted, non-goal: same |
| `devshard_gateway_capacity_scale` | `devshard_gateway_capacity_scale_by_model`: caps are scaled per model, so there is no gateway-wide scale |
| `devshard_gateway_capacity_total_weight` | `devshard_gateway_capacity_total_weight_by_model`, for the same reason |
| `devshard_gateway_capacity_baseline_weight` | `devshard_gateway_capacity_baseline_weight_by_model`, for the same reason |
| `devshard_runtime_reserved_tokens` | not emitted, non-goal: the escrow pick no longer scores by reserved prompt tokens; input tokens in flight are `devshard_gateway_inflight_input_tokens_by_model`, an escrow's load `devshard_runtime_active_requests` |
| `devshard_gateway_picker_choice_total` | not emitted, non-goal: no per-escrow pick counter; how load spreads across escrows is `devshard_runtime_active_requests{devshard_id,model}` |
| `devshard_gateway_participant_limit_rejections_total` | a send a host's window or cut-off refuses is `devshard_gateway_ghost_nonces_burned_total{reason=~"participant_window_full_no_send\|participant_cut_off_no_send"}` by `participant`; a request no host could take is `devshard_gateway_requests_total{outcome="failure",reason="no_attempts"}` |
| `devshard_gateway_participant_quarantine_state` | `devshard_gateway_participant_breaker_state{state!="closed"} == 1` and `devshard_gateway_host_ejected == 1`: a per-host window with a cut-off replaced quarantine |
| `devshard_gateway_participant_quarantine_transitions_total` | `changes(devshard_gateway_participant_breaker_state{state="open"}[...])`, with the journal lines `host cut off after transport faults` and `host back after its cut-off` |
| `devshard_speculative_decisions_total` | `devshard_gateway_attempts_started_total{role="primary"}` by `reason`: `primary` started alone, `primary_suspicious` and `primary_degraded` were hedged from the start |
| `devshard_speculative_attempt_starts_total` | `devshard_gateway_attempts_started_total{role="speculative"}` by `reason` |
| `devshard_gateway_slot_decisions_total` | `decision="real_send"` is `devshard_gateway_attempts_started_total`; `decision="ghost_no_send"` is `devshard_gateway_ghost_nonces_burned_total`; a warmup probe is the journal line `escrow warmed`, and a model that makes videos gets none |
| `devshard_gateway_error_miss_rejects_total` | not emitted, non-goal: devshardctl never incremented it; a rejected error miss is `devshard_gateway_error_miss_verify_rejects_total{cause,completeness}` |
| `devshard_gateway_chat_cache_total` | `result="hit"` is `devshard_gateway_cache_hits_total` (no `model`); `stored` and each `skipped_<reason>` are `devshard_gateway_cache_results_total{model,result}`, the refusal named without the `skipped_` prefix |
| `devshard_gateway_startup_skipped_escrow` | not emitted, non-goal: an escrow whose session will not open is retried every lifecycle tick rather than disabled for the process's life; the journal line `devshard could not be opened, retrying` names it |
| `devshard_gateway_host_ping_ticks_skipped_total` | `devshard_gateway_host_ping_ticks_total{outcome="skipped"}` |
| `devshard_gateway_host_ping_participant_info` | not emitted, non-goal: every ping series is already labelled `participant_key` |
| `devshard_gateway_host_ping_probe_kind` | not emitted, non-goal: the `source` label on `devshard_gateway_host_clock_divergence_seconds` says how a host's time was read |
| `devshard_accounting_assigned_nonces` | `GET /api/v1/epochs/current/participants` on `DEVSHARD_STATS_PORT`, `assigned_nonces` |
| `devshard_accounting_disposition` | the same route, `dispositions` and `counters[]` |
| `devshard_accounting_delivery` | the same route, `counters[]` by `terminal` and `usage` |
| `devshard_accounting_timeout_outcome` | the same route, `timeout_outcomes` and the timeout fields of `counters[]` |
| `devshard_accounting_protocol_misses` | the same route, `protocol_misses` |
| `devshard_accounting_protocol_invalid` | the same route, `protocol_invalid` |
| `devshard_accounting_unresolved_challenges` | the same route, `unresolved_challenges` |
| `devshard_accounting_in_flight` | the same route, `in_flight` |
| `devshard_accounting_in_flight_requests` | the same route, `in_flight_requests`; the scrape's nearest is `devshard_gateway_host_inflight_requests{participant_key}` |
| `devshard_accounting_timeout_pending` | the same route, `timeout_pending` |
| `devshard_accounting_pending_classification` | the same route, `pending_classification` |
| `devshard_accounting_unclassified` | the same route, `unclassified` |
| `devshard_accounting_overclassified` | the same route, `overclassified` |
| `devshard_accounting_unknown_reason_total` | the same route, `unknown_reason_total` |
| `devshard_accounting_cross_check_error` | the same route, `cross_checks` |
| `devshard_accounting_finding` | the same route, `findings` |
| `devshard_accounting_disposition_drops` | `devshard_gateway_journal_money_refused_total`, facts the journal refused past its ceiling before they reached the ledger, and `devshard_gateway_nonce_ledger_unknown_escrow_facts_total`, facts the ledger dropped for an escrow it does not hold |
| `devshard_accounting_writer_errors` | not emitted, non-goal: the ledger serves no Prometheus; a failed save is the log line `nonce accounting save failed` |
| `devshard_accounting_recording_errors` | not emitted, non-goal: the same; a refused fact is the log line `nonce accounting refused a fact`, except one about an escrow the ledger does not hold, which `devshard_gateway_nonce_ledger_unknown_escrow_facts_total` counts instead |

The gateway emits neither label nor the value below, so a selector that names one matches nothing:

- `devshard_gateway_participant_transport_errors_total` has no `path_kind`: every error it counts is an inference request.
- `devshard_gateway_user_requests_with_hidden_failure_total` has no `severity`: every hidden failure it counts is on a protected request.
- `devshard_gateway_host_ping_up`, `devshard_gateway_host_ping_rtt_seconds`, `devshard_gateway_host_ping_last_probe_timestamp_seconds` and `devshard_gateway_host_clock_divergence_seconds` have no `host`: the host is `participant_key`, the participant's key rather than the dial address.
- `devshard_gateway_attempts_started_total` has no `quarantine_mode`: the per-host window and cut-off replaced quarantine.
- `devshard_gateway_host_ping_ticks_total` counts skipped waves too: what the devshardctl family counted is `{outcome="started"}`.
- `outcome="due"` on `devshard_gateway_timeout_sweep_total`: `applied` plus `failed` is what a tick found, short of it only on a tick that shutdown cut off mid-round.

Participant-labelled race series — `devshard_gateway_attempts_*`, `devshard_gateway_attempt_failures_total`, `devshard_gateway_timeout_actions_total`, `devshard_gateway_stream_carry_overflow_total` and every `devshard_gateway_participant_*` family except the breaker gauge — are deleted once their participant and model go unwritten for `perf_host_staleness_seconds`. A host that returns afterwards starts from fresh counters, which `rate()` reads as a reset.

`devshard_gateway_participant_breaker_state` stops reporting a pair the participant limiter forgot on the same window, and `devshard_gateway_participants_tracked` counts only the pairs it still holds.

## Tracing

`DEVSHARD_OTEL_ENABLED` turns OpenTelemetry tracing on, exporting to `OTEL_ENDPOINT` with `OTEL_HEADERS`; spans carry the service name `devshardctl` (`observability.GatewayServiceName`), which the Tempo queries and dashboards select on. Off, the tracer is a no-op. A broken exporter or a malformed header degrades to no tracing and a warning, never to a gateway that will not start (`app/tracing.go`), and spans are flushed for up to ten seconds at shutdown.

Every chat request opens a `gateway.request` root span (`api/routes.go`, `chat`), and the race runs under it. The transport stamps `traceparent` and `X-Request-Id` on every host call made under a live span, over JSON and Connect alike, so a host's spans join the request's trace; `trace_id` is the join key with the logs. Timeout votes and settlement run after the request on their own context and start no trace. Ids belong in span attributes and log lines, never in metric labels ([`devshard/docs/gateway-tracing.md`](../../../docs/gateway-tracing.md)).

How each escrow reaches its hosts is in two series: `devshard_gateway_escrow_sessions_total{path}` counts each escrow-host binding once, by `h2` (Connect over HTTP/2) or `json`, and `devshard_gateway_host_rpc{peer,mode}` is 1 per host and mode while a live escrow binds it (`registry/registry.go`, `bindPeerRPC`; `metrics/peer_rpc_recorder.go`).

## Reading the gateway's state

| To see | Call |
| --- | --- |
| what is routable, and the config in force | `GET /v1/admin/state` |
| the stored admin overrides, as a `PUT` would write them back | `GET /v1/admin/settings` |
| every escrow row the process owns | `GET /v1/admin/devshards` |
| the full participant keys to paste into a `participants` list | `GET /v1/admin/hosts` — never a log line's short host label, which is the last eight characters and matches nobody |
| rotation's last outcome per model | `GET /v1/debug/rotation` |
| which slot answered which height-sync turn | `GET /v1/debug/heightsync` |
| one escrow's protocol state | `GET /devshard/{id}/v1/state` |
| what happened to one request's nonces | `GET /v1/requests/{id}` |
| hosts the gateway distrusts | `GET /v1/admin/suspicious-hosts` |
| the client API keys, without their values | `GET /v1/admin/api-keys` |
| which filters each model runs, and where they come from | `GET /v1/admin/filters` |
| which models take images, video, audio or text files, or generate videos, and how much | `GET /v1/admin/filters`, under `effective` |
| why one host is or is not taking work | `GET /v1/admin/hosts` |
| how many more tokens each host, model and the network can take | `GET /v1/admin/capacity` |

`GET /v1/debug/heightsync` reads each session's published height-sync view, not the session itself, so the read never waits on an escrow's lock (`registry/session.go`, `HeightSyncView`). A nonce commit and an applied response only mark that view stale and leave its snapshot, which takes the session lock again, to the view's trailing flush (`user.Session.publishHeightSyncViewOffPath`): the view lags the session by about its publish interval.

An escrow row in `GET /v1/admin/state` and `GET /v1/admin/devshards` carries, besides the gateway's own labels (`rotation_role`, `rotation_epoch`, `active`, `settlement_pending`), the chain facts the gateway resolved for it: `chain_epoch`, the epoch the chain stamped on the escrow, whose settle deadline the deadline rule reads (`0` while unresolved); `amount`, the escrow's funded amount (`0` while unresolved); and `gone_from_chain`, true once the chain no longer holds the escrow, which takes it out of service and out of the unsettled count. A `GET /v1/admin/devshards` row whose session is resident (published or still draining) also carries `runtime` with the session's current `nonce`; a row with no resident session has none, which is how a reader tells a live escrow from a stored one (`api/admin_devshards.go`).

### What a host answer carries

`GET /v1/admin/hosts` joins the two snapshots that already exist, one row per participant and model. Nothing is computed for it: each field is a value one of the two limiters or the tracker already holds, asked for on demand rather than waited for at the next scrape. For the congestion windows it is the only surface there is — no gauge carries them.

| Field | Where it comes from |
| --- | --- |
| `ejected`, `degraded`, `inflight`, `decode_seconds_per_token` | the performance tracker: whether routing withholds this host, whether it would without the pool-wide cap, and how fast it decodes |
| `input_window_tokens`, `output_window_tokens`, `inflight_input_tokens`, `inflight_output_tokens`, `cutoff`, `backoff_count`, `available` | the participant limiter: the size of each congestion window, what is in flight against it, the cut-off's state, how deep its backoff has gone, and whether the host would be admitted right now |
| `context_limit`, `version_refusals`, `tool_refusals`, `context_refusals`, `media_refusals` | what this host's build refused |
| `suspicious` | whether an operator pinned it |

`backoff_count` is the answer to "was this host cut off once or eleven times": it is what makes the next cut-off a minute long instead of five seconds. `degraded` beside a false `ejected` means the pool-wide cap is withholding the withholding, because too many of that model's hosts are failing at once.

### What a capacity answer carries

`GET /v1/admin/capacity` answers how much more each host, model and the network can take, read on demand and changing nothing. With no query it returns the network block and one block per model, without host rows. `?model=M` returns that model and one row per host tracked for it; `?participant=P` returns the models that host is tracked in with only its row; both together return one row. A model or participant the gateway does not know is a `404`, so a mistyped name is not read as no capacity.

The answer carries `epoch`, the epoch `limiter_rejections` is counted in (`0` before the chain reported one), and `models` in model order. A model block carries `model`, `live_hosts` (its hosts that are not cut off), `inflight_requests` on those hosts, and `input` and `output`, each with `window_tokens`, `inflight_tokens` and `headroom_tokens`: sums over the model's hosts that are not cut off, the same hosts the admission sums. A host row carries `participant_key`, `inflight_requests` and `input` and `output`, each with `floor_tokens`, `initial_tokens`, `step_tokens`, `peak_inflight_tokens` (the host's epoch peak) and `headroom_tokens`; the host's window, tokens in flight, cut-off and availability are on `GET /v1/admin/hosts`. A host's headroom is its window less what is in flight, never below zero, and sums saturate at the largest int64. The load still held on cut-off hosts is reported apart in `cut_off`: `hosts`, `inflight_requests`, `inflight_input_tokens` and `inflight_output_tokens`.

The model's `gateway` block holds the limiter's caps for requests, input tokens and output tokens, each read now rather than as the last request left it, with `inflight`, `queued` and `headroom` against it. `bound_by` names the term that sets a cap: `configured_cap`, `scaled_cap` (the configured number cut down by the model's scale factor), `weight`, `host_windows` or `unlimited`, where `cap` and `headroom` are `null`. When the configured or scaled input cap and what the weight earns are equal, the cap is named, as `configured_cap` or `scaled_cap` according to whether the scale factor cut it. `no_live_weight` is true while the model's weight is gone and every request for it is refused whatever the caps say. A headroom of zero does not always mean the next request is refused: when nothing is in flight, a host takes one request whatever its window and the gateway lets one past a `weight` or `host_windows` cap, so a request larger than the headroom is admitted. A `configured_cap` or `scaled_cap` holds even then, and a cap of 0 refuses every request.

The `gateway` block's `queued_bytes` is the one limit that is not per model: the cap on the request bodies waiting in the queue (`GATEWAY_MAX_QUEUED_REQUEST_BYTES`) is shared by every model, so every model block shows the same figures and they are never summed. `cap` is that limit, `held` the bytes of the bodies waiting now (bodies in flight are not counted), and `headroom` the cap less `held`, never below zero. `bound_by` is `configured_cap`; a limiter that held no cap would report `unlimited` with `cap` and `headroom` `null`, but the setting is validated to a value between 10 MiB and 1 TiB, so a running gateway always has one. The cap applies only to a request that has to wait: one that fits is admitted whatever the headroom, and a waiting request is refused with `queue_bytes` when its body is larger than the headroom, so a headroom above zero does not promise the next waiting request a place. It is read in the same pass as the queue depth, so the figures agree.

The model's `headroom` is the smaller of the gateway's room and its live hosts' room on each side, and `input_bound_by` and `output_bound_by` say which it was: `gateway` or `hosts`. Queued bytes are not part of it. The network block carries `inflight_requests`, `input` and `output`, the models added up, `limiter_rejections` for every model, and `headroom`, the sum over models of each model's smaller room on each side.

`limiter_rejections` counts what the limiter refused in the current epoch, per reason and only for the reasons that occurred (`queue_bytes` among them), and is `null` when accounting is off. Hosts that hold weight but have not served a request, or were dropped after sitting idle, are not tracked and so have no row and no share of the sums. The host sums and the caps are read a moment apart, so they can differ by what moved between the two reads.

## When something is wrong

| Symptom | Look at |
| --- | --- |
| every request 429 | `limiter_queue_depth` and `enforced_max_input_tokens_by_model` / `enforced_max_output_tokens_by_model` — the weight model may have scaled the token budgets to almost nothing after an epoch switch |
| every request 503 with no model listed | the chain snapshot is stale, or the escrow set is empty — check `chain_snapshot_healthy` and `/v1/admin/devshards` |
| 503 on a healthy-looking gateway | `buffered_response_bytes` at the ceiling: replies being assembled or recorded are holding the whole budget; `stream_logs` says how many live stream logs are among them |
| a model returns 401 to every caller but the admin | the model has no `access` — set it under `models.<id>.access` |
| the admin surface 404s | `DEVSHARD_ADMIN_API_KEY` is unset |
| burns climbing | `ghost_nonces_burned_total` by reason — see [accounting.md](./accounting.md) |
| prompts past a model's context reach hosts | the log line `prompt tokenizer could not be loaded`, `prompt tokenizer pin could not be read`, `model has no tokenizer the gateway reads` or `prompt tokenizer parse panicked` for the model, or no context length for it — see "The context check" |
| shutdown reports "abandoned with work still running" | a host stopped answering and the drain hit the grace period; the votes it owed were not paid |

To reproduce an escrow lifecycle problem (create, drain, timeout votes, settle, prune) without a stand, use the scenario tests in [`scenarios/`](../scenarios/README.md); the `loadsim` test described in [CONTRIBUTING.md](../CONTRIBUTING.md#load-simulation) stays the profiling tool.

## The funding planner

The planner and the epoch bridge create and retire escrows. An escrow whose balance falls under the model's floor keeps serving the requests it can afford: routing spends starved residue first on small requests, and a depletion mark other than the nonce cap is dropped and counted instead of retiring the escrow. At least `full_context_slots` full regular escrows are kept (the guarantee; a standby does not count), capacity follows demand, and creates are bounded by `max_unsettled` and by a rate bucket of two at once, then one per refill. The epoch bridge keeps its window: inside it the planner funds only the guard shortfall, held to `temp_count`, and the capacity shortfall, both as temps at the bridge label, and retires nothing but a nonce-capped escrow. After PoC it funds the regular set and retires the old temps once the spread is met. Read `escrow funding planned` and `devshard_gateway_planner_decisions_total` to see what it decided.

What to watch:

| Signal | Healthy |
| --- | --- |
| `devshard_gateway_funding_guarantee{model}` | at or above 0; below 0 the guarantee is short, and `funding guarantee broken` says why (wallet, breaker, PoC); inside the bridge window a model whose `temp_count` is below `full_context_slots` can read below 0 without that line |
| `devshard_gateway_escrow_money{model,class}` | `free` follows demand; `stuck` stays near 0 |
| `devshard_gateway_planner_decisions_total{model,action,reason}` | creates and retires track demand; a steady stream of `capacity` creates with a flat `max_unsettled` is churn against the budget |
| `devshard_gateway_planner_ignored_marks_total{model,reason}` | balance marks dropped by design; a rising `balance_floor` count is routing reporting what the planner already plans for |
| `devshard_gateway_escrow_deadline_unsettled_total{model,reason}` | 0; any `deadline_passed` is money lost |

## Stop token ids

A request's `stop_token_ids` are checked against the vocabulary the chain pins for the routed model in the current epoch, the same size the executor and the validator bound token ids by (`app/stop_token_vocabulary.go`). The gateway reads the model's Hugging Face repo and commit from the epoch's model snapshot on chain and the `vocab_size` from that commit's `config.json` on the Hugging Face hub, so a gateway that accepts `stop_token_ids` needs egress to `huggingface.co`. A resolved size is cached for good, since a pinned commit never changes. The first request for a model in an epoch waits for the lookup, up to 10 seconds; a failed lookup is retried after 10 minutes, and until then every request with `stop_token_ids` for that model is refused. The gateway looks the size up only for a model one of its escrows serves (`api/routes.go`, `servedModelVocabulary`), so a client naming arbitrary models cannot grow the cache or reach the chain; for any other model the field is refused like an unknown size. Until the first epoch is known, or while the size cannot be resolved, a request carrying `stop_token_ids` is refused with a 400 rather than forwarded with an id nobody proved safe. A request without them never triggers the lookup. See [`filters/README.md`](../filters/README.md), "Stop token ids".

## The context check

A chat request whose prompt and `max_tokens` its model's context cannot hold is refused with a 400, `invalid_request_error` / `context_length_exceeded`, before any nonce exists; the route's status series counts it, and it is not captured. The prompt is counted with the `tokenizer.json` of the Hugging Face repo and commit the epoch's model snapshot pins (`app/prompt_tokens.go`), so a gateway with a chain needs egress to `huggingface.co` for the check, as for `stop_token_ids`. Each served model's file, up to 20 MB today, is fetched once per pinned commit, in the background, on the first request for the model; until it loads, and for a model whose commit ships no `tokenizer.json` the gateway reads (Kimi-K2.6 ships a tiktoken model), requests go to a host unchecked, except for their images. A failed fetch is retried after 10 minutes; when the pin moved and the new file fails to load, the model is unchecked until it loads, rather than counted with the previous file. The log reads `prompt tokenizer loaded` on a load, `model has no tokenizer the gateway reads` for a pin that is not checked, `prompt tokenizer parse panicked` (an error, also not checked until the pin moves) for a file whose parse panicked, `prompt tokenizer could not be loaded` on a failed fetch, and `prompt tokenizer pin could not be read` when the chain query fails, in which case a tokenizer already loaded keeps counting. The context length is the `--max-model-len` governance registers, else `models.<m>.max_model_len`; a model with neither is not checked. An image adds its tokens by area alone, without the floor and the markers of its estimate, to the prompt's, with a tokenizer or without one; that count may run high, so a request with images that nearly fills the context may be refused although it would fit ([`modalities/README.md`](../modalities/README.md), "Tokens"). See [request.md](./request.md), "Step 6 in detail".

## Where to change what

| To change | Go to |
| --- | --- |
| a default | `config/defaults.go`, `Defaults()` |
| which variables are read | `env/env.go` — and nowhere else |
| what an admin may override at runtime | `config.Overrides` |
| a route or its auth tier | `api/routes.go`, `routes()` |
| what shuts down when | `app/lifecycle.go`, `shutdownOrder` |
| a metric or its labels | `metrics/` |

## On-demand validation

An answer that somebody knows to be broken can be validated by another host on the operator's demand. A negative result opens the ordinary validation vote, and an answer the vote rejects is refunded to the escrow. [`ondemand/README.md`](../ondemand/README.md) has the states and the order in which hosts are asked.

The switch is `on_demand_validation_enabled` in the admin settings, off by default. A change applies to the next call:

```bash
curl -sS -X POST "$GATEWAY/v1/admin/settings" -H "Authorization: Bearer $ADMIN_KEY" -d '{"on_demand_validation_enabled":true}'
```

With the switch off a `POST` is refused with 409. `GET` still reads earlier results, and validations already started are followed to their end.

The operator names an answer or a video by its escrow and nonce. For an answer, `GET /v1/requests/{id}` with its `X-Request-Id` returns them as `escrow_id` and `winner_nonce`; for a video, the `video generated` line carries `escrow` and `nonce` beside the video's id. An answer served from the response cache has no request record, so its id gets 404 there. `POST` answers 202 with the validation as it stands, `GET` on the same path reads it, also after a restart and after the escrow settled:

```bash
curl -sS -X POST "$GATEWAY/v1/admin/devshards/93033/validation/412" -H "Authorization: Bearer $ADMIN_KEY"
curl -sS "$GATEWAY/v1/admin/devshards/93033/validation/412" -H "Authorization: Bearer $ADMIN_KEY"
```

```json
{"escrow_id":"93033","nonce":412,"state":"vote_open","votes_valid":0,"votes_invalid":1,"vote_threshold":8,"requested_at":"2026-01-01T12:00:00Z","updated_at":"2026-01-01T12:01:30Z","executor":"gonka1executor","requests":1,"host_answers":{"gonka1other":"taken"}}
```

The validation of a video can take half an hour on each host asked. In this version a host votes against a video only when it claims other tokens than it costs, or when its executor does not open it. Any other failure gives no vote, and such a validation ends `no_host_could_validate` ([`ondemand/README.md`](../ondemand/README.md), "Flow").

An unknown escrow or nonce gets 404. On an escrow without traffic the finish of the newest answer is sent only after `DEVSHARD_QUIET_SETTLE_DELAY` (5 minutes by default), so its validation stays `waiting` until then.

What a validation costs:

- **The host asked** replays the answer once, or one step of a video, and is not paid for it.
- **The other hosts** replay it only if a vote opens.
- **The executor** hands the payload over once more for every replay, and loses the price of the answer if the vote rejects it.
- **The escrow** pays the fee of one nonce whenever a pass sequences verdicts. While a validation is open the gateway also asks every host of that escrow for its mempool every 30 seconds.

The hosts limit an escrow to 3 on-demand validations per executor and one more for every 4 answers that executor finished. A dishonest gateway can therefore make the others replay about a quarter of an executor's answers without paying for it, pick the answers most likely to look wrong, and pick the moment. It cannot invent a result: the asked host replays the answer itself, a majority of the slots has to agree before anything is refunded, and an error answer that claims no tokens or a single missed fetch does not count against the executor ([`devshard/docs/attacks.md`](../../../docs/attacks.md), "On-demand validation").

`devshard_gateway_on_demand_validations_total` counts how on-demand validations end, and `devshard_gateway_on_demand_validations_invalid_total` counts, per executor, those that said "invalid"; that includes an executor that did not hand the payload over. Each finished one writes one `on-demand validation finished` line.

## One process per escrow set

The gateway is one process per set of escrows. It keeps its state in its own SQLite store under `DEVSHARD_STORAGE_DIR` and shares it with no other process: two gateways given the same escrows, through `DEVSHARDS_JSON` or the admin API, would each sequence their nonces and each ledger would see only its own share, which the chain rejects as diverged state. The devshardctl gateway's Postgres settings (`PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE`, `PG_CONNECT_TIMEOUT`) are not read; when any is set the gateway logs `legacy Postgres settings are ignored` at boot, naming them (`env.LegacyPostgresVariablesSet`).

## Release and rollback

A release is an image, built and pushed by `make release` from `devshard/cmd/gateway`. It refuses to run without `GATEWAY_VERSION`, which is stamped into every settlement ([`CONTRIBUTING.md`](../CONTRIBUTING.md)), and without `GATEWAY_TAGS`, the tags the image is pushed under as `$(GATEWAY_IMAGE):<tag>`; it builds for `linux/amd64` (`PLATFORM`):

```
cd devshard/cmd/gateway
make release GATEWAY_VERSION=<version> GATEWAY_TAGS='<tag> <tag>-latest'
```

The stack in [`deploy/`](../deploy/) runs the image `GATEWAY_IMAGE` names, a full reference with its tag. To deploy a release, set it to the new tag and recreate the container from the `deploy` directory:

```
export GATEWAY_IMAGE=<registry>/<image>:<tag>
docker compose -f docker-compose.devshard-gateway.yml pull
docker compose -f docker-compose.devshard-gateway.yml up -d
```

`up -d` stops the running container with SIGTERM, so the outgoing gateway runs its whole shutdown ("Shutdown") before the new one opens the same storage directory. To go back one tag, set `GATEWAY_IMAGE` to the previous tag and run the same two commands.

What a rollback reads depends on what the newer release wrote into the storage directory:

- **`gateway.db`** is versioned by `schema_version`, one row per applied entry of `migrations` (`store/store.go`, `migrate`). The list is append-only, so a release reads every store a release with a list no longer than its own wrote, and migrates it up at `Open`. An older release opening a store a newer one migrated applies nothing and does not refuse it: the tables and columns it knows are all still there, and every column a later entry adds carries a default, so the rows it inserts stay valid. A rollback across a migration that is not a plain added table or column is not covered by this; read the entries the newer release added before rolling back over them.
- **`accounting.db`** carries the ledger's `accounting.SchemaVersion` and is read only by a release with the same number (`accounting/sqlload.go`, `Store.Load`). Across a change of that number the ledger starts without its stored counters, logs `nonce accounting started without its stored counters`, and replaces the stored tables on its next write. That loses the ledger's history, never money: the ledger is observation, and settlement reads the escrow sessions ([accounting.md](./accounting.md), "Storage").
- **The escrow sessions** (`escrow-<id>/epoch_<N>.db`, "Session storage") are written by the devshard libraries the release is built with, and a gateway release runs only with the devshard release of the same version.

## Backup and restore

The storage directory (`DEVSHARD_STORAGE_DIR`, mounted from `DEVSHARD_STORAGE_HOST_DIR`) holds everything the gateway remembers: `gateway.db` (escrow rows, create commitments, admin overrides, client API keys), `accounting.db` (the nonce ledger) and one `escrow-<id>/` directory per escrow session. The three describe the same escrows at the same moment, so they are archived together and restored together: a `gateway.db` older than the session directories beside it lacks the rows of escrows those sessions serve, and session directories older than the rows hold nonces the hosts have moved past. No command takes a backup for you; this is the manual procedure.

1. **Stop routing.** Turn on the kill switch ("The kill switch") through the admin settings: `curl -X POST -H "Authorization: Bearer $DEVSHARD_ADMIN_API_KEY" -d '{"disabled": true}' "$GATEWAY/v1/admin/settings"`. Clients are refused from then on; the admin and recovery surfaces stay up.
2. **Wait for the drain.** `devshard_gateway_inflight_requests` reaches 0 once the last client has its answer, and `devshard_gateway_owed_timeout_votes` reaches 0 once every vote the races owe is posted, which can take as long as the protocol's own deadline, half an hour after a host confirmed the work ([race.md](./race.md), "The timeout-vote queue").
3. **Stop the container.** `docker compose -f docker-compose.devshard-gateway.yml stop` runs the shutdown ("Shutdown"): the ledger's final write, the sessions' close and the store's close. The escrow tick and the ledger's sweep write to the storage directory while the process runs, so it is copied only once the process is down.
4. **Checkpoint the WAL.** Both databases run in WAL mode (`connectionPragmas` in `store/store.go` and in `accounting/sqlstore.go`). A clean close folds the WAL back into the database; where a `gateway.db-wal` or `accounting.db-wal` file is still there, fold it in before copying: `sqlite3 gateway.db 'PRAGMA wal_checkpoint(TRUNCATE);'`, and the same for `accounting.db`.
5. **Archive the whole directory in one piece**, for example `tar -C "$DEVSHARD_STORAGE_HOST_DIR" -czf gateway-storage-<date>.tar.gz .`, so `gateway.db`, `accounting.db` and every `escrow-<id>/` come from the same moment.
6. **Start again** with `docker compose -f docker-compose.devshard-gateway.yml up -d`; the admin overrides are in the store, so the kill switch is still on. Turn it off with `{"disabled": false}` through the same endpoint.

To restore, stop the container, replace the contents of the storage directory with one archive's contents (never files from two archives), and start it with the kill switch still on from the archived overrides; check `/v1/status` and the escrow list before turning it off. Two rules decide what a restored store does at boot ("Boot", steps 4 and 5):

- **`DEVSHARDS_JSON` writes rows back.** An escrow settled after the archive was taken has its row restored as active, and the seed writes back every seeded escrow whose row settlement deleted. Neither is served: publication asks the chain, refuses an escrow it reports settled (`bridge.ErrEscrowSettled`) and deletes its row again, so a restore cannot resurrect a settled escrow.
- **What happened after the archive is not in it.** An escrow created after the archive was taken has no row in it, so the restored gateway does not know it; an escrow that served after the archive comes back with its archived session, older than the copy its hosts hold. Take the archive right before the change it protects against, and settle or let drain what you do not need restored.

## Moving from devshardctl

The gateway reads none of devshardctl's state: its own store starts empty ([`rules.md`](./rules.md), "Migrated state"), so whatever devshardctl's store alone remembers is lost at the switch. That is its open create commitments, its parked and settle-pending escrows, and every escrow it served without a session directory the new gateway can import. An escrow nobody settles is pruned by the chain two epochs after the one that funded it and its amount split across its group, so the operator loses the refund. Cut over in this order:

1. Stop new work on devshardctl (its kill switch), and let its in-flight requests finish.
2. Settle every escrow it holds, or let it drain and settle them, and wait until it reports no open create commitment and no settle-pending escrow.
3. Copy the session directory of every escrow still worth serving and import each through `POST /v1/admin/devshards/import`, naming the variable that holds its key; an escrow with nothing left to serve is settled in step 2 instead.
4. Create the client keys with `POST /v1/admin/api-keys` and set `access` for each model under `models` in the settings before opening the gateway to clients: every model starts admin-only, and a model on the `api_key` tier answers no one until a key exists ("Who may call what", "Client API keys").

An escrow the chain already reports settled is never published: a seeded one has its session refused at open and its row deleted ("Boot", step 5), and importing one fails with `bridge.ErrEscrowSettled`, its row left for the next publication to delete. An escrow that settles on chain while it serves is parked by the escrow check that finds it settled, and the settle path then drops it without a second broadcast.

## The participants setting

`participants` is one admin setting holding three lists of participant addresses. It is set through `/v1/admin/settings`, by `PUT` or `POST`, and nowhere else: there is no env value and no default behind it.

```json
{"participants": {"trust": ["gonka1..."], "shadow": ["gonka1..."], "unthrottled": ["gonka1..."]}}
```

```bash
curl -X POST "$GATEWAY/v1/admin/settings" -H "Authorization: Bearer $ADMIN_KEY" -H "Content-Type: application/json" -d '{"participants": {"shadow": ["gonka1..."]}}'
```

- **`trust`** narrows **which participants this gateway routes client traffic to**. When it is non-empty only its members, and the `unthrottled` ones, are routed to; when it is empty everybody is, except the `shadow` members.
- **`unthrottled`** names participants whose congestion window and ejection the gateway declines to apply, and admits them whether or not `trust` names them. See routing.md, "Unthrottled participants".
- **`shadow`** names participants that receive inference probes and never client traffic. A probe repeats a client request the gateway has queued, with `max_tokens` and `min_tokens` both set to one value drawn per probe from 256 to the least of 1024, the model's output cap and the context room the prompt leaves, so the shadow host receives that client's prompt; it is sent to the host in place of the ghost burn its nonce would otherwise be, so the probe rate follows the shadow host's share of an escrow's slots, and a probe is the operator's cost: billed like the burn it replaces plus the tokens it reserves, never charged to the client it repeats. A grammar-constrained request, or one that carries tools, is repeated with no `min_tokens`; a request with under 256 tokens of room, or one whose body does not decode, is passed over for the next queued request, and when none can be repeated the shadow host's nonce is held uncommitted and asked again after a second or when a request is queued, never burned. Nothing throttles or limits a shadow host: its congestion window, cut-off and ejection do not apply to a probe. A shadow host absent from the escrow's session, owing proof-of-compute or with diverged escrow state is burned, as every host in that state is, because a probe cannot be served there. See routing.md, "Shadow participants".

**An empty `trust` with a non-empty `shadow` routes clients to everybody except the shadow members.** That is also how an operator keeps one participant out of routing without naming everybody else.

A `POST` merges inside `participants`, one sub-key at a time: a sub-key it names replaces the stored one, a sub-key it sets to `null` is cleared, and an omitted sub-key stays. `{"participants": null}` clears all three. A `PUT` replaces the stored overrides document whole, so a `PUT` that does not resend `participants` drops it.

**One model can run its own lists.** `models.<id>.participants` takes the same three sub-keys, and a list a model names is the model's list: the network list does not apply to that model and is never joined to it, and a model that names none runs the network's. `{"participants": {"shadow": ["gonka1a"]}, "models": {"qwen": {"participants": {"shadow": []}}}}` shadows `gonka1a` on every model but `qwen`, and `{"models": {"qwen": {"participants": {"shadow": ["gonka1b"]}}}}` shadows `gonka1b` on `qwen` alone and nobody else there. A `POST` merges `models.<id>.participants` one sub-key at a time, like the network lists. The checks below run on each model's effective lists, so a model list that shadows a participant the model's effective `trust` names is refused as `models[<id>].participants.shadow`. `GET /v1/admin/state` shows under `participants` the network lists and, for each model with a block, the lists that model runs under.

**That makes the lists one `PUT` away from being cleared.** A dropped `trust` fails open: the gateway routes to everybody again without refusing anything, and a dropped `shadow` makes the shadow hosts routable. The same is true of a fresh or lost store. Read the lists back either way: the `settings written` audit line carries `participants_trust`, `participants_shadow` and `participants_unthrottled` as they stand after the call, and `participants_by_model` with each model's effective lists.

An entry must look like an address. The shape is checked when the settings document is built, so a short host label pasted from a log or a Grafana `host=` tag is refused at the settings call rather than narrowing dispatch to nobody. A participant named in both `shadow` and `trust`, or in both `shadow` and `unthrottled`, is refused with an error naming it; `trust` and `unthrottled` may name the same participant. A non-empty `shadow` is also refused, for the network and for each `models.<id>`, while the effective `max_tokens_cap` is below 256: no probe can be built there.

The lists restrain nothing but routing. Host pings, catch-up, finalize, the retirement flush, the timeout sweep and the warmup prober all address the group the chain gave the escrow. See routing.md, "Paths that ignore the routing lists, by design".

**Deciding whether to promote a shadow host.** Each probe ends in one `shadow probe served` or `shadow probe failed` line and in `devshard_gateway_shadow_probes_total{participant,model,outcome}`. A served probe also records `devshard_gateway_shadow_probe_first_token_seconds{participant,model}` (only when a byte streamed), `devshard_gateway_shadow_probe_duration_seconds{participant,model}` and `devshard_gateway_shadow_probe_output_tokens_total{participant,model}`. Compare them with the same participant's `devshard_gateway_participant_*` families before moving the participant from `shadow` to `trust`. A failed probe is voted as a timeout like any nonce no reply finished. The nonce is recorded in the ledger under the terminal `shadow_probe`, so it lands on neither side of a serving ratio (accounting.md, "Four rules that keep a finding honest").

## Settling an escrow that is still busy

`POST /v1/admin/devshards/{id}/settle` answers 409 `devshard busy` while requests are still spending the escrow's nonces, and for up to a minute after its timeout sweep failed a vote, so the vote is retried before finalize pays that record in full (escrows.md, "Settlement and retirement"). By then the escrow has already been parked and taken out of routing, so it is draining: calling again once it has drained settles it.

`POST /v1/admin/devshards/{id}/settle?force=true` does not wait. This route reads `force` from the query alone and takes no body; only the batch route below also reads it from its body. It crosses the busy check and nothing else — a second admin settle of the same escrow waits for the first to return and answers 404 `unknown devshard` if the first settled it, one the rotation lifecycle has in flight is still refused, and an escrow already settled is still not rebroadcast. **The requests still in flight are failed for their callers, and their full reserved cost is paid to the hosts that held them**, because finalize closes the door on new nonces and the records still live take the settlement default. The forced call is written to the audit log as `escrow settled under force`, with `in_flight` naming how many requests it overrode.

A forced settlement runs on an escrow that still has requests, so the one that finishes last would close the escrow's store while finalize is still collecting signatures. Finalizing, building the settlement, inspecting and the admin finalize and signature-collection routes therefore each take a settlement hold, and the draining escrow closes only after they return. The hold is counted apart from requests, so it neither makes the escrow busy nor moves routing (`registry/views.go`, `Registry.HoldSettlement`).

A settle that has started runs to its end even if the client leaves, because a settle cut short between its timeout sweep and the end of finalize would pay full reserve on the records the sweep did not reach: it runs on a context detached from the request, bounded by `adminSettleTimeout` (5 minutes; `api/admin_settle.go`). That timeout starts counting before the settle waits for the escrow's operator lock, and it does not interrupt that wait: a settle queued behind another write of the same escrow waits until that write returns, then has only what is left of the 5 minutes. A settle that does time out stops before finalize or partway through it, and the next settle resumes the finalize where it stopped.

## Settling an escrow the chain has pruned

The chain deletes an escrow a couple of epochs after the one that funded it. A settle of one it no longer holds answers 410 `escrow pruned on chain` and drops the escrow's row, so it is gone from the list afterwards; nothing is finalized or broadcast. See escrows.md, "Settlement and retirement".

## Creating an escrow the wallet cannot pay for

`POST /v1/admin/escrows` reads the wallet's spendable balance before it builds the transaction, and answers 402 naming the wallet, what it holds and what the amount plus the fee needs, without broadcasting anything.

## Settling a list of escrows

`POST /v1/admin/devshards/settle` with the body `{"escrow_ids": ["93033", "93040"], "batch_size": 8, "force": true}` settles each escrow the way the single-escrow route does. `force` crosses the busy check for every escrow in the list; `?force=true`, as on the single-escrow route, does the same. A repeated id is settled once.

The answer is a stream of NDJSON (`application/x-ndjson`): `200` goes out before the first settle starts, then one line per escrow the moment it finishes, in finishing order (its transaction, or the status and message the single route would have answered with), and a last line `{"settled": N, "failed": M}`. A line for a client that has left is dropped, and once it has left no further escrow of the list is started; one already settling finishes. A list the route refuses outright (no ids, too many, a bad `batch_size`) still answers a plain `400`. Read it with `curl -N`:

```bash
curl -sS -N -X POST "$GATEWAY/v1/admin/devshards/settle" \
  -H "Authorization: Bearer $ADMIN_KEY" -H "Content-Type: application/json" \
  -d '{"escrow_ids": ["93033", "93040"], "batch_size": 8, "force": true}' | jq -c
```

- **`batch_size` at a time, four by default, sixteen at most.** Building a settlement asks every host in the escrow's group for its signature, so an unbounded batch is an unbounded fan-out onto the same hosts (`api/admin_batch.go`, `defaultBatchSize`, `maxBatchSize`).
- **At most fifty per call.** Each settle runs to its end on its own context, but a caller that leaves stops the list from going on, so a list long enough to outlive the operator's patience would stop halfway, with transactions already broadcast (`batchEscrowLimit`).

## Deactivating a list of escrows

`POST /v1/admin/devshards/deactivate` with the body `{"escrow_ids": ["93033", "93040"], "batch_size": 8}` deactivates each escrow the way `/v1/admin/devshards/{id}/deactivate` does: routing stops first, then the row goes inactive. A repeated id is deactivated once, and an id the gateway has no row for answers `404` on its own line.

The answer has the shape of the settle batch: `200` NDJSON with one line per escrow in finishing order (`{"escrow_id": "93033"}`, or its `status` and `error`), then `{"deactivated": N, "failed": M}`. The same limits apply — `batch_size` four by default and sixteen at most, fifty ids per call — and a list it refuses outright answers a plain `400` (`api/admin_batch.go`, `admitBatch`).

```bash
curl -sS -N -X POST "$GATEWAY/v1/admin/devshards/deactivate" \
  -H "Authorization: Bearer $ADMIN_KEY" -H "Content-Type: application/json" \
  -d '{"escrow_ids": ["93033", "93040"]}' | jq -c
```

A registration (`POST /v1/admin/devshards`) with `activate` false deactivates an escrow already routed the same way, so its storage can be imported once its session is released.

A deactivation does not wait on the nonce ledger: the escrow's last reading is taken in memory and the ledger's own goroutine writes it out (`accounting.Service.RequestFlush`). What it can still wait on is the escrow's last diff to its hosts, up to five seconds when the escrow holds gossiped transactions no request composed (`registry/retirement_flush.go`).
