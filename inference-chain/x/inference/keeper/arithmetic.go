package keeper

import "math"

func checkedAdd(a, b uint64) (uint64, bool) {
	if a > math.MaxUint64-b {
		return 0, true
	}
	return a + b, false
}

// CheckedAddInt64 adds amount to balance and reports overflow.
func CheckedAddInt64(balance int64, amount uint64) (int64, bool) {
	if amount > math.MaxInt64 || balance > math.MaxInt64-int64(amount) {
		return 0, true
	}
	return balance + int64(amount), false
}
