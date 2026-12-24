"""Check the proportional split and reject a deliberately rounded-up share."""
from pathlib import Path

from z3 import Ints, Solver, sat, unsat

source = (Path(__file__).resolve().parents[2] / "inference-chain/x/inference/keeper/msg_server_fund_additional_work_coins.go").read_text()
if "share := funds.Mul(row.Value).Quo(total).Uint64()" not in source:
    raise RuntimeError("Recheck the Go share expression before using this model")

funds, weight, total, paid, counted = Ints("funds weight total paid counted")
bounds = [0 <= funds, funds < 2**63, 0 < weight, weight <= total, total < 2**96]


def check(expected, *conditions):
    solver = Solver()
    solver.add(*bounds, *conditions)
    result = solver.check()
    if result != expected:
        raise RuntimeError(f"Expected {expected}, got {result}")


# Each escrow has uint64 cost. At most uint32 escrows contribute per epoch.
check(unsat, funds * weight >= 2**256)
share = funds * weight / total
check(unsat, share > funds)
check(unsat, share * total > funds * weight)
check(unsat, (share + 1) * total <= funds * weight)

# Inductive step. A skipped host contributes zero. At counted == total,
# the invariant implies paid <= funds for any number of hosts.
part, prior_limit, next_limit = Ints("part prior_limit next_limit")
check(unsat, paid <= prior_limit, part <= next_limit - prior_limit,
      paid + part > next_limit)
check(unsat, paid * total <= funds * counted, counted <= total, paid > funds)
check(sat, weight == total, share + 1 > funds)
print("Share bounds and conservation passed. Overpayment mutant detected.")
