# `quorum` — which timeout votes can pass

A timeout is applied only when the accept weight of the voters is strictly above the nonce's vote threshold, and every slot of the executor's validator address is left out of the voters (`user/session.go`, the timeout vote collection; `state/machine.go`, `applyTimeout`). That threshold is `StateMachine.VoteThresholdFor(nonce)`. On a v6 session it is the escrow's vote threshold as is, so a nonce whose executor address holds `groupSize − threshold` slots or more has fewer voters than it needs. From v7 it is measured over the slots that can vote (`types.ExecutorVoteThreshold`), and only an executor that holds every slot leaves no voters. No round of votes can apply the timeout of such a nonce, and the record is charged in full at settlement whatever the gateway does.

`Voteable` is that arithmetic and nothing else. It counts by validator address, the key the voter dedup uses, not by participant label, and it reads the escrow's own group and the nonce's threshold, so it is recomputed per escrow and never cached per host.

The engine reports such a nonce as `skipped` with the reason `unvoteable` and does not register it. A session open does not hand an unvoteable `Started` record to the schedule. Neither drops a vote that could pass.
