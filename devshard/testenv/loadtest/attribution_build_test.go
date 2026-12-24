package loadtest

import (
	"runtime/debug"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Decode linker settings in the Go binary build metadata format used by the v7 build recipe.
// 2. Compare the host and state-root protocol stamps and the binary release stamp with the manifest.
// 3. Reject an ordinary v2 binary, a mismatched release, missing settings and duplicate stamps.
func TestV7ManifestRequiresMatchingHostBuildStamp(t *testing.T) {
	const release = "0.2.18-v7-loadtest"
	const flags = "-X main.Version=v7 -X main.BinaryVersion=" + release + " -X devshard/types.buildStateRootProtocolVersion=v7"
	build := &Build{Name: "v7", Protocol: "v7", BinaryVersion: release}
	for _, test := range []struct {
		name    string
		flags   string
		matches bool
	}{
		{"matching", flags, true},
		{"ordinary build", strings.ReplaceAll(flags, "=v7", "=v2"), false},
		{"release mismatch", strings.Replace(flags, release, "another-release", 1), false},
		{"ambiguous stamp", flags + " -X main.Version=v2", false},
		{"missing stamps", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "-ldflags", Value: test.flags}}}
			decoded, err := debug.ParseBuildInfo(info.String())
			require.NoError(t, err)
			err = checkHostBuildStamp(build, decoded)
			if test.matches {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
