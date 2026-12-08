package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestThresholdOverVoters(t *testing.T) {
	require.True(t, ThresholdOverVoters("v7"))
	require.True(t, ThresholdOverVoters("V8"))
	require.False(t, ThresholdOverVoters("v6"))
	require.False(t, ThresholdOverVoters(""))
	require.False(t, ThresholdOverVoters("devshard-0.2.x"))
}

// Test flow:
//  1. Take a 16-slot group at the mainnet threshold 8 (factor 0 or 50) and at the e2e factor 66 (threshold 10).
//  2. Ask for the threshold of an executor holding 1 to 16 of the slots on v7 and on v6.
//  3. Assert v6 keeps the session threshold, and v7 asks the voters for the same share (threshold+1)/16, rounded up.
func TestExecutorVoteThreshold_SixteenSlots(t *testing.T) {
	// need = threshold+1 votes for executor slots 1..16; 0 means nobody can vote.
	needAt8 := []uint32{9, 8, 8, 7, 7, 6, 6, 5, 4, 4, 3, 3, 2, 2, 1, 0}
	needAt10 := []uint32{11, 10, 9, 9, 8, 7, 7, 6, 5, 5, 4, 3, 3, 2, 1, 0}
	for k := uint32(1); k <= 16; k++ {
		require.Equal(t, uint32(8), ExecutorVoteThreshold("v6", 8, 16, k), "v6 k=%d", k)
		require.Equal(t, uint32(10), ExecutorVoteThreshold("v6", 10, 16, k), "v6 k=%d", k)
		if k == 16 {
			require.Equal(t, uint32(8), ExecutorVoteThreshold("v7", 8, 16, k))
			require.Equal(t, uint32(10), ExecutorVoteThreshold("v7", 10, 16, k))
			continue
		}
		require.Equal(t, needAt8[k-1]-1, ExecutorVoteThreshold("v7", 8, 16, k), "threshold 8, k=%d", k)
		require.Equal(t, needAt10[k-1]-1, ExecutorVoteThreshold("v7", 10, 16, k), "threshold 10, k=%d", k)
	}
}

// Test flow:
//  1. Walk every group size up to 40, every session threshold below it, and every executor slot count.
//  2. Compute the v7 threshold.
//  3. Assert it never exceeds the session threshold, is the session threshold for a one-slot executor
//     unless the group requires unanimity, never grows as the executor holds more slots, and leaves a
//     unanimous vote of the other slots enough to pass.
func TestExecutorVoteThreshold_Properties(t *testing.T) {
	for n := uint32(1); n <= 40; n++ {
		for threshold := uint32(0); threshold < n; threshold++ {
			prev := threshold
			for k := uint32(1); k < n; k++ {
				got := ExecutorVoteThreshold("v7", threshold, n, k)
				require.LessOrEqual(t, got, threshold, "n=%d threshold=%d k=%d", n, threshold, k)
				require.Less(t, got, n-k, "unanimous voters must pass: n=%d threshold=%d k=%d", n, threshold, k)
				require.LessOrEqual(t, got, prev, "monotone: n=%d threshold=%d k=%d", n, threshold, k)
				if k == 1 && threshold+1 < n {
					require.Equal(t, threshold, got, "one-slot executor: n=%d threshold=%d", n, threshold)
				}
				prev = got
			}
			require.Equal(t, threshold, ExecutorVoteThreshold("v7", threshold, n, n))
		}
	}
}

// Test flow:
//  1. Ask for the threshold of a group whose session threshold already rules out a unanimous vote (factor 100).
//  2. Assert it stays out of reach of the voters, as it is for the whole group.
func TestExecutorVoteThreshold_UnreachableSessionThresholdStaysUnreachable(t *testing.T) {
	for k := uint32(1); k < 16; k++ {
		require.GreaterOrEqual(t, ExecutorVoteThreshold("v7", 16, 16, k), 16-k)
	}
}

func TestExecutorVoteThreshold_EmptyGroup(t *testing.T) {
	require.Equal(t, uint32(3), ExecutorVoteThreshold("v7", 3, 0, 0))
}
