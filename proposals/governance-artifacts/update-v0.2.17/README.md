# Upgrade Proposal: v0.2.17

> **Not final.** The final MLNode image and the in-place MLNode update will land on this branch before the on-chain proposal. No new features. This document will be updated with them.

The v0.2.17 upgrade adds decode-based Proof of Compute as a trial, prices contract and IBC transactions, hardens BLS key generation, fixes validation, nonce numbering, and bridge completion, and brings in the December 2026 security fixes for CometBFT, the Cosmos SDK, and CosmWasm. Each section links to the pull request that has the details.

## Decode PoC

Proof of Compute measures a prefill forward pass. A host can tune for that pass while serving chat more slowly. Decode PoC measures the path chat uses: a 256-token prompt followed by 256 decode steps through the normal engine.

This upgrade does not switch PoC to decode. Regular PoC and reward weights stay on prefill. The first Confirmation PoC of each epoch runs decode as a trial: the chain records commits and votes and does not cut weight.

Decode parameters installed at the upgrade:

| Model | Coefficient range | Relative difficulty | Distance | Target share |
| --- | --- | --- | --- | --- |
| MiniMax M2.7 | Fixed at 0.3024 | 1 | 0.0395 | 33.34% |
| DeepSeek V4 Flash 0731 | 0.2012461916454 – 0.672672 | 1.925925925925 | 0.027 | 33.33% |
| GLM 5.3 Flash | 0.810962376237 – 1.9118046315786 | 5.473684210526 | 0.017 | 33.33% |

