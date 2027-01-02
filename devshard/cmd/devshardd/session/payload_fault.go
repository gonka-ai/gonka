package session

import (
	"strconv"
	"strings"
)

const (
	envTestenvPayloadHTTPStatus = "DEVSHARD_TESTENV_PAYLOAD_HTTP_STATUS"
	envTestenvPayloadFaultAddr  = "DEVSHARD_TESTENV_PAYLOAD_FAULT_VALIDATOR"
)

func parsePayloadFault(statusRaw, addrRaw string) (status int, validatorAddr string) {
	raw := strings.TrimSpace(statusRaw)
	if raw == "" {
		return 0, ""
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, ""
	}
	return n, strings.TrimSpace(addrRaw)
}

func payloadFaultMatches(status int, onlyAddr, validatorAddr string) bool {
	if status <= 0 {
		return false
	}
	if onlyAddr != "" && onlyAddr != validatorAddr {
		return false
	}
	return true
}
