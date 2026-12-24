package protocol

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

const (
	firstFinished         = uint64(1)
	textFinished          = uint64(4)
	failedVideoFinished   = uint64(7)
	secondsPastEveryGrace = 100_000
)

func sweepAfterTheGrace(t *testing.T, firstInputTokens uint64) (env *autoSealEnv, nextNonce uint64) {
	t.Helper()
	env = setupAutoSealEnv(t, 5, 1_000_000)
	nextNonce = firstFinished
	for _, claim := range []struct{ input, output uint64 }{{firstInputTokens, 40}, {80, 40}, {0, 0}} {
		env.startConfirm(t, nextNonce, nextNonce, autoSealTestBaseConfirmedAt)
		env.finishClaiming(t, nextNonce, nextNonce+2, claim.input, claim.output)
		nextNonce += 3
	}
	nextNonce = env.bumpClock(t, nextNonce, autoSealTestBaseConfirmedAt+secondsPastEveryGrace)
	return env, env.advanceToNextAutoSealNonce(t, nextNonce-1)
}

// Test flow:
//  1. Finish a made video, a text and a failed video on a user and five hosts, move the state clock far past the grace and run a sweep. The helper compares every state root on the way.
//  2. Do the same with a text in the video's place.
//  3. Assert the video is still live, and the text and the failed video are sealed at the same nonce in both runs.
//  4. Finalize, and assert the video is drained and paid at the settlement.
func TestAFinishedVideoIsSealedOnlyByTheSettlement(t *testing.T) {
	const textInput, videoInput = uint64(80), uint64(0)
	control, _ := sweepAfterTheGrace(t, textInput)
	env, nonce := sweepAfterTheGrace(t, videoInput)

	sealed, controlSealed := env.userSM.ExportSealedNonces(), control.userSM.ExportSealedNonces()
	require.Contains(t, controlSealed, firstFinished)
	require.NotContains(t, sealed, firstFinished)
	record, isLive := env.userSM.GetInference(firstFinished)
	require.True(t, isLive)
	require.Equal(t, types.StatusFinished, record.Status)
	for _, id := range []uint64{textFinished, failedVideoFinished} {
		require.Contains(t, sealed, id)
		require.Equal(t, controlSealed[id], sealed[id])
	}

	finalize := []*types.DevshardTx{{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}}
	applySignedDiffToUserAndHost(t, env, nonce, finalize)
	for range env.group {
		nonce++
		applySignedDiffToUserAndHost(t, env, nonce, nil)
	}
	require.Equal(t, types.PhaseSettlement, env.userSM.Phase())
	require.Contains(t, env.userSM.ExportSealedNonces(), firstFinished)
	require.Equal(t, record.ActualCost, env.userSM.SnapshotState().HostStats[uint32(firstFinished)].Cost)
}