Details: [docs/gonka_poc_decode.md](https://github.com/gonka-ai/gonka/blob/upgrade-v0.2.17/docs/gonka_poc_decode.md). [#1871](https://github.com/gonka-ai/gonka/pull/1871) by @vbgd0, from [#1743](https://github.com/gonka-ai/gonka/pull/1743). GLM presets: [#2138](https://github.com/gonka-ai/gonka/pull/2138) by @vbgd0.

## Decode PoC rollout

1. **This proposal.** Hosts vote on v0.2.17.
2. **Upgrade to v0.2.17.** Weights stay on prefill. Decode runs as a trial in the first Confirmation PoC of each epoch.
3. **Proposal to enforce decode PoC.** A separate governance proposal sets `poc_scheme` to decode.
4. **Supported MLNode only.** From then on, PoC runs only on an MLNode image with decode support.

- Latest MLNode: `ghcr.io/gonka-ai/mlnode:4.0.0-sigma5`, or `4.0.0-sigma5-cu12` for an NVIDIA driver older than 580.
- In-place MLNode update: [to be finalized before proposal]
- To check decode compatibility, run this from the repository root against an MLNode that already serves the model and is not serving the network:

  ```bash
  python3 mlnode/packages/benchmarks/scripts/poc_validation/validate.py \
    --mlnode-url http://<mlnode-host>:8080 --model <model-id> \
    --scheme decode --skip-download --skip-deploy
  ```

  References are included for MiniMax-M2.7, DeepSeek-V4-Flash-0731, and GLM-5.3-Flash.

## Nonce numbering

*Released earlier in v0.2.16-post2.*

The API numbered nonces across every node on a host, while porosity is checked per model. A model served by one node next to many nodes on another model could fail porosity. Nonces are now numbered per model and mapped back to node ids, so weights are unchanged. [#2196](https://github.com/gonka-ai/gonka/pull/2196) by @GLiberman, from [#1978](https://github.com/gonka-ai/gonka/pull/1978).

## Validation admission

Epoch validation had no bound on how much one participant could submit, and a second spelling of an account could be stored as another identity.

- Validation rows and batch size are capped (256 rows per participant and model, 128 validations per message), and addresses are stored in canonical form. [#2072](https://github.com/gonka-ai/gonka/pull/2072)
- A validation is stored only from a signer that has voting power for that model in the stage snapshot. Each new store-commit key costs 100,000 gas (0.0001 GNK). [#2148](https://github.com/gonka-ai/gonka/pull/2148)
- `min_epoch_acceptance_weight` becomes a governance parameter, set to 1, the value the chain already uses. [#2207](https://github.com/gonka-ai/gonka/pull/2207)
- Two epoch-formation rules change: the preserved-node cap uses one median node weight per participant, and a validator with no active participant gets power 0 unless guardian protection raises it. [#2072](https://github.com/gonka-ai/gonka/pull/2072)

All by @GLiberman.

## Contract and IBC fees

Contract and IBC transactions paid no fee and could declare any gas limit. The upgrade enables these fee groups:

| Fee group | Minimum gas price | Gas limit per transaction and per block |
| --- | ---: | ---: |
| `wasm` | 1,000 ngonka per gas | 10,000,000 |
| `ibc` | 1,000 ngonka per gas | 10,000,000 |
| `onboarding` | 1 ngonka per gas | none |
| `devshard` | 1 ngonka per gas | none |

A contract call costs about 0.3 to 0.6 GNK, and an IBC relay about 0.36 GNK. **IBC relayer operators must raise the Gonka gas price to at least 1,000 ngonka before the upgrade height**, or every relay transaction is rejected.

Messages that skipped the fee checks are closed: a contract cannot send network-duty messages, x/group proposals are disabled, and the interchain account host accepts only `MsgSend`, `MsgTransfer`, and `MsgExecuteContract`. `MsgSettleDevshardEscrow` moves to the `devshard` fee group.

[#2073](https://github.com/gonka-ai/gonka/pull/2073) and [#2218](https://github.com/gonka-ai/gonka/pull/2218) by @GLiberman.

## Registration

Unfunded registration is retired: `MsgSubmitNewUnfundedParticipant` returns `ErrDeprecated` and `POST /v1/participants` answers `410 Gone`. A funded account registers with `MsgSubmitNewParticipant`, which pays a one-time 500,000 gas surcharge. [#2073](https://github.com/gonka-ai/gonka/pull/2073), [#2148](https://github.com/gonka-ai/gonka/pull/2148) by @GLiberman.

## BLS key generation

A dealer could cancel other dealers' contributions to the group key, and a zero share could make an honest verifier's whole submission revert. Both were used against the DKG of mainnet epoch 462.

- Every dealer commitment needs a proof of knowledge, and zero shares are rejected.
- A verifier's complaints are kept when one dealer is broken.
- The DKG quorum becomes a parameter, written as 1/2, the same as today.
- A participant gets 3 dealer-part and 3 verification-vector attempts per epoch.
- The group key validation signature declares enough gas for the signer that reaches the threshold ([#2384](https://github.com/gonka-ai/gonka/pull/2384)).

The API builds the new proofs, so a host's API container has to run v0.2.17 before the first DKG after the upgrade. [#2336](https://github.com/gonka-ai/gonka/pull/2336) by @GLiberman.

These are partial fixes from the ongoing audit, not the final BLS resolution. More changes are expected in later upgrades.

## Bridge

**Inbound completion.** An inbound record needs a majority of the weight stored when the epoch formed, and that total never goes down. In epoch 418, removals after failed Confirmation PoC left the live group short of that majority, and two WGNK burns (4,000 and 1,000 GNK) stayed pending. Completion is now counted against members still in the group, with a floor of one third of the epoch-start weight. [#1958](https://github.com/gonka-ai/gonka/pull/1958) by @cyberdelamain.

At the upgrade, pending records that are not trusted are voided: those of epochs 462 and 463, burned during the 2026-11-18 bridge incident, and those of epoch 312, which carry invalid receipts. A voided record pays nothing and accepts no further votes. It stays on chain and can still be queried. The upgrade then re-checks the 8 records left pending before the incident, in epochs 319, 418 and 461 (6,048.59 GNK), which complete under the new count. The full list of records is in [#2405](https://github.com/gonka-ai/gonka/pull/2405) by @GLiberman.

**No incident token distribution is included in this upgrade.** Distribution related to the 2026-11-18 incident will be handled in separate proposals.

**Mnemonic key link.** A mnemonic wallet derives different keys for Ethereum and Gonka, so it could not claim bridge credits sent to the Gonka address of its Ethereum key. `MsgRegisterBridgeKeyLink` lets the Gonka account claim them. [#2096](https://github.com/gonka-ai/gonka/pull/2096), [#2114](https://github.com/gonka-ai/gonka/pull/2114) by @GLiberman.

These are partial fixes from the ongoing audit, not the final bridge resolution. More changes are expected in later upgrades.

## Security fixes

v0.2.16-post4 and v0.2.16-post5 were patch releases distributed to hosts ahead of this upgrade. v0.2.17 includes all of their fixes, built from public sources, together with the CometBFT, Cosmos SDK and CosmWasm security releases of December 5, 2026. Hosts do not need to be on post4 or post5 to take this upgrade.

- **CometBFT** `gonka-ai/cometbft v0.38.27-gonka.1`: upstream v0.38.27, where the block time median needs a strict majority of voting power ([GHSA-xhmq-g59g-c4cv](https://github.com/cometbft/cometbft/security/advisories/GHSA-xhmq-g59g-c4cv)), plus RPC limits: `tx_search` is paged before results are decoded, block bytes per search page are capped, heavy requests run with a concurrency limit, and the caller's deadline is honoured.
- **Cosmos SDK** `gonka-ai/cosmos-sdk v0.53.3-ps22`: CheckTx rejects a transaction whose timeout equals the last committed height or time ([GHSA-m5cv-cwvp-25hg](https://github.com/cosmos/cosmos-sdk/security/advisories/GHSA-m5cv-cwvp-25hg)); pagination is limited; `GetTxsEvent` and `GetBlockWithTxs` are no longer served over ABCI query (gRPC and REST still serve them); `store/<name>/subspace` ABCI queries are refused.
- **wasmd v0.54.12**: from the upgrade height, contract messages with duplicate JSON keys or unpaired UTF-16 surrogates are rejected.
- **wasmvm v2.2.11** (Wasmer 7.6.0): a crafted contract can no longer stall Singlepass compilation ([GHSA-w8cf-q8hp-4933](https://github.com/wasmerio/wasmer/security/advisories/GHSA-w8cf-q8hp-4933)). The official CosmWasm library replaces the `v2.2.10-gonka.1` build; its Singlepass fixes are all in Wasmer 7.6.0.
- **API**: block hashes are read from `/header` instead of `/block`, and `KEYRING_PASSWORD` is no longer written to the log.
- `inference-chain` builds with Go 1.25.9, as wasmd v0.54.12 requires.

[#2414](https://github.com/gonka-ai/gonka/pull/2414) by @GLiberman, with commits by @zxc0zxc0zxc.

## Other Changes

- Reject a Confirmation PoC commit from a participant under a challenge opened in the same epoch. [#2206](https://github.com/gonka-ai/gonka/pull/2206) by @GLiberman.
- Waive liquidity-pool fees only for an approved swap. [#2149](https://github.com/gonka-ai/gonka/pull/2149) by @GLiberman, from [#1957](https://github.com/gonka-ai/gonka/pull/1957).
- Bound the PoC proof response at 64 MiB. [#1995](https://github.com/gonka-ai/gonka/pull/1995) by @cyberdelamain.
- Refresh a spent or expiring cold-to-warm fee allowance when the ML-ops grant is re-run. [#2021](https://github.com/gonka-ai/gonka/pull/2021) by @cyberdelamain.
- Wait for cosmovisor to stop the API after writing `upgrade-info.json`. Takes effect from the next upgrade. [#2147](https://github.com/gonka-ai/gonka/pull/2147) by @GLiberman.
- Keep the updater's Docker connection open until a rollback is answered. [#2193](https://github.com/gonka-ai/gonka/pull/2193) by @a-kuprin.
- Do not restart an MLNode that is compiling a structured-output grammar. [#2363](https://github.com/gonka-ai/gonka/pull/2363) by @vbgd0.
- Default the join MLNode image to 4.0.0-sigma5. [#2086](https://github.com/gonka-ai/gonka/pull/2086), [#2416](https://github.com/gonka-ai/gonka/pull/2416) by @vbgd0.
- Keep only the FP8 max presets for DeepSeek-V4-Flash in the join configs. [#2337](https://github.com/gonka-ai/gonka/pull/2337) by @vbgd0.
- Security fixes and dependency updates from v0.2.16-post4/post5 and the December 5 releases (see Security fixes). [#2414](https://github.com/gonka-ai/gonka/pull/2414) by @GLiberman.
- Decode PoC documentation [#2063](https://github.com/gonka-ai/gonka/pull/2063) by @vbgd0, and binomial lookup table tests [#2084](https://github.com/gonka-ai/gonka/pull/2084) by @zpoken.

## Contributors (sorted alphabetically)

- @a-kuprin
- @cyberdelamain
- @GLiberman
- @maria-mitina
- @vbgd0
- @zpoken
- @zxc0zxc0zxc

## Proposed Bounties

Total: 59,322 USDT from community-sale funds.

This is the list of bounties proposed alongside the v0.2.17 upgrade. The payout is not part of this upgrade and will be put to a separate governance vote. The bounties cover the review of HackerOne reports, the final stage of the Decode PoC project, and the security and design review of the inference chain changes.

| Bounty | GitHub | Amount (USDT) | Explanation | Address |
| --- | --- | ---: | --- | --- |
| HackerOne review and fixes | @zpoken | 25,725 | Covering the work after proposal [#113](https://gonka.gg/network/proposals/113): reviewing approximately 360 HackerOne reports from September 29 to December 7, preparing fixes, and reviewing other contributors' pull requests. | `gonka1s8zggm642e3kncy48c7vxwmeclt2wxyyd8qtdt` |
| Security audit and design review | @shd | 15,297 | Significant help in security audit and design review, and review with important issue findings of the proposals for inference chain design changes currently held in GitHub security advisories. Period: 16 September to 8 December 2026. | `gonka1p2hjjf63dqhpf5qmyaaq6u73zrzsrf3ra3qxk2` |
| Decode PoC, final stage | @axeltec-gonka | 12,000 | Final piece of the Decode PoC project (the original proposal [#1135](https://github.com/gonka-ai/gonka/issues/1135) published in April 2026) covering the vLLM port, test suite and on-chain integration by Iliya Slavutin at Axel-T @axeltec-gonka together with @vbgd0 ([#1871](https://github.com/gonka-ai/gonka/pull/1871), [#2086](https://github.com/gonka-ai/gonka/pull/2086), [#2138](https://github.com/gonka-ai/gonka/pull/2138), [#2063](https://github.com/gonka-ai/gonka/pull/2063)). Previous parts of this project executed by Axel-T and kaitaku.ai were covered in earlier proposals. | `gonka1yhdhp4vwsvdsplv4acksntx0zxh8saueq6lj9m` |
| Decode PoC validation and review | @fedor-konovalenko (MIL team) | 4,800 | Independent validation of decode PoC thresholds and cross-hardware noise (A100 vs H100) on four models, with reproducible scripts and raw artifacts; a seven-point review of the inference validation method on [vllm#119](https://github.com/gonka-ai/vllm/pull/119#issuecomment-7283225732) (structural-token budget, entropy dependence, prefill-side substitutions, MoE pruning, accumulation across inferences, validator honesty, undefined request parameters); and advisory input on devshard v6.1. | `gonka1m96zrcwsw0wrzw20mxala4gp8r6lju2ewtjd62` |
| Upgrade and HackerOne review | @x0152 | 1,000 | Targeted review of individual pull requests on the v0.2.17 branch during release preparation, and review of HackerOne reports. | `gonka18enyz7h6hh5zjveee5wnhkhrcexamfz0zdxxqe` |
| QA | @ismail-akh | 500 | Tested v0.2.17 host onboarding and IBC transfers between Gonka and Injective testnets, identified issues, and improved onboarding documentation. | `gonka1r7le8nxnfppauu7ysxcnry8ycg69hvkdhp442p` |
