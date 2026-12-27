# Upgrade Proposal: v0.2.18

[Gonka v0.2.18](https://github.com/gonka-ai/gonka/pull/2495) updates the Cosmos stack and adds the on-chain primitives for Devshard v7. It introduces new ways to fund work coin payments. Governance can set a work coin burn rate and limit each model's share of consensus weight.

## What hosts need to know

- Cosmovisor updates the chain and API binaries automatically. Hosts using the standard deployment do not need to rebuild their containers.
- After the upgrade, include a fee when voting. A vote with `--gas-prices 1ngonka --gas 2000000` costs 0.002 GNK.
- If you use a custom proxy, make sure it sets `X-Real-IP` to the client's IP address. The bundled proxy already does this.
- If your MLNode image is older than `4.0.0-sigma5`, upgrade to that image. For NVIDIA drivers older than 580, use `4.0.0-sigma5-cu12`.

## Cosmos stack upgrade

Gonka upgrades Cosmos SDK, CometBFT, ibc-go and CosmWasm together. The chain migrates existing state, including IBC channels, automatically at the upgrade height. [#2496](https://github.com/gonka-ai/gonka/pull/2496), [#2506](https://github.com/gonka-ai/gonka/pull/2506)

> **Note:** Some IBC tokens cannot leave Gonka after this upgrade. ibc-go v11 reads each leading `name/id` pair of the original denomination as a hop when `id` has the format of a client or channel ID, such as `07-tendermint-0`, `channel-1` or `pool-1`. It cannot send or refund the token if:
>
> - nothing is left after the pairs, as in `foo/07-tendermint-0`, `lp/pool-1` or `foo/client-1/bar/client-2`, or
> - one of the pairs is not a valid port and channel, as in `ab/pool-1/uatom` (a channel ID has at least 8 characters).
>
> The upgrade removes the stored trace of such a token and keeps the balances. Before the upgrade height, send the token back and wait until the transfer completes. Do not send such a token to Gonka after the upgrade: v0.2.18 accepts a denomination that is a single pair but cannot send it back, and it rejects the others. On 2026-12-27, mainnet stored no trace that the upgrade removes.

### API changes for explorers, wallets and indexers

| v0.2.17 | v0.2.18 |
| --- | --- |
| `/ibc/apps/transfer/v1/denom_traces` | `/ibc/apps/transfer/v1/denoms` |
| `/ibc/apps/transfer/v1/denom_traces/{hash}` | `/ibc/apps/transfer/v1/denoms/{hash}` |
| `/ibc/apps/transfer/v1/denoms/{denom}/total_escrow` | `/ibc/apps/transfer/v1/total_escrow/{denom}` |
| `/cosmwasm/wasm/v1/contract/build_address` | `/cosmwasm/wasm/v1/build_address` |
| `denom` in the `ibc_transfer` event is `ibc/{hash}` | `denom` is the full path, such as `transfer/channel-0/uusdc` |
| `denomination_trace` event with `trace_hash` | `denomination` event with `denom_hash`; its `denom` is JSON |
| `packet_data` and `packet_ack` in IBC packet events | `packet_data_hex` and `packet_ack_hex`, which v0.2.17 also emits |
| `refund_receiver`, `refund_denom` and `refund_amount` in the `timeout` event | `receiver` and `refund_tokens` (JSON) |

The `denoms` endpoints return `base` and a list of `trace` hops instead of `base_denom` and `path`. The `/cosmos/nft`, `/cosmos/params` and `/ibc/apps/fee` endpoints and the IBC channel upgrade queries are removed.

## On-chain primitives for Devshard v7

[Devshard v7](https://github.com/gonka-ai/gonka/pull/2092) needs the chain to track which keys a host authorized, how much work each host received and how to settle payments. The gateway and host binaries ship separately.

The chain records when hosts grant and revoke warm keys. This lets a verifier check whether a key was valid when the host signed a message, even after the host rotates the key.

For v7 escrows, the chain charges a creation fee plus a fee for each inference assigned to a host. Earlier protocol versions keep their existing fee rules.

The chain now stores each model's validation thresholds for seeded sampling.

## Work coin burn rate

Governance can set the [burn rate](https://github.com/gonka-ai/gonka/pull/2539) for work coin payments.

The chain applies the rate to each host's gross payment when it settles or prunes an escrow. The rate does not affect the developer's refund.

> **Note:** Work coin burning is inactive by default. The rate starts at 0% and stays there until governance raises it.

## Additional funding for work coins

[Additional funding](https://github.com/gonka-ai/gonka/pull/2540) provides a common way to pay hosts across different inference payment models. Brokers and smart contracts can collect fees on their own terms and fund a shared pool without tracking each host's work themselves.

Each pool covers one model and one Devshard protocol version for one epoch. The chain divides the pool in proportion to the execution costs recorded in signed settlements. Hosts receive their share with their regular work coins, without a separate claim.

Only escrows opened and settled in the same epoch before account settlement count toward the pool. Escrows settled later still earn their regular payments.

> **Note:** Additional funding for work coins must be activated separately.

## Consensus weight limits per model

A lightweight model can account for most of the network's weight if enough hosts run it. Dynamic coefficients adjust incentives as compute shifts between models. Governance can now also [set a maximum share of consensus weight for each model](https://github.com/gonka-ai/gonka/pull/2541).

The limit applies across all hosts serving the model. When an epoch forms, the chain checks the model's share of Proof of Compute (PoC) weight, real weight after collateral adjustments and trusted weight after confirmation. For hosts running several models, only the limited model's contribution is scaled down.

Existing models start without limits. The limits do not cap rewards or guarantee a fixed share of voting power throughout the epoch.

## Prefix-aware request scheduling

When a request includes prompt prefix hashes, the API compares MLNodes with similar loads. It prefers the node that previously processed the longest matching prefix. If the prefix is still cached, vLLM can reuse it and return the first token sooner.

A session key can also help keep requests from the same conversation on one node. [#2250](https://github.com/gonka-ai/gonka/pull/2250)

> **Note:** The local scheduler supports prefix-based routing. Routing across hosts must be enabled in Devshard.

## Other changes

- [Governance transactions](https://github.com/gonka-ai/gonka/pull/2526) cost 1 ngonka per unit of declared gas. This applies to proposals, deposits, votes and cancellations. Executing a passed proposal incurs no second fee.
- Only registered participants can submit network-duty transactions without fees. [#2567](https://github.com/gonka-ai/gonka/pull/2567)
- Hosts can [increase the depth of a PoC commitment tree](https://github.com/gonka-ai/gonka/pull/2537) as they generate more artifacts. Proofs for earlier commitments remain valid at their original depth.
- [Late PoC commitments](https://github.com/gonka-ai/gonka/pull/2476) can no longer displace newer ones in the final blocks before the exchange deadline.
- The API caches frequently requested chain data to reduce load on the chain node. [#2525](https://github.com/gonka-ai/gonka/pull/2525)
- [MLNode](https://github.com/gonka-ai/gonka/pull/2547) enables prompt token details by default so hosts can see how many prompt tokens vLLM served from cache.
- The [release workflow](https://github.com/gonka-ai/gonka/pull/2437) now builds and signs container images with Cosign.

## Testing

[WIP] The upgrade from v0.2.17 to v0.2.18 was tested.

## Contributors (sorted alphabetically)

- @a-kuprin
- @Alias1177
- @gafrustam
- @GLiberman
- @gmorgachev
- @kaileido
- @pavel-millcreek
- @ppdevart-a11y
- @qdanik
- @redstartechno
- @snevolin
- @tesselworksHQ
- @vbgd0
- @zpoken
- @zxc0zxc0zxc
