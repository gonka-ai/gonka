# `modalities` — what a model takes and makes beside text

A request may carry images, video, audio and text files when its model's profile allows them, and a model may be set to generate videos, which [`videos`](../videos/README.md) then orders from its hosts. This package holds the switches and limits of one model (`Settings`), checks each file a client sends (`Settings.Accept`) and counts what a request carries (`Usage`). It knows nothing about messages or HTTP, and of the filters only their knobs' names, which `Settings.Validate` refuses a value under: [`filters`](../filters/README.md) walks a request's messages and hands each content part here, and the admin API reads and writes the settings through a model's filters. How an operator turns a kind on: [`docs/operations.md`](../docs/operations.md), "Media and text files".

| File | What it holds |
| --- | --- |
| `vocabulary.go` | the names of the modalities, the `allow` / `reject` switch, the content part types |
| `settings.go` | a model's settings and their ceilings |
| `aspect_ratio.go` | the aspect ratios a model's videos may have |
| `parts.go` | one content part: its shape, its `data:` URL, its media type |
| `files.go` | which format a file is, and what a picture must weigh |
| `image_formats.go`, `video_formats.go`, `audio_formats.go` | the form of each format |
| `text_files.go` | the text that takes the place of a file part |
| `usage.go` | what one request carries, held against the model's limits |
| `window.go` | the image limits a model's context window sets |

## Settings

Every field is a filter knob, so it has a default in `filters/presets/default.json`, a preset may change it for its models, and an operator may change it for one model.

| Setting | Knob | Default | Ceiling | Why it is per model |
| --- | --- | --- | --- | --- |
| `Images.Policy`, `Videos.Policy`, `Audio.Policy`, `Files.Policy` | `images`, `videos`, `audio`, `files` | `reject` | | only some models read a kind, and only some of their hosts are ready for it |
| `Images.MaxCount` | `images_max_count` | 600 | 999 | a host's `--limit-mm-per-prompt`; the context window usually sets a lower limit ("The context window") |
| `Images.MaxPixels` | `images_max_pixels` | 178 956 970 | 178 956 970 | the memory the model's hosts have to decode one request |
| `Images.TokensCap` | `image_tokens_cap` | 4096 | 1 048 576 | each vision model scales a large picture down to its own limit |
| `Videos.MaxCount` | `videos_max_count` | 10 | 999 | as for images |
| `Videos.TokensEstimate` | `video_tokens_estimate` | 8192 | 1 048 576 | a video's frames and dimensions are not read, so every video is counted the same |
| `Audio.MaxCount` | `audio_max_count` | 10 | 999 | as for images |
| `Audio.TokensEstimate` | `audio_tokens_estimate` | 8192 | 1 048 576 | a clip's length is not read, so every clip is counted the same |
| `Files.MaxCount` | `files_max_count` | 10 | 999 | how many files a client may put into one prompt; their size is bounded as text is |
| `VideoGeneration.Policy` | `video_generation` | `reject` | | only a video model generates videos, on hosts that run its node |
| `VideoGeneration.MaxPerHost` | `video_generation_max_per_host` | 2 | 64 | how many videos the model's nodes make at once |
| `VideoGeneration.MaxTokens` | `video_generation_max_tokens` | 500 000 | 235 929 600 | the most one video may cost; the ceiling is the largest video a host accepts |
| `VideoGeneration.Limits.Seconds` | `video_generation_min_seconds`, `video_generation_max_seconds` | 1, 120 | 1 to 120 | how long a video may be |
| `VideoGeneration.Limits.FPS` | `video_generation_min_fps`, `video_generation_max_fps` | 1, 120 | 1 to 120 | its frame rate |
| `VideoGeneration.Limits.Width` | `video_generation_min_width`, `video_generation_max_width` | 16, 4096 | 16 to 4096 | its width in pixels |
| `VideoGeneration.Limits.Height` | `video_generation_min_height`, `video_generation_max_height` | 16, 4096 | 16 to 4096 | its height in pixels |
| `VideoGeneration.AspectRatios` | `video_generation_aspect_ratios` | `[]`, any | `W:H`, parts 1 to 4096 | the shapes a video may have ("Aspect ratios") |

The counts and the pixels are limits over one whole request, every message together. `MaxFiles` is vLLM's default limit per prompt; `MaxPixels` is the limit one picture has in both vLLM (`VLLM_MAX_IMAGE_PIXELS`) and Pillow.

## Aspect ratios

Real sizes rarely match a ratio exactly: 832x480 is 1.733 and 16:9 is 1.778. A size has a ratio when the smaller of `width × ratio height` and `height × ratio width` is at least 95% of the larger one, so portrait and landscape are treated alike. The closest two of the host's six ratios differ by a factor of 1.31, so a size accepted for one of them gets the same name from the host. An empty list allows any shape.

## The context window

