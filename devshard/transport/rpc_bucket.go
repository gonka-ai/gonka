package transport

import "math"

func TokenAdmitThreshold(cost, burst float64) float64 {
	if cost <= 0 {
		return 0
	}
	if burst < 1 {
		burst = 1
	}
	return math.Min(cost, burst)
}
