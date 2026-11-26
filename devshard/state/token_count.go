package state

import (
	"fmt"

	"devshard/types"
)

// PayloadFetcher would read an executor body. A token-count vote must not
// call it: the tail signature and Finish.OutputTokens are enough.
type PayloadFetcher interface {
	FetchPayload(inferenceID uint64) ([]byte, error)
}

// TokenCountFault compares Finish.OutputTokens with the tail frame's signed
// count. The frame must be the signature that ends the stream. Ids must match
// and the signature must be the executor's. Equal counts and any gap below
// ×1.2 are NONE. ×1.2 and above is a strike. payload is not used.
func TokenCountFault(output uint64, tail *types.ChatFrameEvidence, escrow string, inferenceID uint64, allowed func(string) bool, payload PayloadFetcher) (types.ChallengeFault, error) {
	if tail == nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("token count has no tail")
	}
	if tail.GetEscrowId() != escrow || tail.GetInferenceId() != inferenceID {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("token count tail does not match the inference")
	}
	if err := frameSignerAllowed(tail, allowed); err != nil {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, err
	}
	if !tail.GetEndOfStream() {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, fmt.Errorf("token count frame is not the end of the stream")
	}
	if types.TokenCountStrikes(output, tail.GetTokenCount()) {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	}
	return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
}
