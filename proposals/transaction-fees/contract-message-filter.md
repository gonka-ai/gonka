# Contract message filter

Code: `inference-chain/app/wasm_contract_message_filter.go`.

## Why the filter exists

`contractMessageFilter` keeps contracts from sending network-duty messages, and `Any` messages whose type governance has blocked.

The ante handler runs on the messages of a transaction. A message a contract sends is created while the contract runs and goes straight to its handler, so the ante checks on a network duty are skipped for it: the PoC period checks, the `MsgExec` grant check, and the per-epoch cap on `MsgSubmitDealerPart`. A participant could grant a contract authz for a duty message and have the contract replay it without those checks.

The blocked set is `inferencetypes.IsNetworkDuty`, the same list that exempts a message from fees. There is no second list: a message is a network duty or it is not. A contract therefore cannot claim a host's rewards either.

Fee rules also run in ante, so they do not price a message a contract sends. The filter therefore also refuses an `Any` message whose type URL starts with a prefix in `tx_admission_params.contract_blocked_msg_prefixes`. That list is a governance param, unlike the network-duty set. CosmWasm typed variants are outside the list.

A governance vote a contract sends is paid for by the `MsgExecuteContract` that carries it, at the wasm group price and not the governance price. The wasm price (1000 ngonka) is above the governance price (1 ngonka), so the vote is not underpriced. Lowering the wasm price below the governance price would change that.

## Details the code relies on

- A network-duty message reaches a contract's output only as `Any`. wasmvm decodes the older "stargate" spelling into the same field, so checking `msg.Any` covers both for the duty check and for the governed prefix list.
- A typed CosmWasm variant (`Bank`, `Staking`, `Distribution`, `Gov`, `Wasm`, `IBC`, `IBC2`) is not an `Any`. wasmd encodes the chain message after the filter, and the governed prefix list does not apply to that variant. No typed variant is a network-duty type, so the duty check stays complete.
- `NewContractMessageFilter` returns the decorator for `wasmkeeper.WithMessageHandlerDecorator`. `params` may be nil, which leaves only the network-duty check.
- The read of the governed prefix list is not gas-metered, so the gas of a contract message that passes is the same as without the filter.
- `isNetworkDuty` resolves the type URL to its registered message type and asks `IsNetworkDuty`. A type the chain does not know is not a duty; wasmd rejects it when it decodes the message.

## Why the filter bounds MsgExec

The filter runs on every message a contract sends, before wasmd encodes it, and its work is not gas-metered. To see through authz `MsgExec` it has to decode the message and check every inner message, so the size of what it decodes must be bounded by the filter itself.

The handlers behind the filter already have limits, but they apply after it:

- wasmd `EncodeAnyMsg` refuses an `Any` value over `wasmkeeper.MaxAnyMsgValueSize` (512 KB).
- The SDK unpacks the whole `Any` tree of one message on a single budget of `codectypes.MaxUnpackAnySubCalls` (100) sub-calls. The outer `MsgExec` takes one, so at most 99 messages fit in the tree, all levels together.

The filter applies the same two limits before `Unmarshal`, so it refuses only what would be refused anyway.

## What is checked, in order

`DispatchMsg` runs the checks below only when `msg.Any` is set. A typed variant is passed to wasmd without them. For each `Any` message, `rejectBlocked` does:

1. Refuse a network-duty message.
2. Refuse a message whose type URL starts with a governed blocked prefix.
3. Stop here unless the message is a `MsgExec`.
4. Refuse a `MsgExec` nested deeper than `maxFeeExecDepth`.
5. Refuse a `MsgExec` value over `MaxAnyMsgValueSize` bytes.
6. Count the entries of field 2 (`MsgExec.msgs`) on the wire, without decoding them. Refuse if the count is more than what is left of the budget, otherwise subtract it.
7. Decode the `MsgExec` and repeat from step 1 for every inner message. A `MsgExec` that cannot be decoded is refused.

The budget starts at `MaxUnpackAnySubCalls - outerExecSubCalls` for each dispatched contract message and is shared by every level of the tree.

## Why the budget is per tree, not per level

A limit of 100 messages per `MsgExec` does not bound the work. With four levels of nesting and empty `Any` leaves of two bytes each, one 512 KB value still carries about 220,000 messages, against about 262,000 with no count limit at all. Each one costs an allocation, a failed type lookup and the prefix checks. With one budget for the tree the filter never checks more than 99 inner messages.

## Differences from the handlers

- The filter counts an inner `Any` with an empty type URL; the SDK does not. Such a `MsgExec` fails later in `MsgExec.GetMessages`, so no valid message is lost.
- The wire count uses `protowire`, which is stricter than the generated `Unmarshal` on malformed input (oversized field numbers, overlong varints, mismatched groups). Every difference ends in a refusal.
- For an oversized or over-budget `MsgExec` the error a contract sees in a submessage reply is `sdk` code 18 (`ErrInvalidRequest`) from the filter, where wasmd alone returned `wasm` code 13 or 10. A contract can store that text, so the bounds must ship in the same upgrade as the filter.

## Tests

`TestContractMessageFilter_BoundsMsgExecBeforeDecode` covers a flat `MsgExec` at and over the budget, a nested tree at the budget, a nested tree where every level is under the budget and the total is over it, and a value over the size limit.
