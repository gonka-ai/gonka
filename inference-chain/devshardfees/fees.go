// Package devshardfees defines the fee defaults shared by escrow creation, runtime bind and settlement verification.
package devshardfees

// DefaultCreateFee and DefaultFeePerNonce are the fallback escrow fees in ngonka when configured fees are zero.
const (
	DefaultCreateFee   uint64 = 10_000
	DefaultFeePerNonce uint64 = 1_000
)

// Resolve preserves the legacy escrow contract: a zero fee means the canonical default, not a free operation.
func Resolve(createFee, feePerNonce uint64) (uint64, uint64) {
	if createFee == 0 {
		createFee = DefaultCreateFee
	}
	if feePerNonce == 0 {
		feePerNonce = DefaultFeePerNonce
	}
	return createFee, feePerNonce
}
