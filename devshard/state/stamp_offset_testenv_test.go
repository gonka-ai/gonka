//go:build devshard_testenv

package state

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTestenvRecordStampTimeOffset pins the testenv stamp shift: a set
// DEVSHARD_TESTENV_STAMP_TIME_OFFSET_MS shifts stored record times, and an
// unset, empty, unparsable, or negative value leaves them unchanged.
//
// Test flow:
//  1. Set the offset env var and assert stored times shift and 0 stays 0.
//  2. Clear, empty, corrupt, and negate the var; assert stored times pass through unchanged.
func TestTestenvRecordStampTimeOffset(t *testing.T) {
	t.Setenv(envTestenvStampOffsetMs, "1000")
	require.Equal(t, int64(1500), testenvRecordStampTimeMs(500))
	require.Zero(t, testenvRecordStampTimeMs(0))

	t.Setenv(envTestenvStampOffsetMs, "")
	require.Equal(t, int64(500), testenvRecordStampTimeMs(500))
	t.Setenv(envTestenvStampOffsetMs, "bogus")
	require.Equal(t, int64(500), testenvRecordStampTimeMs(500))
	t.Setenv(envTestenvStampOffsetMs, "-5")
	require.Equal(t, int64(500), testenvRecordStampTimeMs(500))
}
