# Gateway protocol library

The rules in `devshard/gatewayprotocol`: what the gateway, `devshard/cmd/gateway`, must build the same way for a host, a verifier or the chain to accept it. Each package's README says what it owns; this document gives the edge cases and what a change must not break.

## What is protocol

A rule belongs in the tree when a host, a verifier or the chain would reject, pay differently or judge differently a result built another way. Everything else is gateway-local and stays in the gateway: locking, memory ownership, panic recovery, HTTP, logging, metrics, and choices no other party can tell apart, such as a byte layout the chain decodes to the same message, a prompt literal or how the gateway reacts to an error.

A protocol change is made in the tree, once, with a test that pins the bytes or the decision. A gateway change that needs a rule to behave differently changes the rule or argues that it is local and moves it out.

## Boundary

The layer table (which package may import what) is in the [tree README](../gatewayprotocol/README.md#layers). The tree lives inside the `devshard` module: it needs `devshard/state`, `types`, `host` and `user`, and the gateway needs the tree, so a second `go.mod` would form a `replace` cycle. The tree holds no runtime: no `sync`, `net/http`, `os`, logging or metrics.

Only `devshard/cmd/gateway/...` and the tree may import it; hosts never link it. `gatewayprotocol/guard_test.go` checks both directions: every directory with production Go files has a row in the layer table and a `README.md`, each import is in its row, and every production file of the `devshard` module that imports the tree is under an allowed importer. The guard does not see a host binary that imports a gateway package, so check that with this, run from `devshard`, which must print nothing:

```
go list -deps ./cmd/devshardd ./cmd/devshard-host | grep gatewayprotocol
```

Tests: `TestTreePackagesImportOnlyTheirLayer`, `TestOnlyTheGatewayImportsTheTree`.

## Chat frame schedule

`chatframe.Schedule` returns the join and sign-every a host applies to one inference's chat frames. It calls `types.NormalizeChatFrameSchedule`, the fill-and-clamp the session config and the host transport use, and the constants in `vocabulary.go` alias those of `devshard/types`, so a host that never imports this package applies the same numbers. An `Unset` field takes the default, join is clamped to its cap, and sign-every to 11–4096: 11 is the fewest content tokens that keep a window of the shortest events inside the verifier's 512-byte cadence.

The gateway builds the schedule once, when it commits the nonce, from the frozen session; client request headers are ignored, and a request with chat frames disabled carries no schedule. Whether frames are enabled, the signed message, the event-hash chain and the content-token classifier belong to the host transport and [`sseclass`](./sse-event-token-classification.md).

Tests: `TestScheduleFillsDefaultsAndClamps`.

## Probe budget

`probe.MaxTokens` is `state.MinReservationTokens`, the smallest output reservation the state machine accepts in a `MsgStartInference` and the executor accepts in a payload. A burned nonce stays pending and is paid its whole reservation at settlement, so every token past the floor is paid for nothing.

`probe.Params` also declares the prompt's byte length as the input length: the state machine reserves the cost of both numbers, and the executor refuses a payload whose input length is not the prompt's byte length or whose prompt asks for more than `MaxTokens`. The prompt literal stays in the gateway, since a host accepts any prompt that parses and asks for no more than `MaxTokens`. The gateway uses it for the warm-up probe and the ghost burn.

Tests: `TestParamsKeepTheBudgetTheCallSitesUsed`.

## Settlement message and file

`settlement.Message`, `HostStat` and `SlotSignature` hold the decoded settle payload; the signer supplies the settler address. `HostStat` includes `Validated`, `Finished` and `Assigned`, which the runtime includes in the host-stats hash. `NewFile` writes the JSON file that `inferenced tx inference settle-devshard-escrow` reads: the escrow id as a decimal string, bytes as standard base64, the state-root-and-protocol-version string under `version`, list order preserved, and the counters after `cost` omitted when zero.

Tests: `TestTheSettlementFileIsByteIdenticalToTheGoldenEncoding`, `TestTheChainCommandReadsEveryFieldOfTheSettlementFile`, `TestAnEmptySettlementFileKeepsItsListsAsArraysAndOmitsZeroCounters`.

## Settlement root and list order

`Root` is `state.ComputeHostStatsHash` over the payload's host stats, then `state.ComputeStateRootFromRestHash` in `types.PhaseSettlement` with the payload's rest hash, fees and version. It hashes the host stats exactly as given and never filters, so a caller gets the root of the map it passed. `PresentStats` returns a copy without nil entries; `HostStatsBySlot` expects none.

The chain recomputes the root over the host stats the transaction carries, so the gateway drops nil entries first and takes the root, the host stats and the signatures of that one copy. A change that filters in one place and not another produces a root the chain rejects.

`HostStatsBySlot` and `SignaturesBySlot` list in ascending slot order. The order of host stats is protocol: the chain gives every entry its share of the fees and hands the remainder of fees over slot count one coin per entry in list order, so a fixed order makes the same payload pay the same validators each time. The order of signatures changes nothing on chain (each is checked alone, duplicates are refused and votes counted); they are sorted too so that one payload always yields one message.

Tests: `TestRootMatchesTheFixedVector`, `TestPresentStatsDropsNilEntries`, `TestHostStatsBySlotListsAscendingSlots`, `TestSignaturesBySlotListsAscendingSlots`.

## Choosing signatures

`ChooseSignatures(source, nonce, slotCount)` (`*user.Session` is a `SignatureSource`) posts the session's re-checked set (`SettlementSignatures`) when the re-check passes. When it errors, it posts every signature held at the nonce (`SignaturesAt`) if they cover the chain's quorum, more than two thirds of the slots, and reports the error in `Shortfall`; below quorum it returns an error wrapping the shortfall and the settle posts nothing.

Why a failed re-check still settles:

- The chain counts one vote per slot signature and accepts a slot's signature by its address or any key that address has granted, looked up when the settle runs.
- Every held signature was checked when it arrived and is stored under every slot of its validator. A failed re-check does not prove that the chain will refuse the signature: a read-only session without a resolver cannot resolve warm keys at all.
- Any re-check error takes the same path, a missing local root for the nonce included, since the chain recomputes the root from the message.

Do not turn the held path into a refusal, and do not post below quorum. Collecting signatures and narrating the shortfall stay in the gateway.

Tests: `TestChooseSignaturesPostsTheHeldSetOnlyAtTheChainQuorum`, `TestQuorumIsMoreThanTwoThirdsOfTheSlots`.

## Settle message on the wire

`settlementwire.Marshal(settler, message)` maps the message onto the generated `MsgSettleDevshardEscrow`, whose host-stats entry encodes `Validated`, `Finished` and `Assigned` as fields 7, 8 and 11 and omits zero counters. A zero written or omitted decodes to the same message, so only the mapping is protocol here. The transaction around the message, signing and broadcasting stay in `devshard/cmd/gateway/chain`. It is the only package in the tree that imports chain types.

The goldens in `settlementwire/testdata/` are base64 bytes checked in by hand: three whole messages and three single entries. No generator writes them, so one changes only by hand and with a reason. `settle_msg_zero_scalars` is `Marshal`'s own output and not an independent encoding; `settlement_host_stats_validated_finished` was written out by hand from the field numbers.

Tests: `TestMarshalMatchesGoldens`, `TestMarshalWritesWorkCountersToTheirWireFields`, `TestMarshalWritesEveryHostStatField`.

## Miss claim or timeout vote

For a nonce left unfinished, `timeoutclaim.ClaimsMiss` is the single place that chooses: a non-empty Finish claims an error miss with the response payload, otherwise the timeout is voted with the inference payload. They are different messages that hosts judge by different checks, so do not repeat this test anywhere else.

### Which Finish a claim carries

`FinishTx` takes the Finish the host's reply carried for the nonce, otherwise the one queued in the session (`FinishSource`). A claim lands only if the record is finished when it applies, and a verifier checks the Finish against the committed response hash.

The reply's Finish matches whenever the session no longer queues it: a diff that already applied it (another host's gossip, or a compose before the gateway pinned it) empties the queue while the record is finished, and the reply's copy still lands the claim.

