# `timeoutclaim` — claim a miss or vote a timeout

## What it owns

- `ClaimsMiss`: the choice between an error-miss claim and a timeout vote, made only here.
- `FinishTx`: the Finish an error-miss claim carries.
- `Payload`: the inference payload a timeout vote carries.

Rules and edge cases: [miss claim or timeout vote](../../docs/gateway-protocol-library.md#miss-claim-or-timeout-vote).

## What it does not own

Whether a payload proves the error (`streamevidence.ProvesErrorMiss`), whether a nonce with no live record is voted at all, deadlines and the wait before a vote.

## Imports

`devshard/host` and `devshard/types`.
