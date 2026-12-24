# `videos` — videos a host generates

A client asks for a video, a host generates it over minutes, and the client fetches the file. This package spends one nonce on one host for each video, follows it to its end and hands the file over. It is not a chat: there is no stream, no second attempt and no race, and the outcome says nothing about how the host answers chats.

| File | What it holds |
| --- | --- |
| `request.go` | the client's request: its fields, their limits, the price, and the body a host gets |
| `service.go` | `Service`: taking an order, the limit per host, restart, shutdown, deletion |
| `make.go` | one video from its nonce to its end |
| `hosts.go` | `Hosts`: a host's own video API, called as the escrow's owner |
| `vocabulary.go` | the names of a host's record in its answer to a nonce and of its video API's paths and header |

The routes are in [`api/videos.go`](../api/videos.go), the records in [`store/videos.go`](../store/videos.go), and the statuses and failure reasons a client reads in [`store/vocabulary.go`](../store/vocabulary.go). How to turn video generation on: [`docs/operations.md`](../docs/operations.md), "Video generation".

## What a client may ask

`ParseRequest` reads the body strictly: a field it does not know is a 400, so nothing a host would not understand costs a nonce. Of a repeated field the last one counts, and the host gets a body written anew from what was read. A body over 64 KiB is a 413.

| Field | Values | Default |
| --- | --- | --- |
| `model` | a model with video generation on; at most 256 letters, digits and `._-/`, and a refusal of any other name does not repeat it | required |
| `prompt` | text | required |
| `negative_prompt` | text | none |
| `size` | `<width>x<height>`, each side 16 to 4096 | `1280x720` |
| `seconds` | 1 to 120, a number or the same number as text, which is how OpenAI's clients send it | 4 |
| `fps` | 1 to 120 | 24 |
| `num_inference_steps` | 3 to 100 | the model's |
| `guidance_scale` | 0 to 20 | the model's |
| `seed` | an integer from −9007199254740991 to 9007199254740991 (2^53 − 1), because a larger one loses digits in the canonical prompt | the model's |

These are the host's own bounds. A model's `video_generation_min_*`, `video_generation_max_*` and `video_generation_aspect_ratios` filters narrow the size, length, frame rate and shape, and an order outside them is a 400 before a nonce is spent ([`modalities/README.md`](../modalities/README.md), "Settings"). When the node refuses a value the filters let through, the video fails as `request_refused` with the host's words and costs nothing.

**The price** is `width × height × fps × seconds / 1024` tokens, rounded up, at the price per token the escrow was created with. 1280 × 720 for 4 seconds at 24 fps is 86 400 tokens. The host counts the same way, and `max_tokens` in the nonce carries the number, so the escrow reserves the price before the work starts and one more token for each byte of the request, which the finish gives back. A video that was not made costs nothing, except when the gateway restarts before a host has acknowledged the order, or the escrow closes before the order is sent: that nonce is paid in full.

## How a video is made

1. `Create` returns the caller's video of the same request if one is being made ("The same order again"). Otherwise it checks that a host has room, has the scheduler commit a nonce on one that does, saves the record and answers the client with status `queued`.
2. `exchange` sends the nonce, whether or not the client is still there, because an unsent nonce is paid in full. It leaves 5 seconds after the receipt: the host works on without the connection.
3. Until the escrow has the host's valid receipt, the same nonce goes to the same host again every 5 seconds: a send may be lost on the way, and only a receipt the escrow accepted counts, not that the host answered. When the nonce's refusal falls due, about 65 seconds after the order, the gateway votes once. The video fails only when that vote refunded the nonce; otherwise the group knows of the host's work, and the video is followed.
4. `follow` asks the host for the status every 5 seconds and stores what changed. A client's `GET` reads the store and not the host, except for the words of a refused request ("The file").
5. When the host is done and the escrow is not settled yet, the same nonce is sent again: the host answers with its stored record and its finish, which closes the nonce at its price or at zero. The record repeats the prompt, so an exchange keeps up to 2 MiB of the answer; a longer one is not read, and the video ends as one whose finish cannot be fetched.

| What happens | How it ends |
| --- | --- |
| no valid receipt until the refusal is due | `failed`, `host_unavailable`, once the refusal vote gave the escrow its money back |
| the refusal vote does not pass | followed as below: the host may be out of the gateway's reach alone |
| the host refuses or cannot make it | `failed` with the reason, at no cost |
| the host restarts midway | the host goes on with the video by itself |
| the host goes silent | polled until it has been silent for 10 minutes, then `failed`, `host_unavailable`; the sweep of overdue nonces votes on it as on any other |
| the host says the video is made, and its finish cannot be fetched for 10 minutes | what the host said last holds: `completed`, with the file |
| the escrow is settled before the finish is fetched | the nonce is not sent again and is paid in full however the video ends; the host's `completed` or `failed` ends the video at the next poll; a host that no longer has the video counts as silent |

**The same order again.** What a client sees is in [`docs/operations.md`](../docs/operations.md), "Video generation". The record keeps the SHA-256 of the body for the host (`request_hash`), so a repeat is known after a restart too, whatever the client's bytes looked like, and full hosts do not refuse it. Every check before `Create` applies to a repeat as to any order, the chain's state included. All holders of the admin key are one caller.

**How many at once.** One host makes at most `video_generation_max_per_host` videos of this gateway, 2 by default. Orders are taken one at a time so that the count holds, and with every host full the client gets a 503 with `Retry-After` and no nonce is spent: the scheduler never serves a full host as the last one left (`RequestProfile.StrictExclude`). A host keeps its place taken until its video ends, a lost send's until the refusal is settled.

The limit is per host and not per caller, so one caller can take every place there is.

**What a video stays out of.** It takes no slot of the gateway's token limiter and books no tokens in its host's congestion windows (`RequestProfile.OutsideWindows`), so one video leaves room for the next and for chats; a host that is cut off, or full of chats, is still passed over. Its result reaches neither the congestion windows nor the host-health tracker, no failure quarantines a host, and nothing of it is cached. The nonce ledger files it under the terminal `video`, which the per-host findings leave out, and counts it in `generated_videos` or `failed_videos` ([`docs/accounting.md`](../docs/accounting.md), "Media").

## Restart

`Stop` gives the nonces committed last up to 2 seconds to go out, because one that is never sent is paid in full, then ends every wait and leaves the records as they are; the hosts go on. `Resume` follows them again at the next boot. The prompt is never stored, so two things are lost with it: a video whose host restarted as well cannot be sent again and fails as `interrupted`, and a nonce no host had acknowledged gets no refusal vote and is paid in full.

A finished video's finish reaches the escrow with the next answer of that host, or when the session settles.

## The file

The file stays with the host, for 24 hours, and `Content` passes it through. `Hosts` signs each call with the key of the escrow's owner, which it finds through the variable name kept in the record, so a video outlives its escrow's settlement. Calls go through the dial guard and follow no redirect.

- One byte range is passed on. A request for several gets the whole file: a host would answer it with a multipart body, which is not a video.
- A failed video has no file, so its record is deleted even when its host cannot be reached or answers 409: a host does so while it still works on a video the gateway has given up. What the host keeps of it goes with the host's retention.
- The gateway does not look into the file, and no other host does. Validators check the tokens the video claims and one step of its generation ([`devshard/docs/video-generation.md`](../../../docs/video-generation.md), "How another host checks a video"), not that the file shows what was asked for, so an unknown host can return any file.
- The host's text on a refused request may quote the prompt. It is read from the host when the client asks and never stored or logged; the log keeps the status of a refusal.
- A record is removed a week after it was ordered, when the next video is ordered.
