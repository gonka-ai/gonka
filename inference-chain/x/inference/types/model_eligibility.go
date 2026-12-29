package types

import mathsdk "cosmossdk.io/math"

// MeetsModelWeightThreshold reports whether member weight reaches the truncated network-weight threshold.
func MeetsModelWeightThreshold(memberWeight, networkWeight int64, threshold mathsdk.LegacyDec) bool {
	return threshold.IsZero() || memberWeight >= threshold.MulInt64(networkWeight).TruncateInt64()
}

// MeetsEstablishedModelHosts reports whether a model meets v_min, including the initial model's bootstrap exception.
func MeetsEstablishedModelHosts(established, minimum int64, initialModel bool, confirmedWeights map[string]int64) bool {
	if established >= minimum {
		return true
	}
	if !initialModel {
		return false
	}
	confirmed := int64(0)
	for _, weight := range confirmedWeights {
		if weight > 0 {
			confirmed++
			if confirmed >= minimum {
				return false
			}
		}
	}
	return true
}
