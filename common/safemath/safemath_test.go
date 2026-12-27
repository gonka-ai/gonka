package safemath

import (
	"math"
	"math/big"
	"testing"
)

// Test flow:
//  1. Build a table of int64 pairs varying ordinary sums, values at or past the int64 ceiling and floor, and operands whose sum would cross both bounds.
//  2. Call AddSaturatingInt64 for each pair.
//  3. Assert the result matches the case's expected saturated sum.
func TestAddSaturatingStopsAtTheBound(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name          string
		first, second int64
		want          int64
	}{
		{"ordinary", 2, 3, 5},
		{"at the ceiling", math.MaxInt64, 1, math.MaxInt64},
		{"past the ceiling", math.MaxInt64 - 1, 5, math.MaxInt64},
		{"both at the ceiling", math.MaxInt64, math.MaxInt64, math.MaxInt64},
		{"at the floor", math.MinInt64, -1, math.MinInt64},
		{"both at the floor", math.MinInt64, math.MinInt64, math.MinInt64},
		{"the two bounds meet", math.MaxInt64, math.MinInt64, -1},
		{"negative back inside", math.MaxInt64, -1, math.MaxInt64 - 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := AddSaturatingInt64(testCase.first, testCase.second); got != testCase.want {
				t.Fatalf("AddSaturatingInt64(%d, %d) = %d, want %d: a counter that wraps hands every comparison below it a number it believes",
					testCase.first, testCase.second, got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Build a table of int64 pairs varying ordinary products, multiplication by zero, values at or past the int64 ceiling and floor, and sign combinations that would overflow across a bound.
//  2. Call MulSaturatingInt64 for each pair.
//  3. Assert the result matches the case's expected saturated product.
func TestMulSaturatingStopsAtTheBound(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name          string
		first, second int64
		want          int64
	}{
		{"ordinary", 3, 4, 12},
		{"by zero", math.MaxInt64, 0, 0},
		{"zero by", 0, math.MinInt64, 0},
		{"past the ceiling", math.MaxInt64, 2, math.MaxInt64},
		{"past the floor", math.MinInt64, 2, math.MinInt64},
		{"two negatives overflow upward", math.MinInt64, -2, math.MaxInt64},
		{"the floor negated", math.MinInt64, -1, math.MaxInt64},
		{"the floor negated the other way", -1, math.MinInt64, math.MaxInt64},
		{"the ceiling negated", math.MaxInt64, -1, -math.MaxInt64},
		{"identity at the floor", math.MinInt64, 1, math.MinInt64},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := MulSaturatingInt64(testCase.first, testCase.second); got != testCase.want {
				t.Fatalf("MulSaturatingInt64(%d, %d) = %d, want %d: a window sized by a wrapped product never admits anything again",
					testCase.first, testCase.second, got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Build a set of interesting int64 values spanning the extremes, small magnitudes, and both signs.
//  2. Compute AddSaturatingInt64 and MulSaturatingInt64 over every pair drawn from that set.
//  3. Assert a sum of two same-signed values never lands on the other side of either operand.
//  4. Assert a product of two nonzero values has a positive sign only when the operands share a sign, and a negative sign only when they differ.
func TestSaturatingArithmeticNeverWraps(t *testing.T) {
	t.Parallel()

	interesting := []int64{math.MinInt64, math.MinInt64 + 1, -(1 << 40), -2, -1, 0, 1, 2, 1 << 40, math.MaxInt64 - 1, math.MaxInt64}
	for _, first := range interesting {
		for _, second := range interesting {
			if sum := AddSaturatingInt64(first, second); (first > 0 && second > 0 && sum < first) || (first < 0 && second < 0 && sum > first) {
				t.Errorf("AddSaturatingInt64(%d, %d) = %d wrapped past its own operand", first, second, sum)
			}
			product := MulSaturatingInt64(first, second)
			if first != 0 && second != 0 && (first > 0) == (second > 0) && product < 0 {
				t.Errorf("MulSaturatingInt64(%d, %d) = %d, want a positive product for two operands of one sign", first, second, product)
			}
			if first != 0 && second != 0 && (first > 0) != (second > 0) && product > 0 {
				t.Errorf("MulSaturatingInt64(%d, %d) = %d, want a negative product for operands of opposite signs", first, second, product)
			}
		}
	}
}

// Test flow:
//  1. Table-driven: sums and products below, at and past the uint64 bound.
//  2. Assert each stops at the bound instead of wrapping.
func TestUint64ArithmeticStopsAtTheBound(t *testing.T) {
	for _, testCase := range []struct {
		name string
		got  uint64
		want uint64
	}{
		{"a sum in range", AddSaturatingUint64(2, 3), 5},
		{"a sum at the bound", AddSaturatingUint64(math.MaxUint64-1, 1), math.MaxUint64},
		{"a sum past the bound", AddSaturatingUint64(math.MaxUint64, 1), math.MaxUint64},
		{"a product in range", MulSaturatingUint64(2, 3), 6},
		{"a product with zero", MulSaturatingUint64(0, math.MaxUint64), 0},
		{"a product past the bound", MulSaturatingUint64(math.MaxUint64, 2), math.MaxUint64},
		{"a sum of zeros", AddSaturatingUint64(0, 0), 0},
		{"the bound added to zero", AddSaturatingUint64(0, math.MaxUint64), math.MaxUint64},
		{"the bound added to itself", AddSaturatingUint64(math.MaxUint64, math.MaxUint64), math.MaxUint64},
		{"zero as the second factor", MulSaturatingUint64(math.MaxUint64, 0), 0},
		{"a product at the bound", MulSaturatingUint64(1<<32-1, 1<<32+1), math.MaxUint64},
		{"the bound squared", MulSaturatingUint64(math.MaxUint64, math.MaxUint64), math.MaxUint64},
	} {
		if testCase.got != testCase.want {
			t.Errorf("%s = %d, want %d", testCase.name, testCase.got, testCase.want)
		}
	}
}

// Test flow:
//  1. Table-driven: checked sums and products below, at and past the uint64 bound, and products with zero.
//  2. Assert each reports its result when it did not wrap, and 0, false when it did.
func TestCheckedUint64ArithmeticReportsAWrap(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		operation func(first, second uint64) (uint64, bool)
		first     uint64
		second    uint64
		want      uint64
		wantOK    bool
	}{
		{"a sum in range", AddCheckedUint64, 2, 3, 5, true},
		{"a sum at the bound", AddCheckedUint64, math.MaxUint64 - 1, 1, math.MaxUint64, true},
		{"a sum past the bound", AddCheckedUint64, math.MaxUint64, 1, 0, false},
		{"a product in range", MulCheckedUint64, 2, 3, 6, true},
		{"a product with zero", MulCheckedUint64, 0, math.MaxUint64, 0, true},
		{"a product at the bound", MulCheckedUint64, math.MaxUint64, 1, math.MaxUint64, true},
		{"a product past the bound", MulCheckedUint64, math.MaxUint64, 2, 0, false},
		{"a product of two halves past the bound", MulCheckedUint64, 1 << 32, 1 << 32, 0, false},
		{"a sum of zeros", AddCheckedUint64, 0, 0, 0, true},
		{"the bound added to itself", AddCheckedUint64, math.MaxUint64, math.MaxUint64, 0, false},
		{"zero as the second factor", MulCheckedUint64, math.MaxUint64, 0, 0, true},
		{"two factors reaching the bound", MulCheckedUint64, 1<<32 - 1, 1<<32 + 1, math.MaxUint64, true},
		{"the bound squared", MulCheckedUint64, math.MaxUint64, math.MaxUint64, 0, false},
	} {
		if got, ok := testCase.operation(testCase.first, testCase.second); got != testCase.want || ok != testCase.wantOK {
			t.Errorf("%s: (%d, %d) = %d, %t, want %d, %t: a wrapped price must not read as a small one",
				testCase.name, testCase.first, testCase.second, got, ok, testCase.want, testCase.wantOK)
		}
	}
}

// Test flow:
//  1. Table-driven: quotients whose product fits and exceeds 64 bits, at and past the uint64 bound, and zero divisors.
//  2. Assert each reports its rounded down quotient when it fits, and 0, false when it does not or the divisor is zero.
func TestMulDivCheckedUint64ReportsAQuotientThatDoesNotFit(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name                   string
		first, second, divisor uint64
		want                   uint64
		wantOK                 bool
	}{
		{"rounded down", 7, 3, 2, 10, true},
		{"a zero factor", 0, math.MaxUint64, 1, 0, true},
		{"a product past 64 bits", math.MaxUint64, 1000, 1000, math.MaxUint64, true},
		{"both factors and the divisor at the bound", math.MaxUint64, math.MaxUint64, math.MaxUint64, math.MaxUint64, true},
		{"a quotient just past the bound", 1 << 32, 1 << 32, 1, 0, false},
		{"the high word one under the divisor", 1 << 63, 4, 3, 12297829382473034410, true},
		{"the high word equal to the divisor", 1 << 63, 4, 2, 0, false},
		{"the bound squared over one", math.MaxUint64, math.MaxUint64, 1, 0, false},
		{"a zero divisor", 2, 3, 0, 0, false},
		{"a zero divisor under a zero product", 0, 0, 0, 0, false},
	} {
		if got, ok := MulDivCheckedUint64(testCase.first, testCase.second, testCase.divisor); got != testCase.want || ok != testCase.wantOK {
			t.Errorf("%s: (%d, %d, %d) = %d, %t, want %d, %t", testCase.name, testCase.first, testCase.second, testCase.divisor, got, ok, testCase.want, testCase.wantOK)
		}
	}
}

// Test flow:
//  1. Collect the values around every width boundary: 0, 1, 2^31, 2^32, 2^63 and the maximum with their neighbours, and for int64 also their negatives and the minimum.
//  2. Call every function over every pair of those values.
//  3. Compute the exact sum or product with math/big and assert each result is that value, the nearest bound of the type, or 0, false.
func TestEveryFunctionMatchesBigIntAtTheBoundaries(t *testing.T) {
	t.Parallel()

	unsigned := []uint64{0, 1, 2, 1<<31 - 1, 1 << 31, 1<<31 + 1, 1<<32 - 1, 1 << 32, 1<<32 + 1, 1<<63 - 1, 1 << 63, 1<<63 + 1, math.MaxUint64 - 1, math.MaxUint64}
	maxUint64 := new(big.Int).SetUint64(math.MaxUint64)
	for _, first := range unsigned {
		for _, second := range unsigned {
			left, right := new(big.Int).SetUint64(first), new(big.Int).SetUint64(second)
			for _, operation := range []struct {
				name       string
				exact      *big.Int
				checked    func(uint64, uint64) (uint64, bool)
				saturating func(uint64, uint64) uint64
			}{
				{"add", new(big.Int).Add(left, right), AddCheckedUint64, AddSaturatingUint64},
				{"mul", new(big.Int).Mul(left, right), MulCheckedUint64, MulSaturatingUint64},
			} {
				fits := operation.exact.Cmp(maxUint64) <= 0
				want, saturated := uint64(0), uint64(math.MaxUint64)
				if fits {
					want, saturated = operation.exact.Uint64(), operation.exact.Uint64()
				}
				if got, ok := operation.checked(first, second); got != want || ok != fits {
					t.Errorf("checked %s(%d, %d) = %d, %v, want %d, %v", operation.name, first, second, got, ok, want, fits)
				}
				if got := operation.saturating(first, second); got != saturated {
					t.Errorf("saturating %s(%d, %d) = %d, want %d", operation.name, first, second, got, saturated)
				}
			}
			for _, divisor := range unsigned {
				want, fits := uint64(0), false
				if divisor != 0 {
					exact := new(big.Int).Quo(new(big.Int).Mul(left, right), new(big.Int).SetUint64(divisor))
					if fits = exact.Cmp(maxUint64) <= 0; fits {
						want = exact.Uint64()
					}
				}
				if got, ok := MulDivCheckedUint64(first, second, divisor); got != want || ok != fits {
					t.Errorf("checked muldiv(%d, %d, %d) = %d, %v, want %d, %v", first, second, divisor, got, ok, want, fits)
				}
			}
		}
	}

	signed := []int64{0, math.MinInt64, math.MinInt64 + 1, math.MaxInt64 - 1, math.MaxInt64}
	for _, magnitude := range []int64{1, 2, 1<<31 - 1, 1 << 31, 1<<31 + 1, 1<<32 - 1, 1 << 32, 1<<32 + 1} {
		signed = append(signed, magnitude, -magnitude)
	}
	minInt64, maxInt64 := big.NewInt(math.MinInt64), big.NewInt(math.MaxInt64)
	clamp := func(exact *big.Int) int64 {
		switch {
		case exact.Cmp(maxInt64) > 0:
			return math.MaxInt64
		case exact.Cmp(minInt64) < 0:
			return math.MinInt64
		}
		return exact.Int64()
	}
	for _, first := range signed {
		for _, second := range signed {
			left, right := big.NewInt(first), big.NewInt(second)
			if got, want := AddSaturatingInt64(first, second), clamp(new(big.Int).Add(left, right)); got != want {
				t.Errorf("AddSaturatingInt64(%d, %d) = %d, want %d", first, second, got, want)
			}
			if got, want := MulSaturatingInt64(first, second), clamp(new(big.Int).Mul(left, right)); got != want {
				t.Errorf("MulSaturatingInt64(%d, %d) = %d, want %d", first, second, got, want)
			}
		}
	}
}
