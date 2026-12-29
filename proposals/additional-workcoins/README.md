# Proposal: Additional work coins for DevShard hosts

## Goal / Problem

Contracts can collect fees for auctions, subscriptions, or other services. They need a common way to share these funds with DevShard hosts without tracking each host's work.

## Proposal

Add a funding primitive to mainnet. Any CosmWasm contract or account can use it to fund a pool for one model, one DevShard protocol version, and one epoch.

The sender chooses the pool and the amount. Mainnet calculates each host's share from signed settlements. A host that earned 40% of the execution cost across all matching settled escrows earns 40% of the pool, subject to rounding. The usual escrow payments and refunds stay the same.

**Only escrows opened and settled in epoch E before account settlement earn additional work coins for E.** Funding closes at the same time. An escrow that settles later still earns its usual payment. This first version excludes late settlements so that the chain can calculate each share once.

### Example with three escrows

An auction contract funds the pool for model M, protocol v6, epoch 42 with 1,000 ngonka. Brokers open three escrows for model M in epoch 42.

```text
Escrow   Hosts   Settlement       Execution cost (ngonka)
------   -----   --------------   -----------------------
1        A, B    Epoch 42, v6     A = 30    B = 20
2        A, B    Epoch 42, v6     A = 10    B = 40
3        A, C    Still open    Unknown
```

At account settlement, mainnet has signed costs only for escrows 1 and 2. Their total is 100 ngonka. If escrow 3 settles in epoch 43, the shares below stay the same.

```text
Pool of 1,000 ngonka            Gross additional payment
    |
    +-- Host A    (30 + 10) / 100  -->  400 ngonka
    +-- Host B    (20 + 40) / 100  -->  600 ngonka
    +-- Host C            0 / 100  -->    0 ngonka
```

If escrow 3 never settles, hosts A and C can still receive a fallback payment. That payment is based on slots. It gives neither host additional weight in the pool.

## Implementation

### Fund the pool

```text
MsgFundAdditionalWorkCoins(sender, model_id, protocol_version, epoch, amount)
```

Use the current effective epoch, an active model with a validation group, and an explicitly approved protocol version. The amount must be positive. Start funding in the first full epoch after activation. The chain cannot recover costs from settlements before activation.

The sender is the required signer. A contract emits the protobuf message through `CosmosMsg::Any` and sets `sender` to its own address. No contract-specific registration is required.

Mainnet transfers the amount in ngonka from the sender to the inference module and credits the pool in one transaction. Contributions from different senders to the same pool add up.

### Record work at settlement

Mainnet gets the model, creation epoch, and slot owners from the escrow. It gets the protocol version and each slot's execution cost (`Cost`) from the signed settlement.

For each settlement that credits the current epoch balance, add each slot's `Cost` to its owner's weight in the matching pool. Count each settlement once, even if it arrives before the first contribution.

Use `Cost` before the work coin burn. Exclude shared fees and payments for unsettled escrows. DevShard deducts invalidated executions but can credit pending requests at finalization. Thus, `Cost` is an estimate of work.

### Split the pool

Sum the host weights in the pool. If the total is zero, pay no host. Otherwise, calculate each host's gross payment in whole ngonka.

```text
gross payment = floor(pool funds * host weight / total weight)
```

A future protocol can use a different measure of work. Mainnet must be able to derive the weight from the signed settlement. The funding message and the formula stay the same.

### Pay the hosts

At account settlement, add each active host's gross shares across pools. Apply the work coin burn rate once to that sum. Add the net amount to the host's regular WorkCoins. The host uses the existing payment path. No additional claim is required.

The chain sends rounding residue, shares without an eligible recipient, and pools with no work to governance. It removes the pool records in the same transaction.

If the chain cannot distribute the pools, it logs the error and continues regular settlement. It rolls back all payments, burns, and governance transfers from those pools.

If additional payments or regular settlement fail, the chain closes funding and keeps the pool records for recovery by a chain upgrade. It does not retry the payments in the next epoch.

### Verify the calculation

Run `python3 proposals/additional-workcoins/verify.py` with the z3-solver package installed. The check covers the integer share formula and its arithmetic bounds. It assumes unique host weights and a correct total. Keeper tests cover settlement, rollback, and transfers.
