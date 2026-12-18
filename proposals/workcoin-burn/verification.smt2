; Run with z3 verification.smt2. Each query must return unsat.
; Manual model of CalculateWorkCoinsDistribution in work_coins.go.
; Integers model unsigned operations. Each intermediate is checked before
; relying on the corresponding Go operation to be free of wraparound.
; Assumptions: math/bits follows its Go contract and range visits each key once.
(set-logic ALL)
(define-fun maxInt64 () Int 9223372036854775807)
(define-fun word () Int 18446744073709551616)
(declare-const gross Int)
(declare-const rate Int)
(assert (<= 0 gross maxInt64))
(assert (<= 0 rate 10000))

; Mul64 returns the full product. Div64 requires high word < divisor.
(define-fun product () Int (* gross rate))
(define-fun hi () Int (div product word))
(define-fun lo () Int (mod product word))
(define-fun burn () Int (div (+ (* hi word) lo) 10000))
(define-fun net () Int (- gross burn))
(push)
(assert (not (and (< product (* word word))
                  (< hi 10000)
                  (= burn (div product 10000))
                  (<= (* burn 10000) product)
                  (< product (* (+ burn 1) 10000))
                  (<= 0 burn gross)
                  (<= 0 net gross)
                  (=> (= rate 0) (= net gross))
                  (=> (= rate 10000) (= net 0)))))
(check-sat)
(pop)

; Induction step for a list of participant payments. Start both sums at zero.
; Gross payments must fit the available funds.
(declare-const available Int)
(declare-const priorGross Int)
(declare-const priorBurn Int)
(assert (<= 0 priorBurn priorGross))
(assert (<= priorGross maxInt64))
; The guard in Go must reject exactly the amounts outside the signed bank range.
(push)
(assert (xor (> gross (- maxInt64 priorGross)) (> (+ priorGross gross) maxInt64)))
(check-sat)
(pop)
(assert (<= (+ priorGross gross) available maxInt64))
(define-fun totalBurn () Int (+ priorBurn burn))
(define-fun totalNet () Int (+ (- priorGross priorBurn) net))
; The residual stays unchanged.
(define-fun residual () Int (- available (+ priorGross gross)))
(push)
(assert (not (and (<= 0 totalBurn (+ priorGross gross) maxInt64)
                  (<= 0 totalNet maxInt64)
                  (<= 0 residual)
                  (= totalNet (- (+ priorGross gross) totalBurn))
                  (= available (+ totalBurn totalNet residual)))))
(check-sat)
(pop)
