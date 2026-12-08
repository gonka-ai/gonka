package user

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Compose diffs on a stored session whose hosts follow, until it no longer retains the first of them.
//  2. Read the diffs above zero and above the second nonce.
//  3. Assert both answers are every composed diff above the mark, in nonce order.
func TestDiffsAboveReadsTheDiffsTheSessionNoLongerRetains(t *testing.T) {
	store := newTestStore(t)
	height := uint64(100)
	now := time.Now()
	session, _, _, _ := setupRecoverableHeartbeatSession(t, store, &height, &now)
	require.NoError(t, session.SendFinalizeRound(t.Context()))
	require.NoError(t, session.SendFinalizeRound(t.Context()))
	latest := session.Nonce()
	require.Less(t, len(session.Diffs()), int(latest), "the first diffs are no longer retained")

	for _, above := range []uint64{0, 2} {
		diffs, err := session.DiffsAbove(above)

		require.NoError(t, err)
		require.Len(t, diffs, int(latest-above))
		for index, diff := range diffs {
			require.Equal(t, above+uint64(index)+1, diff.Nonce)
		}
	}
}
