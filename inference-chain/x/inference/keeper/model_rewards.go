package keeper

import (
	"math"
	"math/big"

	"github.com/productscience/inference/x/inference/modelshare"
	"github.com/productscience/inference/x/inference/types"
)

// Use full epoch weight so missed rewards stay in the governance remainder.
func rewardShare(reward, weight, total uint64) uint64 {
	n := new(big.Int).SetUint64(reward)
	n.Mul(n, new(big.Int).SetUint64(weight))
	n.Quo(n, new(big.Int).SetUint64(total))
	if !n.IsUint64() {
		return math.MaxInt64
	}
	return n.Uint64()
}

// The empty model ID pools unrestricted work.
type rewardAttribution map[string]map[string]uint64

func (incoming rewardAttribution) coins(limits []*types.ModelWeightLimit, full, earned map[string]uint64, total, reward uint64) map[string]uint64 {
	if incoming == nil || total == 0 {
		return nil
	}
	rows := rewardAttribution{}
	for host, w := range full {
		rows[host] = map[string]uint64{"": w}
	}
	for _, limit := range limits {
		for _, c := range limit.Contributions {
			row := rows[c.Participant]
			if row == nil || c.Weight <= 0 {
				continue
			}
			w := min(row[""], uint64(c.Weight))
			row[""] -= w
			row[limit.ModelId] += w
		}
	}
	// Outgoing transfers spend original earnings first. Preserve incoming
	// delegation fees under the model that earned them.
	direct, fees := rewardAttribution{}, rewardAttribution{}
	for host, row := range rows {
		received := incoming[host]
		modelshare.Reduce(received, earned[host])
		var feeWeight uint64
		for _, w := range received {
			feeWeight += w
		}
		// Split direct coins using the original model mix. Rounding the
		// remaining weight first can erase a model on a small mixed host.
		feeCoins := rewardShare(reward, feeWeight, total)
		fees.credit(host, received, feeCoins)
		direct.credit(host, row, rewardShare(reward, earned[host], total)-feeCoins)
	}
	// Paid delegation fees consume the model budget before direct hosting.
	for _, limit := range limits {
		budget := modelshare.Fraction(reward, uint64(limit.ShareBps), modelshare.Basis)
		modelshare.Reduce(fees[limit.ModelId], budget)
		for _, w := range fees[limit.ModelId] {
			budget -= w
		}
		modelshare.Reduce(direct[limit.ModelId], budget)
	}
	result := map[string]uint64{}
	for _, payments := range []rewardAttribution{direct, fees} {
		for _, row := range payments {
			for host, w := range row {
				result[host] += w
			}
		}
	}
	return result
}

func (payments rewardAttribution) credit(host string, weights map[string]uint64, coins uint64) {
	modelshare.Allocate(weights, coins)
	for id, w := range weights {
		if payments[id] == nil {
			payments[id] = map[string]uint64{}
		}
		payments[id][host] = w
	}
}
