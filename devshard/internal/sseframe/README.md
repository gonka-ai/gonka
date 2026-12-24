# `sseframe` — the blank line that ends an SSE event

## What it owns

- `IndexEventEnd`: the first finished event in a buffer. Only `\n\n` or `\r\n\r\n` ends an event. Mixed endings do not.
- `EndsWithEvent`: the same ending, checked at the tail. A buffer of several finished events ends when its last bytes are the blank line. The gateway uses that to decide whether the next write needs a separator.

## Who calls it

The host, the gateway filters, and dispute evidence all use it, so a blank line is one predicate.

## Imports

None outside the standard library.
