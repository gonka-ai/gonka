package headertime

func EpochFloor(currentEpoch, previousEpochStart uint64) uint64 {
	if currentEpoch <= 1 || previousEpochStart == 0 {
		return 0
	}
	return previousEpochStart
}
