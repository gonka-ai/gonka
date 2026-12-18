package calculations

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"strconv"

	"github.com/shopspring/decimal"
)

// DeterministicFloat generates a deterministic random float [0,1) from a seed and identifier.
// Instead of a real random number generator, we use a deterministic function that takes a seed and an identifier.
// This is more or less as random as using a seed in a deterministic random seed determined by this same hash, and has
// the advantage of being 100% deterministic regardless of platform and also faster to compute.
func DeterministicFloat(seed int64, identifier string) decimal.Decimal {
	// Build the exact same bytes as fmt.Sprintf("%d:%s", seed, identifier)
	// but without fmt. This must stay base-10 to preserve the legacy hash.
	b := make([]byte, 0, 21+1+len(identifier)) // 21 is enough for int64 in base10 with sign
	b = strconv.AppendInt(b, seed, 10)
	b = append(b, ':')
	b = append(b, identifier...)

	sum := sha256.Sum256(b)
	hashInt := binary.BigEndian.Uint64(sum[:8])

	hashDecimal := decimal.NewFromUint64(hashInt)
	return hashDecimal.Div(maxUint64Decimal)
}

var maxUint64Decimal = decimal.NewFromUint64(math.MaxUint64)
