package observability

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. A short string and a non-positive limit come back unchanged.
// 2. An ASCII string longer than the limit is cut to that many bytes.
// 3. A cut that would land inside é keeps only the bytes before that rune.
func TestTruncateBytes(t *testing.T) {
	const max = 128

	short := "gonka1short"
	got, cut := truncateBytes(short, max)
	require.Equal(t, short, got)
	require.False(t, cut)

	got, cut = truncateBytes(short, 0)
	require.Equal(t, short, got)
	require.False(t, cut)

	long := strings.Repeat("a", 10<<20)
	got, cut = truncateBytes(long, max)
	require.True(t, cut)
	require.Equal(t, strings.Repeat("a", max), got)

	s := strings.Repeat("a", max-1) + "é"
	got, cut = truncateBytes(s, max)
	require.True(t, cut)
	require.Equal(t, strings.Repeat("a", max-1), got)
}
