# Proposal: Additional work coins for DevShard hosts

## Goal / Problem

Contracts can collect fees for auctions, subscriptions, or other services. They need a common way to share these funds with DevShard hosts without tracking each host's work.

## Proposal

Add a funding primitive to mainnet. Any CosmWasm contract or account can use it to fund a pool for one model, one DevShard protocol version, and one epoch.

The sender chooses the pool and the amount. Mainnet calculates each host's share from signed settlements. A host that earned 40% of the execution cost across all matching settled escrows earns 40% of the pool, subject to rounding. The usual escrow payments and refunds stay the same.

### Example: Two of three escrows settle

An auction contract funds the pool for model M, protocol v6, epoch 42 with 1,000 ngonka. Brokers open three escrows for model M in epoch 42. They have until the end of epoch 43 to settle them.

```text
Escrow   Hosts   Settlement       Execution cost (ngonka)
------   -----   --------------   -----------------------
1        A, B    Epoch 42, v6     A = 30    B = 20
2        A, B    Epoch 43, v6     A = 10    B = 40
3        A, C    Never settled    Unknown
```

Escrow 2 counts toward epoch 42 because it opened in that epoch. Mainnet has no signed execution costs for escrow 3. Only escrows 1 and 2 contribute to the total cost of 100 ngonka.

```text
Pool of 1,000 ngonka            Gross additional payment
    |
    +-- Host A    (30 + 10) / 100  -->  400 ngonka
    +-- Host B    (20 + 40) / 100  -->  600 ngonka
    +-- Host C            0 / 100  -->    0 ngonka
```

Hosts A and C can still receive a fallback payment from escrow 3. That payment is based on slots. It gives neither host additional weight in the pool.

## Implementation

### Fund the pool

```text
MsgFundAdditionalWorkCoins(sender, model_id, protocol_version, epoch, amount)
```

The sender is the required signer. A contract emits the protobuf message through `CosmosMsg::Any` and sets `sender` to its own address. No contract-specific registration is required.

Mainnet transfers the amount in ngonka from the sender to the inference module and credits the pool in one transaction. Contributions from different senders to the same pool add up.

### Record work at settlement

Mainnet gets the model, creation epoch, and slot owners from the escrow. It gets the protocol version and each slot's execution cost (`Cost`) from the signed settlement.

For each accepted settlement, add each slot's `Cost` to its owner's weight in the matching pool. Count each settlement once, even if it arrives before the first contribution.

Use `Cost` before the work coin burn. Exclude shared fees and payments for unsettled escrows. DevShard deducts invalidated executions but can credit pending requests at finalization. Thus, `Cost` is an estimate of work.

### Split the pool

Sum the host weights in the pool. If the total is zero, pay no host. Otherwise, calculate each host's gross payment in whole ngonka.

```text
gross payment = floor(pool funds * host weight / total weight)
```

A future protocol can use a different measure of work. Mainnet must be able to derive the weight from the signed settlement. The funding message and the formula stay the same.

### Open decisions

Escrows from epoch E can settle through epoch E+1. The design must specify when funding ends and payments start. It must also specify whether to burn part of each payment and how to handle undistributed funds.
