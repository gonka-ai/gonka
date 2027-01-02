//go:build !devshard_testenv

package session

func testenvOracleFromEnv() (delta int64, fabricate bool) {
	return 0, false
}
