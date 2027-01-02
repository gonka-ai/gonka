package types

// See README.md, "Nonce budget".
func FinalizeNonceReserve(groupSize int) uint64 {
	if groupSize < 0 {
		groupSize = 0
	}
	return uint64(groupSize) + 1
}

func MaxActiveNonce(maxNonce uint32, groupSize int) uint64 {
	if maxNonce == 0 {
		return ^uint64(0)
	}
	reserve := FinalizeNonceReserve(groupSize)
	if uint64(maxNonce) <= reserve {
		return 0
	}
	return uint64(maxNonce) - reserve
}

func DiffHasActiveCompletionWork(diff Diff) bool {
	for _, tx := range diff.Txs {
		if tx.GetStartInference() != nil ||
			tx.GetTimeoutInference() != nil ||
			tx.GetErrorMiss() != nil ||
			tx.GetValidation() != nil ||
			tx.GetValidationVote() != nil {
			return true
		}
	}
	return false
}
