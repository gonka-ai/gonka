package scheduler

import "math"

const discountNeutral = 1.0

func (s *Scheduler) sharedDiscount(model string) func(participant string) float64 {
	if s.peerDiscount == nil || s.settings == nil || !s.settings.Load().Peer.LoadSharingEnabled {
		return nil
	}
	memo := map[string]float64{}
	return func(participant string) float64 {
		discount, known := memo[participant]
		if !known {
			discount = clampDiscount(s.peerDiscount(participant, model))
			memo[participant] = discount
		}
		return discount
	}
}

func clampDiscount(discount float64) float64 {
	if math.IsNaN(discount) || discount <= 0 || discount > discountNeutral {
		return discountNeutral
	}
	return discount
}

func (s *Scheduler) loadDivisor(escrowID string, ranking escrowRanking, weight float64) float64 {
	if ranking.discount == nil {
		return weight
	}
	if discounted := s.capacity.DiscountedEscrowWeight(escrowID, ranking.profile.Model, ranking.discount); !unusableWeight(discounted) {
		return discounted
	}
	return weight
}
