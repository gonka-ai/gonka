package heightsync

// See devshard/docs/height-sync-implementation.md#completion-is-reachability-and-a-settled-turn-is-final.
func QuorumForRoster(rosterSize int) int {
	if rosterSize <= 0 {
		return 0
	}
	return (2*rosterSize + 2) / 3
}
