// Package modelshare limits non-negative contributions to an epoch total.
package modelshare

import (
	"cmp"
	"math/bits"
	"slices"
)

const Basis = 10000

// Fraction computes floor(value * part / total) without overflowing the product.
// Callers supply 0 <= part <= total and a positive total.
func Fraction(value, part, total uint64) uint64 {
	hi, lo := bits.Mul64(value, part)
	q, _ := bits.Div64(hi, lo, total)
	return q
}

// Reduce scales a row to the budget exactly. Break equal remainder ties by ID.
func Reduce(row map[string]uint64, budget uint64) bool {
	var total uint64
	for _, w := range row {
		total += w
	}
	if total <= budget {
		return false
	}
	apportion(row, budget, total)
	return true
}

// Allocate splits a coin amount in proportion to the supplied weights.
func Allocate(row map[string]uint64, budget uint64) {
	var total uint64
	for _, w := range row {
		total += w
	}
	if total != 0 {
		apportion(row, budget, total)
	}
}

func apportion(row map[string]uint64, budget, total uint64) {
	type remainder struct {
		id string
		r  uint64
	}
	order := make([]remainder, 0, len(row))
	left := budget
	for id, w := range row {
		hi, lo := bits.Mul64(w, budget)
		q, r := bits.Div64(hi, lo, total)
		row[id] = q
		left -= q
		order = append(order, remainder{id, r})
	}
	slices.SortFunc(order, func(a, b remainder) int {
		if a.r != b.r {
			return cmp.Compare(b.r, a.r)
		}
		return cmp.Compare(a.id, b.id)
	})
	for _, item := range order[:left] {
		row[item.id]++
	}
}

// Total finds the largest feasible integer denominator. Sum of weights must fit
// uint64. A zero or absent limit is unrestricted.
func Total(weights map[string]uint64, limits map[string]uint32) uint64 {
	var t uint64
	for _, w := range weights {
		t += w
	}
	// Each pass adds at least one binding model. With B basis points
	// binding, all other weight O can support at most O * 10000 / (10000-B).
	for {
		var other, bound uint64
		for id, w := range weights {
			b := uint64(limits[id])
			if b > 0 && b < Basis && w > Fraction(t, b, Basis) {
				bound += b
			} else {
				other += w
			}
		}
		if bound == 0 || bound >= Basis {
			break
		}
		hi, lo := bits.Mul64(other, Basis)
		if hi >= Basis-bound {
			break
		}
		next, _ := bits.Div64(hi, lo, Basis-bound)
		if next >= t {
			break
		}
		t = next
	}
	// Flooring individual budgets can shrink the total again. The multiple
	// of 10000 immediately below the continuous solution has no rounding loss.
	for t > 0 {
		var next uint64
		for id, w := range weights {
			if b := limits[id]; b > 0 && b < Basis {
				w = min(w, Fraction(t, uint64(b), Basis))
			}
			next += w
		}
		if next >= t {
			break
		}
		t = next
	}
	return t
}
