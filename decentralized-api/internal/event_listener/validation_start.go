package event_listener

import (
	"fmt"
	"sync"
	"time"
)

// noStage is the zero value of a stage height in validationStarts: no stage is awaited or started. A real PoC stage height is always positive, so it can never collide with this sentinel.
const noStage int64 = 0

// startBlockHashReadTimeout bounds the block-hash read that gates the start of validation. GetBlockHash reads with an unbounded context, so without this bound a chain RPC that accepts a request and never answers would pin the started stage past its window (which spans only ~25 s from the opening block), and the stage could never be released and reclaimed. The bound stays below that window.
const startBlockHashReadTimeout = 20 * time.Second

// blockHashReader reads a block hash by height. broker.BrokerChainBridge satisfies it.
type blockHashReader interface {
	GetBlockHash(height int64) (string, error)
}

// getBlockHashWithTimeout returns the reader's block hash, or gives up after timeout and returns an error. A hung read is reported as an error so the caller releases the stage instead of leaving it started for the rest of its window.
func getBlockHashWithTimeout(reader blockHashReader, height int64, timeout time.Duration) (string, error) {
	type result struct {
		hash string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		hash, err := reader.GetBlockHash(height)
		ch <- result{hash: hash, err: err}
	}()
	select {
	case r := <-ch:
		return r.hash, r.err
	case <-time.After(timeout):
		return "", fmt.Errorf("timed out reading block %d hash after %s", height, timeout)
	}
}

// validationStarts decides on which block the validation of a PoC stage starts. A stage starts once, on the first processed block of its window, even when the block that opens the window was not processed.
type validationStarts struct {
	mu                   sync.Mutex
	awaitedStage         int64
	startedStage         int64
	firstProcessedHeight int64
}

// recordProcessedBlock remembers the height of the first block this process handled. The height comes from the block event, so it is known even while chain reads fail, unlike the await that claim records. It lets claim tell a process that only restarted or caught up inside a validation window (its first block is at or after the window start) from one that was already running before the window and merely never learned about the stage in time to await it.
func (s *validationStarts) recordProcessedBlock(height int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.firstProcessedHeight == noStage {
		s.firstProcessedHeight = height
	}
}

// claim reports whether validation of the stage has to start on this block and records the start. A stage first seen after its window opened by a process that was not running before the window is left alone: that process may have restarted, and an earlier instance's ML nodes may still be running the jobs it dispatched.
func (s *validationStarts) claim(stageHeight, blockHeight, windowStart, windowEnd int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if blockHeight < windowStart {
		s.awaitedStage = stageHeight
		return false
	}
	if blockHeight > windowEnd || s.startedStage == stageHeight {
		return false
	}
	// Refuse the stage only for a process that first appeared inside the window and never awaited
	// it. A process whose first processed block is below windowStart was already running before the
	// window; a missed opening block or a chain-RPC outage over the start is why it never awaited
	// the stage, so it still starts rather than losing every vote.
	restartedInsideWindow := s.firstProcessedHeight >= windowStart
	if blockHeight != windowStart && s.awaitedStage != stageHeight && restartedInsideWindow {
		return false
	}
	s.startedStage = stageHeight
	return true
}

// release gives a claimed stage back after a failed start, so that the next processed block of the window claims it again. It never overwrites the await of a newer stage, whose own retry would otherwise be lost.
func (s *validationStarts) release(stageHeight int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.startedStage == stageHeight {
		s.startedStage = noStage
		if s.awaitedStage < stageHeight {
			s.awaitedStage = stageHeight
		}
	}
}
