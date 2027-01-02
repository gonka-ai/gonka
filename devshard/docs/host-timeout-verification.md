# Host timeout verification

How a verifying host decides whether to vote for a timeout or an error miss. A "yes" vote lets the user time the inference out, so every check below exists to avoid voting against an executor that did its work. Metrics for these paths are in [verify-timeout-observability.md](./verify-timeout-observability.md).

## Clocks and waiting

When the escrow's timeout clock is the stamped header time (`HeightsyncTimeoutClock`), a verifier compares its wall clock with the stamp time of the start (refusal) or confirm (execution), and may wait up to 60 seconds on a timer for the deadline. In legacy mode the wall clock against the recorded start or confirm time decides, with the same waiting window; the stamp comparison runs in shadow and never blocks the result. A challenge 60 seconds or more early gets no vote.

## One answer per inference

Each host runs one check per inference and reason at a time and holds at most 32 in flight; beyond that it answers without a vote. An accept vote is remembered and replayed to a retrying gateway; other results are not kept. The memory is host-local, dropped on restart and when the record leaves the live map.

## Evidence

A confirm or finish rejects a timeout only if it would pass every check apply runs, so that the user can actually sequence it. The same check serves the local mempool and an executor's response. Finishes for another escrow or slot are skipped first, and the number of candidates checked per scan is bounded. A rejected timeout check copies back to the user only verified transactions.

## Refused

A refused timeout needs a pending record past its deadline, no verified confirm in the mempool and a payload that matches the on-chain record, including its start time. Rejections from these local checks are final. Past the refusal proof window the executor is not contacted at all, and the verifier votes yes.

Otherwise the verifier reads the executor's applied nonce and state root and sends only the diffs after it, in pages, then the payload. The executor has 10 seconds to answer a tip read or a receipt call, and one check has a budget of 2 minutes, shorter than the gateway's own wait. The verifier votes yes when the executor does not answer, answers over the decode limit, answers with an error (storage busy included) or returns no receipt that verifies for this escrow, inference and executor. A higher tip with a matching root is challenged again from there, at most three times. Failures on the verifier's own side, such as a journal read or a deadline while reading it, are returned as errors and accept nothing.

Walking a long journal is limited per executor within a session: one walk at a time for a cold executor or a suffix over 256 nonces, while other checks wait without reading the journal. The next walk resumes where the last one stopped. Progress (a higher root-matched tip) clears that memory. After two walks in which the executor answered a catch-up page but made no progress, or once the whole journal has been sent, checks send the payload alone. Cancelled requests and walks that fail before an answer do not count.

## Execution

An execution timeout needs a started record past its deadline and no verified finish in the mempool. The verifier calls the executor once with no payload and no diffs, which signs nothing and starts nothing, and rejects only when the returned pool holds a finish that would apply. An executor that cannot be reached, or whose pool holds no such finish, means accept.

## Error miss

An error miss is decided from applied state, the finish (the local mempool's copy first, else the one in the request) and the response payload in the request, with no executor call, clock or configuration. Every failure rejects, and a verifier without the artifact does not vote.
