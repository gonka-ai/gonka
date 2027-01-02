package types

import "strings"

var buildStateRootProtocolVersion string

var EffectiveStateRootAndProtocolVersion string

func init() {
	if v := strings.TrimSpace(buildStateRootProtocolVersion); v != "" {
		EffectiveStateRootAndProtocolVersion = NormalizeVersion(v)
		return
	}
	EffectiveStateRootAndProtocolVersion = DevshardStateRootAndProtocolVersion
}

func BuildStateRootProtocolVersion() string {
	return buildStateRootProtocolVersion
}
