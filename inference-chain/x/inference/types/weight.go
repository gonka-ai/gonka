package types

import (
	"math/big"
	"slices"

	mathsdk "cosmossdk.io/math"
)

// EffectiveConfirmedWeight scales a participant's consensus weight by the
// confirmed fraction observed via confirmation PoC (cPoC):
//
//	effective = weight * confirmationWeight / rawConfirmationTotal
//
// confirmationWeight and rawConfirmationTotal must both be computed with the
// same per-model confirmation weight coefficients (see
// ConfirmationWeightOfModelNodesWithCoefficients) so the ratio is a pure,
// coefficient-normalized fraction in [0, 1]. The result is clamped to [0, weight].
//
// A non-positive rawConfirmationTotal yields 0.
func EffectiveConfirmedWeight(weight, confirmationWeight, rawConfirmationTotal int64) int64 {
	if weight <= 0 {
		return 0
	}
	if rawConfirmationTotal <= 0 {
		return 0
	}
	if confirmationWeight < 0 {
		confirmationWeight = 0
	}
	// Ratio >= 1 is clamped to weight. Do this before Int64() so an
	// over-confirmed MaxInt64 weight cannot wrap to a negative. After this
	// guard the quotient is strictly less than weight, so it always fits in int64.
	if confirmationWeight >= rawConfirmationTotal {
		return weight
	}
	ew := big.NewInt(confirmationWeight)
	ew.Mul(ew, big.NewInt(weight))
	ew.Div(ew, big.NewInt(rawConfirmationTotal))
	return ew.Int64()
}

type ConfirmationCoefficient struct {
	coefficient mathsdk.LegacyDec
	scale       mathsdk.LegacyDec
}

func (c ConfirmationCoefficient) Credit(rawWeight int64) int64 {
	if rawWeight <= 0 {
		return 0
	}
	amount := c.coefficient.MulInt64(rawWeight).TruncateInt64()
	return c.scale.MulInt64(amount).TruncateInt64()
}

func ConfirmationWeightCoefficients(scales []*ConfirmationWeightScale) map[string]ConfirmationCoefficient {
	return confirmationCoefficients(scales)
}

func ConfirmationWeightOfParticipant(p *ActiveParticipant, scales []*ConfirmationWeightScale) int64 {
	return ConfirmationWeightOfParticipantWithCoefficients(p, confirmationCoefficients(scales))
}

func ConfirmationWeightOfParticipantWithCoefficients(
	p *ActiveParticipant,
	coefficients map[string]ConfirmationCoefficient,
) int64 {
	if p == nil {
		return 0
	}
	modelNodes := make(map[string][]*MLNodeInfo, len(p.Models))
	for i, modelID := range p.Models {
		if modelID == "" || i >= len(p.MlNodes) || p.MlNodes[i] == nil {
			continue
		}
		modelNodes[modelID] = append(modelNodes[modelID], p.MlNodes[i].MlNodes...)
	}
	return ConfirmationWeightOfModelNodesWithCoefficients(modelNodes, coefficients)
}

func ConfirmationWeightOfModelNodes(modelNodes map[string][]*MLNodeInfo, scales []*ConfirmationWeightScale) int64 {
	return ConfirmationWeightOfModelNodesWithCoefficients(modelNodes, confirmationCoefficients(scales))
}

func ConfirmationWeightOfModelNodesWithCoefficients(
	modelNodes map[string][]*MLNodeInfo,
	coefficients map[string]ConfirmationCoefficient,
) int64 {
	total := int64(0)

	modelIDs := make([]string, 0, len(modelNodes))
	for modelID := range modelNodes {
		modelIDs = append(modelIDs, modelID)
	}
	slices.Sort(modelIDs)

	for _, modelID := range modelIDs {
		coeff, ok := coefficients[modelID]
		if !ok {
			continue
		}
		rawModel := int64(0)
		for _, node := range modelNodes[modelID] {
			if node != nil {
				rawModel += node.PocWeight
			}
		}
		total += coeff.Credit(rawModel)
	}
	return total
}

func confirmationCoefficients(scales []*ConfirmationWeightScale) map[string]ConfirmationCoefficient {
	coefficients := make(map[string]ConfirmationCoefficient, len(scales))
	for _, scale := range scales {
		if scale == nil || scale.ModelId == "" || scale.ExcludeFromConfirmation {
			continue
		}
		credit := mathsdk.LegacyOneDec()
		if scale.CreditScale != nil {
			d, err := scale.CreditScale.ToLegacyDec()
			if err != nil || d.IsNegative() || d.GT(mathsdk.LegacyOneDec()) {
				continue
			}
			credit = d
		}
		coefficients[scale.ModelId] = ConfirmationCoefficient{confirmationScaleFactor(scale), credit}
	}
	return coefficients
}

func confirmationScaleFactor(scale *ConfirmationWeightScale) mathsdk.LegacyDec {
	if scale == nil {
		return mathsdk.LegacyOneDec()
	}
	coefficient := scale.EffectiveCoefficient
	if coefficient == nil {
		// Deprecated fallback for the single transition epoch formed before v0.2.16.
		coefficient = scale.WeightScaleFactor
	}
	if coefficient == nil {
		return mathsdk.LegacyOneDec()
	}
	dec, err := coefficient.ToLegacyDec()
	if err != nil {
		return mathsdk.LegacyOneDec()
	}
	return dec
}
