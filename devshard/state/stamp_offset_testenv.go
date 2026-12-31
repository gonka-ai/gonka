//go:build devshard_testenv

package state

import (
	"os"
	"strconv"
)

// envTestenvStampOffsetMs shifts the confirm time stored on InferenceRecord in
// testenv builds. The applied diff, floor and gateway clock stay unchanged, so
// every request completes while the stored record carries a permanent stamp
// that disagrees with the header map row. Production builds always return the
// input unchanged.
const envTestenvStampOffsetMs = "DEVSHARD_TESTENV_STAMP_TIME_OFFSET_MS"

func testenvRecordStampTimeMs(ms int64) int64 {
	if ms <= 0 {
		return ms
	}
	raw := os.Getenv(envTestenvStampOffsetMs)
	if raw == "" {
		return ms
	}
	offset, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || offset <= 0 {
		return ms
	}
	return ms + offset
}
