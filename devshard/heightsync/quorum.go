package heightsync

// See README.md, "Turns and heartbeat".
func QuorumForRoster(rosterSize int) int {
	if rosterSize <= 0 {
		return 0
	}
	return (2*rosterSize + 2) / 3
}
