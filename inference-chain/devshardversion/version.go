// Package devshardversion contains protocol rules shared by the chain and runtime.
package devshardversion

import (
	"strconv"
	"strings"
)

// UsesAssignedCount retains legacy accounting only for numeric protocol majors below 7.
func UsesAssignedCount(version string) bool {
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
