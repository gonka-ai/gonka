# mock-openai

An OpenAI-compatible ML node for testenv with deterministic replies and runtime fault injection (`POST /testenv/fault`).

## Faults and delays

- `latency_ms` delays only Validate (non-stream JSON or an enforced-token replay). Stream first-token delay is separate, so a lease can be held open while execution stays fast.
- TTFT and token-interval p99 settings turn the fixed delays into seeded lognormal draws around the median; the seed mixes with the request body, so a request gets the same delays on every run whatever the arrival order. Configured failure rates select requests by a hash of the body, so the same request always fails or always succeeds.
- A paused stream holds after two content tokens: a signed host forwards the first token only when the next arrives.
- The error envelope fault answers HTTP 200 SSE with an OpenAI error and `[DONE]` and no content, matching a vLLM engine failure; the SSE error message fault sends its error after a content prefix of up to four characters. An empty stream ends cleanly with no content.
- A hung request has its body drained before it is held, because `net/http` only notices a hung-up caller when the body has been read; a request queued for a worker under a capacity limit waits with its body unread.

## Replies

Text derives from model and messages and ignores stream options, so forced streaming gives the same seed as the unforced request. Logprobs carry numeric decimal token ids (the bytes of each alternative are spelled from its id, as the gateway's compressor checks), so executor and validator values compare equal. A node management endpoint satisfies dapi's contract before the node is used.
