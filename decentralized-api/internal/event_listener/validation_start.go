package event_listener

import "sync"

// validationStarts decides on which block the validation of a PoC stage starts. A stage starts once, on the first processed block of its window, even when the block that opens the window was not processed.
type validationStarts struct {
	mu           sync.Mutex
	awaitedStage int64
	startedStage int64
}

// claim reports whether validation of the stage has to start on this block and records the start. A stage first seen after its window opened is left alone: the process restarted, and its ML nodes may still be running the jobs it dispatched before.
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
	if blockHeight != windowStart && s.awaitedStage != stageHeight {
		return false
	}
	s.startedStage = stageHeight
	return true
}

// release gives a claimed stage back after a failed start, so that the next processed block of the window claims it again.
func (s *validationStarts) release(stageHeight int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.startedStage == stageHeight {
		s.startedStage = 0
		s.awaitedStage = stageHeight
	}
}
