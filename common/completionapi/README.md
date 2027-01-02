# completionapi

Parsing and rewriting of chat completion requests and responses, shared by dapi, the devshard hosts and the gateway.

## The modified request

`ModifyRequestBody` returns the rewritten body as `NewBody` and the same document as `RequestMap`. `RequestMap` equals `json.Unmarshal` of `NewBody` into a map, so a caller that reads fields does not decode `NewBody` again; treat it as read-only. To keep that equality, the ints this package writes at the top level of the map (`seed`, `n`, `top_logprobs`, the token limits) are turned into the `float64` a decode of the body gives (`normalizeNumbers`).
