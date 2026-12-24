# Video generation

A host can generate a video for an escrow. A video takes minutes and cannot be compared between two runs, so it skips the parts of the protocol that exist for text: streaming, logprobs and the validator's replay. It keeps the parts that move money: one nonce, the executor's receipt and its finish.

No signed message or state field was added for it. Hosts have one call of their own for it, `PayloadService.OpenVideo`, through which one [checks another's video](#how-another-host-checks-a-video).

## Flow

1. The escrow owner starts a nonce through the ordinary `SessionService.Chat`, with a video request as the prompt. The executor signs its receipt.
2. The host orders the video from its ML node with one short call, asks every 5 seconds how far it is, and downloads the file. The owner may disconnect right after the receipt.
3. The owner polls `GET /sessions/{escrow}/videos/{nonce}` until the video is `completed` or `failed`.
4. The owner sends the same nonce again. The host answers from storage with the video's record and its `MsgFinishInference`. The record holds the file's SHA-256 and, in `request` and `commitment`, what the ML node says it made and its commitment to every step of that. The finish signs the hash of the record, so none of it can change later.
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
| `num_inference_steps` | optional, 3 to 100; the ML node cannot commit to a video of fewer |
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
| 400 | the request breaks a rule above, its prompts are too long for a record of 2 MiB, or the ML node refused it with 400 or 422 |
| 500 | the host cannot read what it keeps about its videos |
| 502 | the ML node failed, reported the video `failed` (the plugin gives no code, so a request its engine refuses only in the background ends here too), has no video plugin, broke the connection, gave no usable answer for 10 minutes, made the video for another request than the owner's, lost it, did not hand over a whole file in 12 tries, or returned an empty one or one over 512 MiB; or the host could not write the file, or restarted while ordering |

The owner reads the same reason from `GET /sessions/{escrow}/videos/{nonce}`. With `code` 400 the message may be the ML node's own words, which the owner needs to correct the request. With any other code it is a text of the host that names no endpoint or path, and the host's log has the status and the length of the ML node's message, but not its words, because they may quote the prompt.

The same video is never started twice. Only an ML node that cannot be reached, or that answers 503 because it has no engine ready, passes the request on to another node. After any other error the first node may still be working on it, so the video ends as failed.

A video has no execution timeout. A member that asks its executor gets the signed prompt of a video it is still making, and rejects the timeout vote when that prompt is a video's and has the record's hash. A host that stops answering is subject to the execution timeout, like for any inference. A video still being made when its escrow is settled by force is paid in full.

## Reading a video

| Request | Answer |
| --- | --- |
| `GET /sessions/{escrow}/videos/{nonce}` | `status`, `progress` in percent, and `bytes` and `sha256` or `error` when finished |
| `GET /sessions/{escrow}/videos/{nonce}/content` | the MP4, whole or by `Range`; 404 until the video is finished |
| `DELETE /sessions/{escrow}/videos/{nonce}` | 204; 409 while the video is being generated |

`status` is `queued`, `in_progress`, `completed` or `failed`, and `progress` is what the node reports. Only the escrow's creator gets an answer, also after settlement.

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

The host keeps the video's job in `<data-dir>/videos` with the node's id of the video and the signed prompt. When it loads an escrow after a restart, it goes on with every unfinished video of it by itself: it asks the node about the id, downloads the file and signs the finish. A job without an id means the host stopped while ordering, so the video fails at no cost and no second one is started. An escrow that is already settled is not loaded.

A restart also loses a finish that no diff carries yet. The host rebuilds it from the stored response when another host asks about the execution timeout, or when it loads the escrow and finds the video's job ([inference-lifecycle.md](./inference-lifecycle.md#8-a-restarted-executor-rebuilds-a-lost-finish)).

Each replica of a host keeps its own videos. The routers send every request of an escrow to one replica, so the owner finds a video where it was made. When that replica is gone for good or the escrow moves to another one, the video is lost: the other replica answers 404, and a finish that was not signed yet ends in the execution timeout. A finish that was signed stays valid, and so does its price.

## Settings

| Variable | Default | Meaning |
| --- | --- | --- |
| `DEVSHARD_ML_CALLBACK_URL` | none | where this host's ML nodes reach it, to [check other hosts' videos](#how-another-host-checks-a-video); `http` or `https`. Without it none is checked |

A video is kept for 24 hours after the last change of its job, an unfinished one for seven days; expired ones are removed when a new video starts and when the epoch changes. The Compose files in `deploy/join` pass the variable on to `devshardd`, and `config.env.template` shows it.

## What the ML node has to serve

The host calls the video plugin for [vLLM-Omni](https://docs.vllm.ai/projects/vllm-omni/en/latest/serving/videos_api/) at the endpoint the node manager gives for the model:

| Call | Use |
| --- | --- |
| `POST /v1/videos/committed` | answers at once, with 202 or another 2xx, with `id` and `status`. Multipart form with `model`, `prompt`, `size`, `aspect_ratio`, `seconds`, `fps` and the optional fields. `aspect_ratio` is the named ratio closest to the size: MiniMax H3 requires one and still follows the size |
| `GET /v1/videos/committed/{id}` | `status` (`queued`, `in_progress`, `completed`, `failed`), `progress` 0 to 100, `error` as a text with no code when failed, and when completed `request`, the fields the video was made with, and `commitment` with its `id` and `root`; 404 for an unknown id |
| `GET /v1/videos/committed/{id}/content` | the MP4 |
| `POST /v1/videos/committed/{id}/open`, `/reveal` | one step of a finished video, for the host that checks it; `/open` answers 410 once the steps are deleted |
| `POST /v1/videos/validation` | checks one step of another host's video |

A node without the plugin answers 404 or 405, and the video fails at no cost. There is no fallback to `/v1/videos`, because a video without a commitment could never be checked. The plugin keeps the status in its store, not in one process; reports a video lost in a restart as `failed` or 404; keeps finished steps for 2 hours by default; and answers 503 at once when it cannot take an order or a check.

The host compares `request` with what it sent before it signs. The node may add only `num_outputs_per_prompt` with the value 1, and a `seed` when the owner gave none. The plugin removes its records by itself.

The node is locked for the order only, so the node manager's default lock is enough.

## How another host checks a video

A validator first reads the video's record. It votes invalid when the finish claims other tokens than the video costs, claims any for a video that was not made, or stored something that is no video record. This spends no [validation credit](./validation-credits.md).

Then it checks one step of the generation on its own ML node, with `POST /v1/videos/validation` of the same plugin:

1. It compares `request` in the record with the signed prompt. Another step count, size or seed makes the video a false one.
2. It takes the random value that picks the step from the owner's signature on the diff with the finish, so the executor could not know it when it signed.
3. It gives its ML node a one-time address on itself, `<DEVSHARD_ML_CALLBACK_URL>/devshard/<version>/video-relay/<token>`. The ML node asks there for the step, and the host passes the question to the executor's host over their signed connection (`PayloadService.OpenVideo`).
4. The ML node computes the step again and answers `valid` or not, by the limits for the model in `cmd/devshardd/video/limits.go`.

| Result | What follows |
| --- | --- |
| valid | a valid vote |
| not valid | logged as `a video failed its check, and no vote follows`. The constant `isInvalidVideoVoted` in `cmd/devshardd/app.go` turns it into an invalid vote; see [below](#before-an-invalid-check-counts) |
| the executor does not open it | an invalid vote with the reason `video_not_opened` |
| anything else | no vote and no miss. The running host does not try this video again by itself; after a restart, or through a stale lease, it can be checked once more |

An opening that fails is judged as a missing text payload: a silent or failing executor, a dropped session, a message broken off, or an ML node that no longer has a video made less than 110 minutes ago. It gives no vote when the cause is this host's own (its chain query, its connection, its ML node, a message cut off by time), when the executor says the random value is another one, when the executor has not seen its own finish yet, or when the video is older than 110 minutes, of unknown age because the executor restarted while it was being made, unknown to it, or its ML node has deleted the steps (the plugin keeps them for 2 hours by default). "Anything else" includes an ML node without the plugin, a model without limits and a check that took over 30 minutes. A check that no ML node took is tried again later, and so is one for which the host could not read its diffs.

- **On demand.** The escrow's owner can ask a host to validate a video ([inference-lifecycle.md](./inference-lifecycle.md#on-demand-validation)), and the validation is the same as a sampled one. Without a vote the host answers `CANNOT_VALIDATE`, and the owner asks the next one. An on-demand validation that ends so does not replace the host's own sampled validation, which still runs once.
- **Address.** Without `DEVSHARD_ML_CALLBACK_URL` a host checks no videos and says so once when it starts. It then does not compare `request` with the signed prompt either, only the tokens the finish claims. The host process listens on loopback only, so the address is the one of its versiond, and the ML node must be able to reach it. Each replica needs its own address, because a token is known only to the process that made it. `docker-compose.yml` sets `http://versiond:8080`; `versiond2` and further replicas have none and check no videos until you give them one. ML nodes stay closed to the outside.
- **Relay.** A token is 32 random bytes and allows one opening and one reveal for one video and one random value, while the check runs. Anything else gets 404. The relay waits up to 5 minutes for an executor that has not seen its own finish yet.
- **Executor.** It opens only its own finished videos, only for members of the escrow's group, one call at a time each and about 20 a minute, and only with the right random value. An opening has at most 512 MiB, and no host collects it in memory.
- **Load.** One process checks one video at a time: the next drawn check waits, and a request for another video is answered `NO_CREDIT`. Text validation goes on.

### Before an invalid check counts

`isInvalidVideoVoted` stays off until all of these hold:

- Runs on real GPUs show that honest videos pass with the limits in `limits.go`, on the same and on other GPU types.
- A checking node that runs out of memory is told apart. The plugin answers `valid: false` for it today, as for a false video, so an honest executor would get an invalid vote.
- Every step of an honest video passes on every supported GPU type, or the random value no longer depends on the owner alone: the owner can sign the diff with the finish again until the value picks the step with the smallest margin.
- Every ML node uses the same steps and guidance when the client leaves them out, or the host always sends both: today the node's defaults apply, and two honest nodes with different ones disagree.
- It is decided what a finished video without a commitment costs: today it gets no verdict, so this check could only turn against a host that takes part.
- The plugin's reasons are sorted into the executor's fault and "cannot tell": today every `valid: false` counts as a false video, even when the reason lies with the checking node.

## What nobody checks

- **The file.** Nothing proves that the MP4 shows what the ML node computed. The owner sees it, no host does. The video is still no secret from the group: every member, not only the hosts picked to check it, can read the signed request with its seed and open the latents of the picked step, and so can compute the video again.
- **The other steps.** One check sees one step, so a host that skips one step of 40 is caught about once in 40 checks.
- **A claim of age.** A host that answers that its video is too old gets no vote, whether or not that is true.
