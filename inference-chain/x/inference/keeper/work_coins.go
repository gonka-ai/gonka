package keeper

import (
	"fmt"
	"math"
	"math/bits"

	"github.com/productscience/inference/x/inference/types"
)

// CalculateWorkCoinsDistribution returns net payments and the total burn.
func CalculateWorkCoinsDistribution(gross map[string]uint64, rateBps uint32) (map[string]uint64, uint64, error) {
	if rateBps > types.WorkCoinsBpsScale {
		return nil, 0, fmt.Errorf("invalid work coin burn rate: %d", rateBps)
	}
	net := make(map[string]uint64, len(gross))
	var totalGross, totalNet, totalBurn uint64
	for addr, amount := range gross {
		if amount > math.MaxInt64-totalGross {
			return nil, 0, fmt.Errorf("work coin payments exceed int64")
		}
		hi, lo := bits.Mul64(amount, uint64(rateBps))
		burn, _ := bits.Div64(hi, lo, types.WorkCoinsBpsScale)
		payout := amount - burn
		if payout > amount {
			return nil, 0, fmt.Errorf("work coin payout exceeds gross payment")
		}
		net[addr] = payout
		totalGross += amount
		totalNet += payout
		totalBurn += burn
	}
	if totalBurn > totalGross || totalNet != totalGross-totalBurn {
		return nil, 0, fmt.Errorf("work coin distribution does not balance")
	}
	return net, totalBurn, nil
}
