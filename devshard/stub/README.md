# stub

Fake inference and validation engines for tests: fixed results, per-inference overrides for varying token counts, an engine that always fails, and an echo mode that returns the body the host received so a test can read back what the gateway normalised. The stub stores no responses, so there is never one to recover.

`echoedRequestBody` puts the prompt into the message content because that is the response field which survives the fold to the client.
