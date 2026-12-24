package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. End the stream inside the data marker, on an unrelated field or after a choice with tool calls.
//  2. Require an incomplete marker and an unreadable tool value to prevent measurement, while JSON null stays readable.
func TestClassifierDistinguishesTruncatedDataAndNullToolCalls(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name       string
		tail       string
		unmeasured bool
	}{
		{name: "partial marker", tail: "dat", unmeasured: true},
		{name: "marker alone", tail: "data:", unmeasured: true},
		{name: "other field", tail: "date:"},
		{name: "null", tail: `data: {"choices":[{"index":0,"delta":{"tool_calls":null}}]}`},
		{name: "quoted null", tail: `data: {"choices":[{"index":0,"delta":{"tool_calls":"null"}}]}`, unmeasured: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			classifier := newTestClassifier(false, nil)
			defer classifier.Release()
			classifier.Classify([]byte(testCase.tail))
			require.Equal(t, testCase.unmeasured, classifier.Flush().Unmeasured)
		})
	}
}
