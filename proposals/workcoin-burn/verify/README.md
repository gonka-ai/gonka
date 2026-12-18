# Work coin verification

Run `python3 proposals/workcoin-burn/verify/check.py` from the repository root.
Install Go, Python 3 and the Z3 shared library first. The command fails if Z3
finds a counterexample, returns an unknown result or skips a check.

- `extract.go` reads the Go syntax tree for `CalculateWorkCoinsDistribution`.
  It checks the rate and amount guards, the division precondition and one
  iteration of the payment loop. The induction starts with zero totals.
- `verification.smt2` checks rounding, integer bounds and conservation.
- `devshard.smt2` checks allocation, one distribution per escrow and progress
  through a fixed batch range. It checks that failed payments remain eligible
  for retry and that cleanup preserves their recipient schedules.

The checks assume the Go contracts for unsigned arithmetic, `math/bits` and
map iteration. The escrow model assumes unique IDs, serial execution, atomic
commits and a finite scan range. Progress means each scan finishes. A payment
can still fail on every retry.

The extractor supports only the current calculation. Review its translation
after changes to the function. The models do not verify the SDK, bank state,
storage, gas use or network availability.
