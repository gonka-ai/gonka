# Proposal: Limit a model's share of weight at epoch formation

## Goal / Problem

Gonka should be able to add a lightweight model without letting it dominate network weight. A large supply of inexpensive hardware can create this risk even when every host submits valid proofs.

Dynamic coefficients adjust incentives as compute shifts between models. The existing group cap limits growth relative to the previous epoch. Neither sets a maximum share of the new epoch.

## Proposal

Governance can set one optional limit per model across all hosts. If a host runs several models, count only the contribution of the limited model.

At epoch formation, a 15% limit applies separately to three totals.

- Aggregate PoC weight after dynamic coefficients and group caps.
- Real weight after collateral and individual host caps.
- Trusted weight after the previous epoch's confirmation cap, recovery and individual host caps.

For example, a model contributes 150 of 1,000 PoC units. If other hosts lose weight and the trusted total falls to 500, the same 150 units would represent 30%. The chain must apply the limit again.

The compute target remains independent of the limit. The limit does not cap rewards.

### Simulation

In a two-model simulation, 200 GPUs could switch between models. We added 2,000 GPUs that could run only the lightweight model. Its compute target was 15% and its relative difficulty was 0.10.

| Model limit | PoC share before | PoC share after |
|---|---:|---:|
| None | 13.71% | 84.86% |
| 15% | 13.71% | 15.00% |
| 8% | 8.00% | 8.00% |

The 15% limit preserved the original share. The 8% limit reduced it even before the extra GPUs joined. The simulation covers only aggregate PoC weight.

## Implementation

Freeze `max_weight_share_bps` at PoC start. A value of 1,500 means 15%. Omit the field or set it to 0 or 10,000 to disable the limit. Keep the initial model unrestricted and require positive `v_min` when limits apply.

### How the chain scales weight

At each stage, calculate the total weight `B` of unrestricted models alone. If `B = 0`, keep the allocation only if it already meets all limits.

If any PoC share exceeds its limit, give each limited model a budget of `floor(B * q / (1 - q))`. With 340 unrestricted units and a limit of `q = 0.15`, the model can contribute 60 of 400 units.

For real and trusted weight, use `q - q^2/4` in place of `q`. This reserve accounts for hosts that run several models and reach a host cap. With the same 340 unrestricted units, the budget is 57.

Apply one scale per model across all hosts. Later stages can reduce the scale but cannot increase it. Confirmation reuses the coefficient and real weight scale for each model. Further reductions to trusted weight do not change confirmation.

The calculation evaluates at most three allocations per stage. If adding limited models reduces any host's weight below its unrestricted allocation, use only unrestricted models.

### Recovery

If fresh PoC cannot produce positive real and trusted weight, retry once with eligible measurements from the previous epoch and apply the same limits. If both attempts fail, the chain can halt; it does not retry without limits. A model with a 15% limit cannot form an epoch alone.

While the proposed params retain any limit, `MsgUpdateParams` checks changes to the limits, model list, `v_min`, `w_threshold`, or initial model. Once there is an effective epoch, at least one governance-approved uncapped model must qualify based on its proven PoC nodes and the live members' effective confirmed weights in that epoch. The check does not block unrelated updates or removal of all future limits. Changes to future limits do not alter limits already frozen for the upcoming epoch.

This is a check at proposal execution, not a guarantee of later formation. Hosts can leave, lose confirmed weight, or stop proving the uncapped model after the check. If no uncapped model then qualifies, the chain can still halt.

The chain applies limits only at epoch formation. Membership changes and staking filters can raise a model's share of validator power above its limit. Host removal, exclusion and guardian rules stay the same.

### Model deletion

- Remove the model from PoC parameters before deleting it from the registry. One proposal can do both.
- If any weight limit applies at PoC start, keep all models in the frozen configuration registered until the new epoch takes effect.
