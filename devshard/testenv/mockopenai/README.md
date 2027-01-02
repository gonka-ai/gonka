# mock-openai

An OpenAI-compatible ML node for testenv with deterministic replies and runtime fault injection (`POST /testenv/fault`).

How faults, delays and logprobs behave, and why, is in [testenv constraints](../../docs/testenv.md#mock-openai-and-mock-heights).

## Prefix cache

The prefix cache (`prefixcache.go`) models a vLLM-style automatic prefix cache for one host; the zero `PrefixCacheConfig` turns it off. The environment variables that configure it are in [the testenv README](../README.md#gateway-affinity-on-mock-hosts-native-no-docker).

- It is an LRU of prompt blocks chained by their prefix hash, so a block is a hit only when every block before it is.
- A token is four bytes of the rendered conversation, like `promptTokenEstimate`. A later turn's rendering starts with an earlier turn's prompt plus its reply, which is what makes turns of one conversation share a prefix.
- `lookup` answers how many leading prompt tokens are resident, then stores the prompt and reply blocks.
- `store` touches blocks deepest first, so a prefix outlives its tail under eviction.
- An execution is a streamed request that is not a validation replay. It reports its cached prompt tokens in the response header, counts them in the stats and pays the prefill cost for the uncached tokens, added to the first-token delay.
- A validation replay, and any request that is not streamed, is handled as a replay and only warms the cache: it is counted as a replay, not in the token stats, and pays no prefill. With `IgnoreReplays` it does not touch the cache and gets no header.
- The request log (`RequestLog`) gets one JSON line per execution: a conversation fingerprint, the message count and the cache result. The fingerprint names a conversation by its first message, the part every turn of it repeats.
