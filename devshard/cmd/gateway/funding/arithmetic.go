package funding

import (
	"math"

	"common/safemath"
)

func subtractFloor(left, right uint64) uint64 {
	if left < right {
		return 0
	}
	return left - right
}

func ceilDivide(dividend, divisor uint64) uint64 {
	quotient := dividend / divisor
	if dividend%divisor != 0 {
		quotient++
	}
	return quotient
}

// scaledBy is amount × numerator / denominator, saturating instead of wrapping.
func scaledBy(amount, numerator, denominator uint64) uint64 {
	if quotient, ok := safemath.MulDivCheckedUint64(amount, numerator, denominator); ok {
		return quotient
	}
	return math.MaxUint64
}
