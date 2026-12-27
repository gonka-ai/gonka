// Package safemath is the shared overflow-safe integer arithmetic. It imports only the standard library, so every module can use it.
package safemath

import (
	"math"
	"math/bits"
)

// AddSaturatingInt64 stops at the int64 bound instead of wrapping past it.
func AddSaturatingInt64(first, second int64) int64 {
	switch {
	case second > 0 && first > math.MaxInt64-second:
		return math.MaxInt64
	case second < 0 && first < math.MinInt64-second:
		return math.MinInt64
	}
	return first + second
}

// AddSaturatingUint64 stops at the uint64 bound instead of wrapping past it.
func AddSaturatingUint64(first, second uint64) uint64 {
	if sum, ok := AddCheckedUint64(first, second); ok {
		return sum
	}
	return math.MaxUint64
}

// MulSaturatingUint64 stops at the uint64 bound instead of wrapping past it.
func MulSaturatingUint64(first, second uint64) uint64 {
	if product, ok := MulCheckedUint64(first, second); ok {
		return product
	}
	return math.MaxUint64
}

// MulSaturatingInt64 stops at the int64 bound instead of wrapping past it.
func MulSaturatingInt64(first, second int64) int64 {
	if first == 0 || second == 0 {
		return 0
	}
	if (first == math.MinInt64 && second == -1) || (second == math.MinInt64 && first == -1) {
		return math.MaxInt64
	}
	product := first * second
	if product/second != first {
		if (first > 0) == (second > 0) {
			return math.MaxInt64
		}
		return math.MinInt64
	}
	return product
}

// AddCheckedUint64 reports the sum only when it did not wrap past the uint64 bound; 0, false when it did.
func AddCheckedUint64(first, second uint64) (uint64, bool) {
	sum, carry := bits.Add64(first, second, 0)
	if carry != 0 {
		return 0, false
	}
	return sum, true
}

// MulCheckedUint64 reports the product only when it did not wrap past the uint64 bound; 0, false when it did.
func MulCheckedUint64(first, second uint64) (uint64, bool) {
	high, low := bits.Mul64(first, second)
	if high != 0 {
		return 0, false
	}
	return low, true
}

// MulDivCheckedUint64 reports first × second / divisor, rounded down, over a 128-bit product; 0, false when divisor is zero or the quotient does not fit uint64.
func MulDivCheckedUint64(first, second, divisor uint64) (uint64, bool) {
	high, low := bits.Mul64(first, second)
	if high >= divisor {
		return 0, false
	}
	quotient, _ := bits.Div64(high, low, divisor)
	return quotient, true
}
