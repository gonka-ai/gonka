package modelshare

import (
	"math"
	"reflect"
	"testing"
)

func TestTotal(t *testing.T) {
	for _, tt := range []struct {
		a, b, c uint64
		x, y    uint32
		want    uint64
	}{
		{900, 0, 100, 1000, 0, 111}, {999, 999, 700, 1000, 2000, 1000},
		{100, 99, 0, 5000, 5000, 198}, {100, 99, 0, 4900, 5000, 0},
		{100, 99, 0, 0, 0, 199}, {math.MaxInt64, math.MaxInt64, 0, 5000, 5000, math.MaxUint64 - 1},
	} {
		got := Total(map[string]uint64{"a": tt.a, "b": tt.b, "c": tt.c}, map[string]uint32{"a": tt.x, "b": tt.y})
		if got != tt.want {
			t.Fatalf("%+v got %d", tt, got)
		}
	}
}

func TestReduce(t *testing.T) {
	row := map[string]uint64{"b": math.MaxInt64, "a": math.MaxInt64}
	Reduce(row, 5)
	if !reflect.DeepEqual(row, map[string]uint64{"a": 3, "b": 2}) {
		t.Fatal(row)
	}
}

func FuzzTotal(f *testing.F) {
	f.Add(uint8(17), uint8(21), uint8(0), uint16(5000), uint16(5000))
	f.Fuzz(func(t *testing.T, a, b, c uint8, x, y uint16) {
		x %= 10001
		y %= 10001
		weights := map[string]uint64{"a": uint64(a), "b": uint64(b), "c": uint64(c)}
		got := Total(weights, map[string]uint32{"a": uint32(x), "b": uint32(y)})
		if x == 0 {
			x = 10000
		}
		if y == 0 {
			y = 10000
		}
		for n := uint64(a) + uint64(b) + uint64(c); ; n-- {
			if min(uint64(a), n*uint64(x)/10000)+min(uint64(b), n*uint64(y)/10000)+uint64(c) >= n {
				if got != n {
					t.Fatalf("got %d want %d", got, n)
				}
				return
			}
		}
	})
}

// Exhaustively compare the production solver with every attainable allocation
// for three models of at most four units each, including infeasible cases.
func TestExhaustiveModelShares(t *testing.T) {
	limits := []uint32{1000, 3333, 5000, 7000, 10000}
	// Each index enumerates the 5^3 triples of weights or limits.
	for i := range 125 {
		a, b, c := uint64(i%5), uint64(i/5%5), uint64(i/25)
		weights := map[string]uint64{"a": a, "b": b, "c": c}
		for j := range 125 {
			x, y, z := limits[j%5], limits[j/5%5], limits[j/25]
			caps := map[string]uint32{"a": x, "b": y, "c": z}
			got := Total(weights, caps)
			best := bruteForce(a, b, c, uint64(x), uint64(y), uint64(z))
			if got != best {
				t.Fatalf("weights=%v caps=%v got %d want %d", weights, caps, got, best)
			}
		}
	}
}

func bruteForce(a, b, c, x, y, z uint64) uint64 {
	var best uint64
	for i := uint64(0); i <= a; i++ {
		for j := uint64(0); j <= b; j++ {
			for k := uint64(0); k <= c; k++ {
				n := i + j + k
				if 10000*i <= n*x && 10000*j <= n*y && 10000*k <= n*z {
					best = max(best, n)
				}
			}
		}
	}
	return best
}
