; Run with z3 verify.smt2. Expected results: unsat, unsat, unsat, sat.
; Integer model of the cap calculation. Go tests separately check rounding
; and the solver against exhaustive allocations for small inputs.
(set-logic QF_NIA)
(declare-const b Int)
(declare-const other Int)
(declare-const credited Int)
(declare-const total Int)
(assert (and (<= 0 other) (<= 0 credited) (< 0 b) (< b 10000)))
(assert (= total (+ other credited)))
; The shortcut used in Total cannot discard a feasible allocation.
(push)
(assert (<= (* 10000 credited) (* b total)))
(assert (> (* total (- 10000 b)) (* 10000 other)))
(check-sat)
(pop)
; The proportional budget satisfies the post-reduction ceiling.
(push)
(assert (<= (* credited (- 10000 b)) (* b other)))
(assert (> (* 10000 credited) (* b total)))
(check-sat)
(pop)
; Fee and direct budgets cannot jointly exceed the model ceiling.
(declare-const fees Int)
(declare-const direct Int)
(declare-const budget Int)
(declare-const reward Int)
(assert (and (<= 0 fees) (<= 0 direct) (<= fees budget) (<= (* 10000 budget) (* b reward))))
(push)
(assert (<= direct (- budget fees)))
(assert (> (* 10000 (+ fees direct)) (* b reward)))
(check-sat)
(pop)
; Negative control: paying direct work without subtracting fees must fail.
(assert (<= direct budget))
(assert (> (* 10000 (+ fees direct)) (* b reward)))
(check-sat)
