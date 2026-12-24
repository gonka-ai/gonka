# Video generation

A host can generate a video for an escrow. A video takes minutes and cannot be compared between two runs, so it skips the parts of the protocol that exist for text: streaming, logprobs and the validator's replay. It keeps the parts that move money: one nonce, the executor's receipt and its finish.

No message, state field or RPC was added for it.

## Flow

1. The escrow owner starts a nonce through the ordinary `SessionService.Chat`, with a video request as the prompt. The executor signs its receipt.
2. The host creates the video on its ML node, polls it, and downloads the file. The owner may disconnect right after the receipt.
3. The owner polls `GET /sessions/{escrow}/videos/{nonce}` until the video is `completed` or `failed`.
4. The owner sends the same nonce again. The host answers from storage with the video's record and its `MsgFinishInference`.
5. The owner reads the file from `GET /sessions/{escrow}/videos/{nonce}/content`.

A request is a video request when its body has a text `prompt` and no `messages`. The chat API of an ML node refuses such a body, so no chat request changes its meaning.

## Request

```json
{"model": "m", "prompt": "a cat on a roof", "width": 1280, "height": 720, "seconds": 5, "fps": 24, "max_tokens": 108000}
```

| Field | Rule |
| --- | --- |
| `model` | optional; the video is made with the model the inference is signed for |
| `prompt` | required, text |
| `width`, `height` | required, 16 to 4096 |
| `seconds` | required, 1 to 120 |
| `fps` | required, 1 to 120 |
| `max_tokens` | required, at least the price in tokens |
| `num_inference_steps` | optional, 1 to 100 |
| `guidance_scale` | optional, 0 to 20 |
| `seed` | optional, −9007199254740991 to 9007199254740991 (2^53 − 1) |
| `negative_prompt` | optional |

Any other field is refused, and so is a field in another spelling (`Max_Tokens`) or given twice: the reserve is checked by one JSON parser and the video is made by another, and both have to read the same request. The seed is bounded for the same reason: executor and validators read the canonical prompt, where a number is a float and a larger seed would become another one. The ML node's own API also takes image links, file paths and model weights, and a host must not follow those for a client. The ML node applies its own limits on top.

## Price

A video costs `width × height × fps × seconds / 1024` tokens, rounded up, at the escrow's token price. The example costs 108 000 tokens. The steps do not change the price, so their limit bounds what a video may cost the host. `max_tokens` reserves them, and the existing workload check refuses a start message that declares fewer than the body does.

The finish claims zero input tokens and the video's tokens as output. A video that was not made claims nothing, and the owner gets the whole reservation back.

## When a video is not made

The host always signs a finish, so a failed video is not a miss. The record then carries an `error` with a `code`:

| `code` | Reason |
| --- | --- |
| 400 | the request breaks a rule above, or the ML node refused it with 400 or 422 |
| 429 | the host is already generating `DEVSHARD_MAX_RUNNING_VIDEOS` videos |
| 500 | the host cannot read what it keeps about its videos |
| 502 | the ML node failed, lost the video, did not hand over a whole file in 12 tries, or returned an empty one or one over 512 MiB; or the host could not write the file |
| 504 | the video was not ready a minute before the escrow's execution timeout |

The owner reads the same reason from `GET /sessions/{escrow}/videos/{nonce}`. With `code` 400 the message may be the ML node's own words, which the owner needs to correct the request. With any other code it is a text of the host that names no endpoint or path, and the host's log has the status and the length of the ML node's message, but not its words, because they may quote the prompt.

A host that takes a nonce and stops answering is still subject to the execution timeout, like for any inference.

## Reading a video

| Request | Answer |
| --- | --- |
| `GET /sessions/{escrow}/videos/{nonce}` | `status`, `progress` in percent, and `bytes` and `sha256` or `error` when finished |
| `GET /sessions/{escrow}/videos/{nonce}/content` | the MP4, whole or by `Range`; 404 until the video is finished |
| `DELETE /sessions/{escrow}/videos/{nonce}` | 204; 409 while the video is being generated, and for an `interrupted` one until its nonce is sent again and the video finishes, or its retention ends |