How many images a request may carry, and how large one may be, follow from the model's context length. The scale is Anthropic's published limits for a 200 000-token context, 100 images of at most 8000 × 8000 pixels ([vision guide](https://platform.claude.com/docs/en/build-with-claude/vision)). OpenAI's are looser: 1 500 images, and 30 000 patches of 32 × 32 pixels in one ([images guide](https://developers.openai.com/api/docs/guides/images-vision)).

| Context length | Images in a request | Pixels in one image |
| --- | --- | --- |
| 32 768 | 16 | 10 485 760 |
| 131 072 | 65 | 41 943 040 |
| 200 000 | 100 | 64 000 000 |
| 262 144 | 131 | 64 000 000 |

The count grows with the window, one image for every 2 000 tokens; the size grows up to 200 000 tokens and stops there. `images_max_count` and `images_max_pixels` hold as well, so an operator can only lower these limits for a model. A model whose context length the gateway does not know has the operator's limits alone.

The images' tokens by area alone, without the floor and the markers of "Tokens", must also fit the context beside `max_tokens`: a request past that is the same 400 `context_length_exceeded` as a text one. The estimate of a video or of audio is a flat guess, so it refuses nothing.

## Tokens

A picture is counted as one prompt token for every 28 × 28 pixels, rounded up, at least 64 and at most `image_tokens_cap`, which wins when it is lower, plus 2 tokens for the markers a model puts around it. The floor is what Qwen3-VL makes of the smallest picture: it scales anything under 256 × 256 pixels up to that size. Its bytes do not matter: the same picture weighs several times more as a PNG than as a JPEG and costs the model the same.

| Model | Pixels per token | Most tokens for one picture | Read from |
| --- | --- | --- | --- |
| Kimi-K2.6 | 28 × 28 | 4096 | `patch_size` 14, `merge_kernel_size` 2, `in_patch_limit` 16384 |
| Qwen2.5-VL | 28 × 28 | 16 384 | `patch_size` 14, `merge_size` 2, `max_pixels` 12 845 056 |
| Qwen3-VL | 32 × 32 | 16 384 | `patch_size` 16, `merge_size` 2, `size.longest_edge` 16 777 216 |

The numbers come from each model's `preprocessor_config.json` on Hugging Face. The default cap is Kimi's; set 16384 for a Qwen model. The count is an estimate: a model rounds the sides and pads them. For a model with 32 × 32 patches it is about 30% too high, so a request that nearly fills the context with images may be refused although it would fit.

A video is a flat guess, `video_tokens_estimate`.

Audio is a flat guess too, `audio_tokens_estimate`. Qwen2-Audio makes 25 tokens of a second: its `preprocessor_config.json` gives 100 frames a second and vLLM's `qwen2_audio.py` halves them twice. At that rate the default stands for five and a half minutes. The largest request holds about 220 seconds of 16 kHz mono 16-bit WAV, 5 500 tokens, or about 7 minutes of 128 kbit/s MP3, 11 000 tokens. The ceiling is the one every estimate has. No real audio model has been tried, so measure one before relying on the number.

The estimates do not set how long a host may take to its first token: a request with media waits the longest deadline the operator allows, and a host that gives no token by then and loses to another is marked unresponsive, as for text ([`docs/race.md`](../docs/race.md), "The exemption ladder").

**The estimate does not price the request.** It feeds the limiter and the ledgers; the context check reads an image's area tokens alone. The escrow still reserves one token for each byte of the body, base64 included, because a host accepts a request only when `InputLength` equals the prompt's bytes (`host/host.go`, `verifyPayloadWorkload`). A 5 MB picture so reserves about 7 million tokens for the 4096 it costs at most, and until the finish that money is held. The host is paid for the tokens it claims, up to the reserve; a claim more than three tokens above a validator's own count is voted invalid, but only a sample of the answers is validated.

The accepted formats, the 200:1 limit on a picture's sides and the pixels a byte may stand for are constants: they follow from vLLM and from how a host is paid, not from the model.

## Parts

`Accept` takes a part whose kind the model allows, checks it, and gives back a `Part` rebuilt from its known fields. Its url, or the `data` of audio, may be a mark the caller put in place of a long file: `fileOf` gives the bytes that are checked and counted, and the `Part` keeps the mark. A part of any other type, or of a kind that is off, is left for the caller's text rules, which refuse it like an unknown type.

- **Only a base64 `data:` URL.** A validator runs the request again, and a file behind a link may have changed by then; the escrow reserve is priced by the body's bytes and caps the charge, so a short link would underpay the host; and a host would fetch a client's URL from inside its own network.
- **The media type is a bare one from a fixed list.** vLLM splits the URL at its first `;`, so `image/png;charset=utf-8;base64,` is a 501 there, and it reads `video/jpeg` as a list of JPEG frames.
- **A part is rebuilt from `url`, and `detail` for an image.** Anything else is dropped: vLLM reads a `uuid` there as a media cache key, which a client must not choose.
- **Audio comes as `input_audio` alone**, with `data`, base64 without a `data:` prefix, and `format`, `wav` or `mp3`; the part is rebuilt from those two. `audio_url` is refused, so a clip has one form.

## Text files

vLLM has no file part, so a `file` part never reaches a host. `ReadTextFile` takes `{"type":"file","file":{"filename":"notes.md","file_data":"data:text/markdown;base64,..."}}` and gives back the text that stands in its place:

```text
File "notes.md":
<the file's text, unchanged>
```

- **From there on it is text.** The caller puts it in as an ordinary `text` part, so it is in no `Usage`, and the context check, the token count, the price, the prompt hash and the body limits treat it as if the client had pasted it.
- **The content decides, not the media type or the name.** A file is text when it is valid UTF-8 without NUL bytes, whatever type its URL claims. A PDF may be written in ASCII alone, so it is refused by its signature. Every binary file gets the same refusal, and an empty file has one of its own.
- **The name is the client's, so it is held to one line.** It is 1 to 255 bytes, and Go's `strconv.Quote` escapes the quotes, line breaks and control characters in it. The text itself may say anything, as pasted text may.
- **`file_id` is refused.** The gateway stores no files.

## Files

A host answers a file it cannot open with an error, after it spent a nonce on it. So the file is refused here first, as far as it can be judged without decoding it:

| Format | What is checked |
| --- | --- |
| PNG | every chunk up to `IEND` is whole and matches its checksum; one header, at least one pixel chunk |
| JPEG | before the first scan one frame header, baseline to progressive (`FFC0` to `FFC2`), and otherwise only tables, a restart interval, application segments, comments and restart markers, because Pillow reads some other markers differently and may open another size than the one checked; and an end marker after that scan starts, so a thumbnail's own end does not pass for the photo's; what follows the photo, such as a phone's motion clip, is not read |
| GIF | the trailer closes the file, and the first frame lies inside the screen |
| WebP | the RIFF length fits the file; a lossy or lossless frame opens with its signature, and an extended file holds a frame |
| MP4 | the top-level boxes fill the file, and `moov` holds a track with a video handler, which also leaves out sound, HEIC and AVIF |
| WebM | a segment with tracks and a cluster follows the EBML header; Matroska passes too |
| WAV | a `fmt ` chunk with at least one channel and 8 000 to 192 000 samples a second comes before a `data` chunk that is not empty and fits the file; the open length `0xFFFFFFFF` a streaming encoder writes there runs to the end. The RIFF length is not checked, because some recorders write the whole file's size or a placeholder there. The encoding is PCM of up to 32 bits, 32 or 64 bit float, A-law or mu-law of 8 bits, or `WAVE_FORMAT_EXTENSIBLE` with the subformat of one of them. The block alignment is the channels times the bytes of a sample; 24 bit PCM may also stand in 4 bytes, as ALSA's `arecord` writes it. MS ADPCM, IMA ADPCM, GSM and MP3 samples are accepted too, and their sample width and block alignment are not checked, because each packs samples into blocks of its own |
| MP3 | the header of an MPEG Layer III frame, with a stated bitrate, opens the file or follows its ID3v2 tag. Its frame is whole, by the length its bitrate, sample rate and padding give, and either ends the file or is followed by the header of a frame with the same version, layer and sample rate; the bitrate and the channel mode may change there. What follows the second header is not read, so a file cut off later, a tag at the end and other trailing data pass |

One header and one frame are asked for because a decoder that reads the second one opens a picture of another size than the one checked here.

**A picture must weigh what its pixels cost.** A few hundred bytes can claim a picture that takes half a gigabyte to decode, while a host is paid at most for the request's bytes. A picture may have at most 28 × 28 = 784 pixels for each byte of its file, the area one prompt token covers ("Tokens"). Photos and screenshots are far below that; a nearly blank page saved at a high resolution is not, and the refusal says to send a smaller one. One side may be at most 200 times the other, past which the Qwen vision processors raise an error.

**What is not checked.** Pixels are not decoded: that would take the gateway the memory it protects the hosts from. A file whole in form with damaged pixel data still reaches a host; its refusal costs a host on devshard v6.2.0 or later nothing ([`docs/race.md`](../docs/race.md), "Error misses"). An engine that fails on it with a `5xx` other than `502`, `503` and `504` ends in a finish at zero cost too, but its host gets an invalid result when that finish is sampled and other hosts can serve the file ([`inference-lifecycle.md`](../../../docs/inference-lifecycle.md#7-a-refused-request-finishes-at-zero-cost), section 7). An engine the file brings down leaves the nonce open, which costs its host a miss and counts towards neither its cut-off nor its ejection ([`docs/capacity.md`](../docs/capacity.md), "The participant limiter: IOCW"). A video's length, frame rate and dimensions are not read, so a small video can still be costly to decode: leave `videos` off for clients you do not trust. The same holds for audio: a WAV below 8 000 samples a second is refused because resampling inflates it, and one above 192 000, the highest rate common recorders write, is taken for a damaged header, but 7 MB of 8 kbit/s MP3 is two hours of sound, so leave `audio` off for them too.
