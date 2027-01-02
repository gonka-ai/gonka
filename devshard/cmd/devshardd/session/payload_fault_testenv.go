//go:build devshard_testenv

package session

import "os"

const payloadFaultBuildEnabled = true

func payloadFaultFromEnv() (status int, validatorAddr string) {
	return parsePayloadFault(os.Getenv(envTestenvPayloadHTTPStatus), os.Getenv(envTestenvPayloadFaultAddr))
}
