package types

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// passCountCorpus is the shared table both normalisation copies run.
// Integers go through the typed path and the JSON path; strings and the
// remaining tokens go through the JSON path. The no-wrap cases that need
// values outside int32 stay on the JSON path only.
var passCountCorpus = []struct {
	in   any
	want DevshardPassCount
}{
	{0, DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{1, DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED},
	{2, DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED},
	{3, DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{-1, DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{math.MaxInt32, DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{"0", DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{"1", DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED},
	{"2", DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED},
	{"3", DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{"SAMPLED", DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED},
	{"sampled", DevshardPassCount_DEVSHARD_PASS_COUNT_SAMPLED},
	{"DEVSHARD_PASS_COUNT_DERIVED", DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED},
	{"null", DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{"", DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{"[]", DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
	{"1.0", DevshardPassCount_DEVSHARD_PASS_COUNT_UNSPECIFIED},
}

func TestDevshardPassCountSharedCorpus(t *testing.T) {
	for _, tc := range passCountCorpus {
		t.Run(fmt.Sprintf("%v", tc.in), func(t *testing.T) {
			raw, err := json.Marshal(tc.in)
			require.NoError(t, err)
			gotJSON := parseDevshardPassCountJSON(raw)
			require.Equal(t, tc.want, gotJSON, "JSON path %s", raw)

			n, ok := corpusInt32(tc.in)
			if !ok {
				return
			}
			gotTyped := normalizeRequestedPassCount(DevshardPassCount(n))
			require.Equal(t, tc.want, gotTyped, "typed path %d", n)
			require.Equal(t, gotJSON, gotTyped, "typed and JSON paths disagree on %d", n)
		})
	}
}

func corpusInt32(v any) (int32, bool) {
	switch n := v.(type) {
	case int:
		if n < math.MinInt32 || n > math.MaxInt32 {
			return 0, false
		}
		return int32(n), true
	default:
		return 0, false
	}
}
