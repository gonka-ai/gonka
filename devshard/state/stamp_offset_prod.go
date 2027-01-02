//go:build !devshard_testenv

package state

// testenvRecordStampTimeMs leaves stored record stamp times unchanged in
// production builds.
func testenvRecordStampTimeMs(ms int64) int64 { return ms }
