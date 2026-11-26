package types

import (
	"fmt"
	"math/bits"
)

// TokenCountStrikePerTen is the Finish-versus-tail strike line, in tenths.
// 12 means ×1.2: Finish.OutputTokens * 10 >= signed_count * TokenCountStrikePerTen.
const TokenCountStrikePerTen uint64 = 12

// TokenCountStrikes reports whether Finish.OutputTokens is at least ×1.2 the
// tail signed count. Equal counts are not a strike. The comparison does not
// overflow.
func TokenCountStrikes(output, signed uint64) bool {
	if output == signed {
		return false
	}
	leftHi, leftLo := bits.Mul64(output, 10)
	rightHi, rightLo := bits.Mul64(signed, TokenCountStrikePerTen)
	if leftHi != rightHi {
		return leftHi > rightHi
	}
	return leftLo >= rightLo
}

// TokenCountRatio is output/signed with three decimal places, for the gateway
// log. A zero signed count with a positive output is "inf".
func TokenCountRatio(output, signed uint64) string {
	if signed == 0 {
		if output == 0 {
			return "1.000"
		}
		return "inf"
	}
	hi, lo := bits.Mul64(output, 1000)
	if hi >= signed {
		return "inf"
	}
	q, _ := bits.Div64(hi, lo, signed)
	return fmt.Sprintf("%d.%03d", q/1000, q%1000)
}
