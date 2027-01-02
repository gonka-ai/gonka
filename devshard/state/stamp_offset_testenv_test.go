//go:build devshard_testenv

package state

import (
	"testing"

	"github.com/stretchr/testify/require"
)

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
