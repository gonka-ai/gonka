//go:build !devshard_testenv

package session

// See devshard/docs/devshardd-sessions.md#testenv-faults.
const payloadFaultBuildEnabled = false

// See devshard/docs/devshardd-sessions.md#testenv-faults.
func payloadFaultFromEnv() (status int, validatorAddr string) {
	return 0, ""
}
