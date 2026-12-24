package event_listener

// retainsEpoch reports whether epoch stays in the host-event window.
// The feed keeps the current epoch and the previous one.
func retainsEpoch(current, epoch uint64) bool {
	if current < 2 {
		return true
	}
	return epoch >= current-1
}

// oldestRetainedEpoch is the oldest epoch retainsEpoch keeps for current.
func oldestRetainedEpoch(current uint64) uint64 {
	var epoch uint64
	for epoch < current && !retainsEpoch(current, epoch) {
		epoch++
	}
	return epoch
}
