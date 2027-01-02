# sessionload

Drives multi-turn conversations through a gateway: each turn resends the whole conversation, so the prompt grows and a host's prefix cache can pay off.

- One run holds `Config.Sessions` conversations at once. Each ends after `Config.Turns` turns and a fresh one starts until `Config.Duration` is over. `Run` returns every turn of every conversation once the duration is over and the turns in flight have finished.
- The first conversations are staggered over half a conversation's length, so a run does not open with every session cold at once.
- Each conversation seeds its own generator from the run seed, slot and round, so a scenario replays the same prompts whatever the timing.
- A turn is retried on 429 and 5xx up to `MaxRetries`; a turn that ends in an error ends its conversation. The time to first token is the first non-empty content delta, measured from the turn's first send.
- A turn the run ended on while it waited to retry carries the error `CancelledAtRunEnd`: it is neither a served turn nor a failure of the system under test.