Tests: `TestClaimsMissHoldsExactlyForANonEmptyFinish`, `TestFinishTxTakesTheReplysFinishBeforeTheSessions`.

### Timeout vote payload

`Payload` builds the payload from the nonce's live record plus the prompt and start second it was dispatched with, and returns none when there is no live record. A verifier re-checks it field by field against its own record, the start second included, and declines a different instant. A caller that never learned the dispatch second passes `UnknownDispatchStart`, and the payload carries the record's `StartedAt`.

A nonce leaves the live records only when sealed, which happens to a closed record, or to every record once the escrow moves to settlement. A verifier that applied the seal refuses such a vote before reading any payload, and the state machine cannot apply its timeout whatever verifiers answer, so there is nothing to carry. Whether such a nonce is voted at all is the session's decision, and deadlines and waiting stay in the gateway, which posts a vote in halves (the wait, then `VoteTimeout`).

Tests: `TestPayloadOfANonceWithALiveRecordEqualsItsDispatchedPayload`, `TestPayloadOfANonceWithoutALiveRecordIsNone`, `TestPayloadUsesTheRecordStartWhenTheDispatchStartIsUnknown`.

## Error stream evidence

### Which lines are evidence

`streamevidence.DataLines` keeps a line that starts with `data:` after a trailing carriage return is trimmed and that is not a devshard envelope: a JSON object with a top-level `devshard_receipt` or `devshard_meta` key is the host's receipt or Finish tail and not part of the executor's response. Comment, event and blank lines are dropped. A line that only mentions such a key is kept. `IsDoneLine` accepts `[DONE]` after `data:` and one optional space with no further trim; a retained stream holding it is complete.

