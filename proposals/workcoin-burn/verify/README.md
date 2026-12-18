# Work coin verification

Run `python3 proposals/workcoin-burn/verify/check.py` from the repository root.
Install Go, Python 3 and the Z3 shared library first. The command fails if Z3
finds a counterexample, returns an unknown result or skips a check.

- `extract.go` reads the Go syntax tree for `CalculateWorkCoinsDistribution`.
  It checks the rate and amount guards, the division precondition and one
  iteration of the payment loop. The induction starts with zero totals.
- `verification.smt2` checks rounding, integer bounds and conservation.
- `devshard.smt2` checks allocation and at most one distribution per escrow.

Only `extract.go` reads the Go implementation. The two SMT files check hand-written
models. They do not prove that the Go code implements those models.

The checks assume the Go contracts for unsigned arithmetic, `math/bits` and
map iteration. The escrow model assumes unique IDs, serial execution and
atomic commits. If the chain cannot read, pay or remove an escrow during
pruning, it discards the burn and transfers. It retains the escrow and
removes its pruning index entry. Recovery requires a separate repair.

The extractor supports only the current calculation. Review its translation
after changes to the function. The models do not verify the SDK, bank state,
storage, gas use or network availability.
