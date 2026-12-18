"""Run from any directory with Python 3, Go, and libz3 installed."""
import ctypes as c
import ctypes.util
from pathlib import Path
import subprocess

here = Path(__file__).resolve().parent
z3 = c.CDLL(ctypes.util.find_library("z3") or "libz3.so")
ptr = c.c_void_p
z3.Z3_mk_config.restype = ptr
z3.Z3_mk_context.argtypes = [ptr]
z3.Z3_mk_context.restype = ptr
z3.Z3_eval_smtlib2_string.argtypes = [ptr, c.c_char_p]
z3.Z3_eval_smtlib2_string.restype = c.c_char_p


def check(name, model, count):
    ctx = z3.Z3_mk_context(z3.Z3_mk_config())
    results = z3.Z3_eval_smtlib2_string(ctx, model).decode().split()
    if results != ["unsat"] * count:
        raise SystemExit(f"{name} failed: {results}")
    print(f"{name}: {count} checks passed")


source = subprocess.check_output(
    ["go", "run", str(here / "extract.go")], cwd=here.parents[2]
)
check("Go arithmetic", source, 4)
check("Distribution", (here.parent / "verification.smt2").read_bytes(), 3)
check("DevShard", (here.parent / "devshard.smt2").read_bytes(), 2)
