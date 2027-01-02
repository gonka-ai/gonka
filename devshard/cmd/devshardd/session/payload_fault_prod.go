//go:build !devshard_testenv

package session

// See README.md, "Height-sync wiring".
const payloadFaultBuildEnabled = false

func payloadFaultFromEnv() (status int, validatorAddr string) {
	return 0, ""
}
