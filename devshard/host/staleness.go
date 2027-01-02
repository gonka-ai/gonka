package host

import (
	"fmt"

	"devshard/types"
)

// See docs/host.md, "Withholding the state signature".
type StalenessChecker struct {
	mempool *Mempool
	grace   uint64
}

func NewStalenessChecker(mempool *Mempool, grace uint64) *StalenessChecker {
	return &StalenessChecker{mempool: mempool, grace: grace}
}

func (s *StalenessChecker) Check(st types.EscrowState, _ []*types.DevshardTx) error {
	if s.mempool.HasStaleEntry(st.LatestNonce, s.grace) {
		return fmt.Errorf("mempool tx pending for >%d nonces", s.grace)
	}
	return nil
}
