package types

import (
	"strconv"
	"strings"
)

// DevshardInferenceAccountingVersion is the first release using signed inference counts.
const DevshardInferenceAccountingVersion = "v7"

// Only numeric protocol majors below 7 retain legacy accounting; named builds use the current runtime rules.
func DevshardUsesInferenceAccounting(version string) bool {
	v := strings.TrimSpace(version)
	if strings.HasPrefix(v, "v") || strings.HasPrefix(v, "V") {
		v = v[1:]
	}
	i := 0
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		i++
	}
	major, err := strconv.ParseUint(v[:i], 10, 64)
	return err != nil || major >= 7
}