`status` is `queued`, `in_progress`, `completed`, `failed` or `interrupted`. Only the escrow's creator gets an answer, also after settlement.

The request has no body, so the owner signs the method and the path below the session instead, for example `GET /videos/42/content`:

```text
message   = sha256(escrow_id || "GET /videos/42/content" || timestamp as 8 bytes, big-endian)
signature = secp256k1 signature over sha256(message), 65 bytes with the recovery id
```

| Header | Value |
| --- | --- |
| `X-Devshard-Signature` | the signature in hex |
| `X-Devshard-Timestamp` | the same timestamp, in Unix seconds, at most 30 seconds off the host's clock |

In Go, `video.SignedTarget` builds the text and `transport.SignRequest` signs it.

## Restarts

The host keeps the video's job in `<data-dir>/videos` and touches the file while it works on the video. After a restart nobody touches it, and two minutes later its status is `interrupted`. The owner sends the nonce again and the host goes on with the same video on the ML node. While another process of the host still works on it, for example the old one during a rolling update, the nonce starts nothing. When the retention of an `interrupted` video ends, the host also asks the ML node to delete it.

A restart also loses a finish that no diff carries yet. The host rebuilds it from the stored response when another host asks about the execution timeout, so a finished video is no miss and nobody has to send the prompt again ([inference-lifecycle.md](./inference-lifecycle.md#8-a-restarted-executor-rebuilds-a-lost-finish)). Two cases still end in the execution timeout: the video was still being made and its nonce is not sent again, because the job on disk keeps no prompt; or the host stopped after it recorded the video and before it stored the response.

The node manager gives out no lock for a resumed video, so its ML node may get other work beside it.

Each replica of a host keeps its own videos. The routers send every request of an escrow to one replica, so the owner finds a video where it was made. When that replica is gone for good or the escrow moves to another one, the video is lost: the other replica answers 404, and a finish that was not signed yet ends in the execution timeout. A finish that was signed stays valid, and so does its price.

## Settings

| Variable | Default | Meaning |
| --- | --- | --- |
| `DEVSHARD_MAX_RUNNING_VIDEOS` | `2` | videos one process generates at once; `0` refuses every video |
| `DEVSHARD_VIDEO_RETENTION` | `24h` | how long a finished video is kept, at least `1h` |

Expired videos are removed when a new video starts and when the epoch changes. The Compose files in `deploy/join` pass both variables on to `devshardd`, and `config.env.template` shows them.

## What the ML node has to serve

The host calls the video API of [vLLM-Omni](https://docs.vllm.ai/projects/vllm-omni/en/latest/serving/videos_api/) at the endpoint the node manager gives for the model:

| Call | Use |
| --- | --- |
| `POST /v1/videos` | multipart form with `model`, `prompt`, `size`, `aspect_ratio`, `seconds`, `fps` and the optional fields; returns `id`. `aspect_ratio` is the named ratio closest to the size: MiniMax H3 requires one and still follows the size |
| `GET /v1/videos/{id}` | `status` and `progress`; `error.message` when failed, also in an answer with a 4xx or 5xx status. vLLM-Omni 0.34 reports 0 until the video is done, then 100 |
| `GET /v1/videos/{id}/content` | the MP4 |
| `DELETE /v1/videos/{id}` | called after the download, and to stop a video that ran out of time |

The node stays locked for the whole generation, so the node manager's lock must not expire sooner than a video takes. It expires after `NODE_MANAGER_LOCK_TTL_SECONDS`, 1200 by default, while a video may take 31 minutes at the default execution timeout. Set it to at least that timeout, 1920 seconds by default, where a node serves a video model.

## What nobody checks

A validator reads the video's record, which spends no [validation credit](./validation-credits.md), and votes invalid when the finish claims other tokens than the video costs, claims any for a video that was not made, or stored something that is no video record. It casts no vote on the video itself: a host can return any file and be paid, and the owner sees that only by looking at it. Send videos to hosts you have a reason to trust.
