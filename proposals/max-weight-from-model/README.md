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

Spread the initial host adjustments for collateral, trust and individual power proportionally across its models. Then recheck both ceilings. If a model cut requires another host reduction, deduct that excess from the affected work first.

If no positive allocation fits the current host count, remove the work with the tightest binding model limit and recount the remaining hosts.

At settlement, count delegation fees first. Split each host's direct RewardCoins by its credited model weights. Apply each model's remaining budget. Send any excess to governance with the existing undistributed rewards.

### Epoch fallback

Freeze the percentages at PoC start. Keep the initial model uncapped. A limit that cuts no weight must preserve existing zero-trust recovery.

If fresh PoC results cannot form an epoch, retry with eligible participants and measurements from the previous epoch. Apply the new epoch's limits to this retry.

If the retry also fails, try the same participants once without the new model limits. All existing eligibility, group, collateral and trust rules still apply. Never reinstate excluded hosts.

If this succeeds, suspend the model limits for that epoch only, including RewardCoins. A sole eligible model can then contribute 100% of the weight. Record the exception and retry the configured limits at the next regular PoC.
