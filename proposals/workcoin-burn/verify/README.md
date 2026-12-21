# Work coin verification

Run `python3 proposals/workcoin-burn/verify/check.py` from the repository root.
Install Go, Python 3 and the Z3 shared library first. The command fails if Z3
finds a counterexample, returns an unknown result or skips a check.

- `extract.go` reads the Go syntax tree for `CalculateWorkCoinsDistribution`.
  It checks the rate and amount guards, the division precondition and one
  iteration of the payment loop. The induction starts with zero totals.
  It also checks the overflow guards in `checkedAdd` and `checkedAddInt64`.
  The signed helper requires the credit to fit in `int64` before conversion.
- `verification.smt2` checks rounding, integer bounds and conservation.
- `devshard.smt2` checks allocation and at most one distribution per escrow.

Only `extract.go` reads the Go implementation. The two SMT files check hand-written
models. They do not prove that the Go code implements those models.

The checks assume the Go contracts for unsigned arithmetic, `math/bits` and
map iteration. The escrow model assumes unique IDs, serial execution and
atomic commits. If the chain cannot read, pay or remove an escrow during
pruning, it discards the burn and transfers. It retains the escrow and
removes its pruning index entry. Recovery requires a separate repair.

The extractor supports only the current calculations. Review its translation
after changes to these functions. The models do not verify the SDK, bank state,
storage, gas use or network availability.

## Checked addition

Use `checkedAdd` for unsigned sums and `checkedAddInt64` for unsigned credits
to signed balances throughout the keeper. Check the overflow flag before
you change state.

This change covers `CoinBalance`, `EarnedCoins` and `TotalBurned`.
Apply the helpers to fees, subsidies and refunds in a separate change.
First define how each caller handles overflow. A subsidy accounting error
can cancel settlement for the entire epoch.
