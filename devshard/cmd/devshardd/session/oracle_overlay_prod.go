//go:build !devshard_testenv

package session

// See devshard/docs/devshardd-sessions.md#testenv-faults.
func testenvOracleFromEnv() (delta int64, fabricate bool) {
	return 0, false
}
