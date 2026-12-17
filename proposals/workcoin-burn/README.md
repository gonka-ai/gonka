# Burn rate for work coins

## Motivation

Introduce a burn rate for work coins. This rate specifies the percentage of each participant's gross payment that the chain burns.

## Gross payment

The DevShard settlement specifies the inference cost for each slot and the total fees for the escrow. The chain divides the fees equally among the slots. It distributes any remainder one ngonka per slot.

The payment for each slot is its recorded inference cost plus its share of the fees.

For an unsettled escrow, the chain divides the escrow amount equally among the slots during pruning. The division remainder stays in the inference module account.

In both cases, the chain adds the payments for all slots that belong to the same participant. This sum is the participant's gross payment for the escrow.

## Burn calculation

Governance sets the burn rate between 0% and 100%. The initial rate is 0%.

The chain uses the rate in effect at settlement or pruning. It calculates the following amounts for each participant in whole ngonka.

```text
burn amount = floor(gross payment * burn rate)
net payment = gross payment - burn amount
```

The chain burns the sum of the burn amounts once per escrow. It then credits each participant's balance or pays the net amount directly to the recipient.

The burn does not change the developer's refund.
