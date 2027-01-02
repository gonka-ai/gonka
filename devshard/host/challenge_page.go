package host

import (
	"google.golang.org/protobuf/proto"

	"devshard/storage"
	"devshard/types"
)

const (
	ChallengePageMaxBytes     = 4 << 20
	ChallengePageMaxNonces    = 8192
	ChallengeDiffWireOverhead = 128
	CatchUpChunkSize          = 200
)

// See docs/host-diff-writer.md, "Challenge pages".
func PackChallengePage(sizes []storage.DiffSize) int {
	total := 0
	for i, s := range sizes {
		if i == ChallengePageMaxNonces {
			return i
		}
		cost := s.Bytes + ChallengeDiffWireOverhead
		if i > 0 && (s.Nonce != sizes[i-1].Nonce+1 || total+cost > ChallengePageMaxBytes) {
			return i
		}
		total += cost
	}
	return len(sizes)
}

func challengePageCost(diffs []types.Diff) int {
	total := 0
	for _, d := range diffs {
		total += proto.Size(&types.DiffContent{Txs: d.Txs}) + ChallengeDiffWireOverhead
	}
	return total
}

func wirePageCost(page []types.DiffWire) int {
	total := 0
	for _, w := range page {
		total += len(w.Txs) + ChallengeDiffWireOverhead
	}
	return total
}

func pageFitsPayload(page []types.DiffWire, payload *InferencePayload) bool {
	if len(page) == 0 {
		return true
	}
	cost := wirePageCost(page)
	if len(page) == 1 && cost > ChallengePageMaxBytes {
		return false
	}
	extra := 0
	if payload != nil {
		extra = len(payload.Prompt)
	}
	return cost+extra <= ChallengePageMaxBytes
}
