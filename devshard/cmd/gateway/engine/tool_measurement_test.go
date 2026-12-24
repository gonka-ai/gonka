package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/filters"
)

// Test flow:
//  1. Build one complete choice with repeated name fragments at a single tool index.
//  2. Scan one more fragment than the tool tracking limit in the same event.
//  3. Assert every byte counts while only the single tool index is retained.
func TestAttemptMergesRepeatedToolFragmentsWithinTheTrackingBudget(t *testing.T) {
	t.Parallel()
	const (
		fragment = `{"index":0,"function":{"name":"f"}}`
		prefix   = `data: {"choices":[{"index":0,"delta":{"tool_calls":[`
		suffix   = `]}}]}` + "\n\n"
	)
	event := prefix + strings.Repeat(fragment+",", filters.MaxIndexedElements) + fragment + suffix

	classifier := newTestClassifier(false, nil)
	defer classifier.Release()
	scan := classifier.Classify([]byte(event))

	require.True(t, scan.ChoiceZeroContent || scan.Unmeasured)
	require.LessOrEqual(t, len(classifier.toolCalls), filters.MaxIndexedElements)
	require.Equal(t, ServedText{Measured: true, ToolCalls: 1, Bytes: filters.MaxIndexedElements + 1}, classifier.measureServedText())
}
