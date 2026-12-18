# Setup report: epoch fee readiness

`GET /admin/v1/setup/report` returns HTTP 200 with the report, including when
`feegrant_allowance` is `FAIL` or `UNAVAILABLE`. A failed check makes the report's
`overall_status` `FAIL`. Reports remain cached for one minute.

The fee check validates the cold-to-warm grant when the signer differs from the
cold account. A missing or expired grant fails even when epoch fees are disabled.
A cold signer does not need a grant to itself.

When the epoch fee group's price is positive, the check also compares the usable
cold balance with the one-epoch fee budget. It uses `FeePayerSpendable` to query spendable
`ngonka`, capped by the remaining allowance for a warm signer. An unlimited grant
does not cap the balance. Vesting funds and the warm account's balance do not
count. Failed spendable queries are not replaced by total bank balances.

- Zero usable balance fails while epoch fees are enabled.
- A known budget greater than the usable balance fails. Equality passes.
- A positive balance with an unknown budget does not fail for insufficient funds.
  The check's message explains that one-epoch coverage could not be determined.
- Query or decoding errors produce `UNAVAILABLE`.
- For a warm signer, a failure names the side that limits usable funds. When the
  remaining fee allowance is below the cold balance, the message names the
  allowance, and the cold balance as well if it is also short. Otherwise it names
  the cold balance, and the allowance is only known to cover at least that much.
  For a low or expiring BasicAllowance, rerun `grant-ml-ops-permissions`.
  The command preserves larger or unlimited limits and later or absent expiry
  dates. Review custom limits and non-basic allowances manually.
- A failure keeps the allowance check's "expiring soon" warning in the message.

As in `GET /admin/v1/epoch-fee-budget` with no overrides, the check estimates
the cost of repeating the most expensive participant's workload from the
latest stage. It uses the highest count per distinct model and includes the
static cost of each new model key. A participant serving more models can
therefore cost more even with fewer operations. This network-wide estimate
can exceed a smaller node's own needs.

Missing observations leave both input sources unknown. A nonzero per-count
rate requires a count and a nonzero new-key cost requires a model count.
When both rates are zero the estimate can still be known. Supplying either
`count` or `serving_models` on the budget endpoint disables inference for
both. Each explicit zero is a known value.

When available, `details` includes `denom`, `spendable_balance`, `budget_balance`,
`budget_known`, `count`, `count_source`, `serving_models`, `serving_models_source`,
`spendable_covers_budget`, and
`limited_by` (`cold_balance` or `fee_allowance`). For a warm signer it also
includes `cold_spendable_balance`, the cold balance before the allowance cap.
`spendable_covers_budget: false` alone is not a failure when `budget_known` is
false. These fields provide a diagnostic estimate. Actual fees can vary.
