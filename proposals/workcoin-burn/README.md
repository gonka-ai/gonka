# Burn rate for work coins

## Motivation

Introduce a burn rate for work coins. This rate specifies the percentage of each participant's gross payment that the chain burns.

## Burn calculation

DevShard calculates the gross payment for each participant at settlement or pruning. The chain applies the burn rate to each gross payment before distribution.

Governance sets the burn rate between 0% and 100%. The initial rate is 0%.

The chain calculates each amount in whole ngonka.

```text
burn amount = floor(gross payment * burn rate)
net payment = gross payment - burn amount
```

The chain burns the sum of the burn amounts once per escrow. It then credits each participant's balance or pays the net amount directly to the recipient.

For direct payments, if the bank blocks the selected recipient, the chain pays the participant's own address. This rule also applies at a burn rate of 0%.

The burn does not change the developer's refund.
