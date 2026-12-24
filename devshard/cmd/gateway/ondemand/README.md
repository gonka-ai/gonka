# ondemand

An answer that somebody knows to be broken can be validated on demand: another host replays it, and a negative result opens the validation vote that a sampled validation opens. This package decides which host is asked, repeats the call, and keeps what came of it. Only the operator can ask for it, by escrow and nonce ([`docs/operations.md`](../docs/operations.md), "On-demand validation"). The host's side is in [`devshard/docs/inference-lifecycle.md`](../../../docs/inference-lifecycle.md), "On-demand validation".

The setting `on_demand_validation_enabled` only decides whether [`api/`](../api/) accepts a `POST`. The service runs in every gateway, so a validation that was started is followed to its end after the switch is turned off. With nothing to follow, a step holds no session and calls no host.

## Flow

`Request` stores a row and returns. Everything else happens in a step, which runs every 30 seconds and works from the stored rows alone, so a restart goes on where the last step ended.

1. The step holds the escrow's session and lets `user.Session.CollectVerdicts` bring every host up to date, read the mempools and sequence the validations and votes for the answers being validated, "valid" ones too. A quiet escrow has no other traffic that would do it. The finish of its newest answer is the exception: the session sends it only after `DEVSHARD_QUIET_SETTLE_DELAY`, 5 minutes by default, and until then the validation stays `waiting` and no host is asked. A nonce is spent only for a verdict that the state machine would count now (`state.StateMachine.VerdictCounts`), so a forged or repeated one in a mempool costs nothing.
2. The record in the state decides first. A verdict ends the validation, whoever produced the vote.
3. Without a verdict the asked host gets the same call again. "Taken" is a promise of an attempt, not a result: the host answers `already_validated` while it works, `cannot_validate` when it ended without a verdict, and the next host is asked. A repeated call is free of the host's quota, and a video and a text are followed the same way; only the wait for a verdict differs. The validations of one escrow advance side by side, 8 at a time, so a host that is slow to reply does not hold back the others.
4. The deadline is the end of the execution timeout plus the seal grace, counted from the answer's confirmation, or from its start when the confirmation is dated before it. Past it the validation ends as it stands.

The gateway names the escrow and the nonce, and the host finds out from the stored request what it validates. A generated video is validated by the tokens it claims and by one of its steps ([`devshard/docs/video-generation.md`](../../../docs/video-generation.md), "How another host checks a video"). A false claim gets an invalid vote. Any other failure is only logged in this version, so the validation goes on to the next host and ends `no_host_could_validate` unless another host confirms the video.

## Which host is asked

The order is `host.OnDemandSlotOwners`, the list the hosts compute their quota from: every other address's first slot, from the executor's first slot on, then the second slots. A host whose places are used up answers `quota`, and the next one is asked in the same step. The gateway keeps no quota of its own: a refused call costs one round trip, and a second count would drift from the hosts'. Every address is asked at most once in a round, and the executor's never.

- A refusal and a host from before the call move on at once.
- A call without a reply within 20 seconds is repeated once in the next step, because the host may have taken the validation, and then the next host is asked. A verdict of the silent host still counts if it arrives later.
- A host that took the validation has 10 minutes to publish a verdict, and 32 for a video, because a host gives a video's validation up to 30 minutes. The gateway knows a video by its finish, which claims output tokens and no input tokens. A text stream cut off before its usage can look the same, and then the only effect is the longer wait. After the wait the next host is asked in the same step, and a verdict of either one decides the validation. A long replay can take more than 10 minutes, so one validation may use the quota of several hosts. When no other host takes it, the validation stays open until its deadline for the hosts that did.
- The host is stored before it is called. A gateway that stops in between repeats the call instead of spending a second host's place.
- While the executor does not answer in the same step no host is asked, for at most 10 minutes from the request. The asked host has to fetch the payload from it, and an executor that is away for a moment would be called invalid for that. After the 10 minutes the next host is asked anyway, or an executor could avoid every validation by refusing to show its mempool. An honest executor that is away for longer is in the same position as with a sampled validation.
- The hosts decide whether there is still time for a validation and the vote. The first `too_late` ends the validation, unless another host took it and may still publish.
- With the escrow's default times a host starts a validation until 62 minutes after the confirmation, which a video gets before it is made, and the verdict has to arrive within 92. A video sent within an hour of its confirmation therefore has time for one full validation, and one sent in the first 29 minutes has time for a second host after a first that never delivers.
- A host validates one video at a time and answers `no_credit` while it is busy. When every host is, the validation ends `no_host_could_validate` and can be requested again.

## States

| state | meaning | reasons |
| --- | --- | --- |
| `waiting` | no verdict yet | `executor_unreachable` while no host is asked because of it |
| `valid` | a host that was asked confirmed the answer | |
| `vote_open` | a validation said "invalid"; the tallies are weights in slots | |
| `invalidated` | the vote agreed; the escrow got the price back | |
| `validated_by_vote` | the vote found the answer valid | |
| `vote_unresolved` | the escrow closed before the vote had enough weight; the executor stays paid | |
| `no_host_could_validate` | every other address refused, is too old, stayed silent or could not judge the answer, and none has a validation under way | |
| `no_result` | a host took the validation, or may have taken it because its reply never came, and the time ran out | |
| `not_validated` | no host took it before the time ran out | `too_late`, `not_finished`, `executor_unreachable`, `escrow_closed` |

`valid`, `no_host_could_validate`, `no_result` and `not_validated` are open to another request while the escrow is active, the record is live and the deadline has not passed. A later request asks no host and counts nothing: a row that exists is returned as it is, and a first request gets a row that is closed already, `not_validated` with `too_late` or the verdict the record carries. After a "valid" every host that has validated the answer is left out and the next round asks a new one; after the others, a host that took the answer is not asked again and one that refused is.

The states come from the live record and, once it is sealed, from the sealed one. When an escrow leaves the registry after finalize, `EscrowClosing` takes a last look before the session is gone, and only that look or a decided vote makes a row final. An escrow can also be drained and settled much later: until then a validation without a verdict ends at its deadline and an open vote stays `vote_open`, and the last look still corrects both. The rows live in the `on_demand_validations` table for the retention of the request ledger.

## Invalid results per executor

`devshard_gateway_on_demand_validations_invalid_total` counts a validation once, when its row first enters a vote state and a host that was asked has validated the answer. A vote that only a sampled validation opened is not counted. The gateway does not learn why the result was "invalid": the hosts count payloads that were not handed over in `devshard_validation_executor_fault_total`.
