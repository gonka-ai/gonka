# Proposal: Limit a model's share of network weight and epoch rewards

## Goal / Problem

Gonka should be able to add a lightweight model without letting it dominate network weight. A large supply of inexpensive hardware can create this risk even when every host submits valid proofs.

Dynamic coefficients reduce the incentive to add hardware once a model exceeds its compute target. Each additional proof still earns weight. The existing group cap limits growth relative to the previous epoch, so it cannot guarantee a maximum share of the current epoch.

## Proposal

Governance can set one optional percentage limit per model. Apply it across all hosts combined, including hosts that run several models. Count only the contribution of the limited model.

### Requirements

For a model with a limit of X%, enforce each of these ceilings independently.

- X% of total PoC weight after aggregation.
- X% of total participant weight after collateral and power adjustments.
- X% of total trusted weight at epoch formation, after all trust adjustments.
- X% of the fixed epoch reward in RewardCoins, including payments for accepting delegations for that model. Exclude WorkCoins.

For example, with a 15% limit and a fixed epoch reward of 1,000 coins, hosts can earn at most 150 coins from the model in total. If they receive 20 coins for accepting delegations on that model, at most 130 remain for direct hosting. Rewards from other models are independent.

### What the simulation shows

In a [two-model simulation](sim.go), 200 GPUs could switch between models. We then added 2,000 GPUs that could run only the lightweight model. Its compute target was 15% and its relative difficulty was 0.10.

| Limit on the lightweight model | PoC weight share before the surge | PoC weight share during the surge |
|---|---:|---:|
| None | 13.71% | 84.86% |
| 15% | 13.71% | 15.00% |
| 8% | 8.00% | 8.00% |

The 15% limit preserved the original allocation and contained the surge. The 8% limit discouraged participation even before the surge. The model attracted only 8.87% of compute despite reaching its maximum coefficient.

This simulation tests only the PoC limit with synthetic hardware. It excludes existing group caps, trust adjustments and reward settlement.

## Implementation

Keep dynamic coefficients unchanged. Apply the limits together after existing group caps. Reduce each affected model's contributions proportionally.

Track each model's contribution through participant adjustments and reapply the limits to each new total. For example, 150 of 1,000 PoC units can become 150 of 500 trusted units if other hosts lose weight. That would give the model 30% of trusted weight despite a 15% PoC limit.

At settlement, count each payment once against the model that earned it. Apply the reward limit after delegation transfers. Send any excess to governance with the existing undistributed rewards.

### Choosing a model

Before committing a GPU, a host must be able to compare models using a native chain query. Given the GPU's estimated nonces per minute for each model, show the expected credited weight and RewardCoins per epoch after limits. Use the same network snapshot for all options and include the host's proposed allocation. Show when a limit reduces the estimate. Exclude WorkCoins.

Preserve the existing coefficient and participant reward queries. With limits disabled, reward estimates must match today's results for the same inputs. With limits enabled, estimates must use the same rules as settlement.

### To resolve before implementation: epoch fallback

If only a capped model remains, any positive allocation gives it 100% of the weight. Temporarily lifting the limit would let that model control the network precisely when other capacity disappears.

The preferred approach is to keep the limit and fall back to the last valid weights of eligible validators. Keep at least one base model uncapped so it can support the network on its own.

The [existing fallback](../../inference-chain/x/inference/module/epoch_fallback.go) recalculates weights for surviving validators. It does not restore their previous weights. We still need to define how to keep producing blocks if no eligible base model remains and the previous weights cannot satisfy the limits.
