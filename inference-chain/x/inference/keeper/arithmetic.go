package keeper

import "math"

func checkedAdd(a, b uint64) (uint64, bool) {
	if a > math.MaxUint64-b {
		return 0, true
	}
	return a + b, false
}

// saturatingAddUint32 adds two unsigned 32-bit counters and keeps MaxUint32 when the sum would overflow.
func saturatingAddUint32(current, add uint32) uint32 {
	if current > math.MaxUint32-add {
		return math.MaxUint32
	}
	return current + add
}

// saturatingAddUint64 adds two unsigned 64-bit counters and keeps MaxUint64 when the sum would overflow.
func saturatingAddUint64(current, add uint64) uint64 {
	sum, overflow := checkedAdd(current, add)
	if overflow {
		return math.MaxUint64
	}
	return sum
}

// CheckedAddInt64 adds amount to balance and reports overflow.
func CheckedAddInt64(balance int64, amount uint64) (int64, bool) {
	if amount > math.MaxInt64 || balance > math.MaxInt64-int64(amount) {
		return 0, true
	}
	return balance + int64(amount), false
}
