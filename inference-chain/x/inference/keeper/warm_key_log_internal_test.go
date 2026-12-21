package keeper

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWarmKeyExpiryUnixNanoEpochZero(t *testing.T) {
	epoch := time.Unix(0, 0)
	got, err := warmKeyExpiryUnixNano(&epoch)
	require.NoError(t, err)
	require.Equal(t, int64(1), got)
}
