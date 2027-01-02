package bridge

import (
	"errors"
	"fmt"
	"time"
)

var ErrEscrowQueryTimeout = errors.New("escrow query timed out")

// See README.md, "Calls that cannot be cancelled".
func SettledWithin(b MainnetBridge, escrowID string, timeout time.Duration) (bool, error) {
	if b == nil {
		return false, errors.New("no chain bridge configured")
	}
	if timeout <= 0 {
		return false, fmt.Errorf("%w: escrow %s budget exhausted", ErrEscrowQueryTimeout, escrowID)
	}

	type result struct {
		info *EscrowInfo
		err  error
	}
	done := make(chan result, 1)
	go func() {
		info, err := b.GetEscrow(escrowID)
		done <- result{info: info, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			return false, res.err
		}
		if res.info == nil {
			return false, fmt.Errorf("%w: escrow %s", ErrEscrowNotFound, escrowID)
		}
		return res.info.Settled, nil
	case <-timer.C:
		return false, fmt.Errorf("%w: escrow %s after %s", ErrEscrowQueryTimeout, escrowID, timeout)
	}
}