Tests: `TestDataLinesKeepOnlyDataLinesWithoutCarriageReturns`, `TestDataLinesDropEnvelopesByTheirTopLevelKey`, `TestDataLinesKeepLinesThatOnlyMentionAnEnvelopeKey`, `TestIsDoneLineRecognisesTheTerminator`.

### The claim payload

`Payload` is the JSON of `completionapi.SerializedStreamedResponse` with the evidence lines as its events. A verifier hashes these bytes and compares them with the response hash or the served hash in the Finish, so the lines kept and their serialization must not change.

Tests: `TestPayloadKeepsTheLinesVerbatimInOrder`, `TestPayloadOfAStreamThatMentionsAnEnvelopeKeyHashesAsTheHostStoredIt`, `TestPayloadOfATerminalErrorStreamMatchesTheGolden`.

### Whether a claim is attempted

`ProvesErrorMiss` is the check a verifier runs on the claim's payload (`completionapi.IsTerminalErrorResponse` in `host.VerifyErrorMiss`), and an empty payload never passes. A claim that fails it is rejected by every honest verifier, after a round that cannot succeed and in place of the timeout vote or skip the nonce would get, so the gateway claims only when it passes. It judges the payload alone: whether its `sha256` matches the Finish is the verifier's check.

### Retention stays in the gateway

The retainer and how much it holds belong to the gateway (`engine/miss_proof.go`): a verifier rehashes the whole payload, so a claim must carry the complete stream, and the bound is the gateway's memory policy. Which budget the lines are charged to, which error events count as terminal and where the claim's Finish comes from are also the gateway's.

### Fixtures

`testdata/newlineless_final_error.sse` is a copy of the terminal-error fixture in `devshard/cmd/gateway/filters/testdata/sse/` (one error event with no final newline), and the `.json` beside it is the payload, byte for byte. It changes only together with the evidence rule. The other `testdata/*.sse` files are error stream shapes: an envelope with and without `[DONE]`, an error after content, a vLLM `"object":"error"` event, `data:` without the space, and an error given as a string. The long error stream is built in code by `testutil.LongErrorStream` from the bound under test.

Tests: `TestProvesErrorMissOnlyForEvidenceThatCarriesAnError`, and in `cmd/gateway/engine` `TestAnErrorStreamIsClaimedExactlyWhenTheSharedEvidenceRuleProvesIt`.
