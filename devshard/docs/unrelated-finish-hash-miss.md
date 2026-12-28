# Bug: a Finish hash unrelated to the stream escapes the miss

An executor can return an error stream and sign a Finish whose `ResponseHash` and `ServedHash` are unrelated to those bytes. Verifiers reject the miss claim. The gateway does not then post an execution timeout. The Finish the executor signed stays the settlement, and the host is not marked missed.

This is not the dropped `[DONE]` bug. That one made an honest payload fail the same hash check because the signed sink discarded `data: [DONE]` after the error frame had already left. Forwarding a `[DONE]` that is actually in the stream closes that case. The hole here is a Finish that names some other hash on purpose.

## What the claim carries

The miss claim has two artifacts, and they are not the same statement.

- The Finish transaction. The executor signs it. Inside it are `ResponseHash` and `ServedHash`, the hashes the executor claims for this nonce.
- `responsePayload`. These are the bytes the gateway says it received. The payload is not covered by the executor's signature.

`VerifyErrorMiss` in `devshard/host/timeout.go` checks the Finish signature, then computes `sha256(responsePayload)`. The miss is accepted only when that digest equals `ResponseHash` or `ServedHash`, and the payload is a terminal error. `TestVerifyErrorMiss_HashMismatchRejects` locks the reject: a different error body must not be accepted.

A mismatch means the gateway's bytes are not the bytes the executor signed. It does not say which side lied.

- The executor can sign a hash of something other than the stream it sent. An honest payload then fails the check, and the miss does not land.
- The gateway can submit an error body the executor never sent. The Finish signature still verifies, because the executor signed the real hash. Voting yes on every mismatch would let that gateway mark a successful inference missed.

## What the gateway does

The client is answered from the stream the gateway saw. An error code of 500 is a host fault, so the gateway returns 502 with `an upstream host failed to answer the request`. That reply does not wait for a verifier.

Settlement is a separate path. An error stream that has a miss proof is posted as `SettleByMissClaim` (`TimeoutKindErrorMiss`). `ClaimsMiss` in `devshard/gatewayprotocol/timeoutclaim/claim.go` is true whenever a Finish is present, including a Finish whose hashes do not match the payload. `HandleErrorMiss` collects votes and returns as soon as they fall short. It does not continue into the ordinary timeout vote:

```go
if step.Kind == SettleByMissClaim && step.Proof != nil {
    if finishTx := timeoutclaim.FinishTx(step.Proof.finishTx, step.Nonce, s.handler); timeoutclaim.ClaimsMiss(finishTx) {
        result, err = s.handler.HandleErrorMiss(ctx, step.Nonce, finishTx, step.Proof.ResponsePayload)
        return result, false, false, err
    }
}
```

A failed error-miss post is not retried. The retry in `postTimeout` is only for a refused vote. The nonce is left as the Finish the executor signed.

The execution timeout is the other branch. It runs when there is no Finish to bind the claim to. An error stream with no Finish falls through to `SettleByVote` (`TimeoutKindExecution`), and the group can time the nonce out after the deadline. `TestAnErrorWithoutProofFallsBackToTheVote` is that path. An error stream with a Finish that names a different hash never reaches it. `TestAMissIsClaimedEvenThoughTheHostFinished` posts the miss claim even when the Finish has already been applied, and a failed claim does not unwind that Finish.

## What is logged and does not count

Chat-frame checks on the gateway can warn `chat_frame_signature_invalid` or `chat_frame_token_count` (`devshard/cmd/gateway/journal/render_race.go`). Those lines do not change the response and are not part of the miss vote. They do not mark the host missed and they do not replace the failed claim.

## Result

The executor returns an error, the client receives the 502, and the escrow still settles the nonce as the Finish. `Missed` stays 0. The gateway has no further vote to post for that nonce.
