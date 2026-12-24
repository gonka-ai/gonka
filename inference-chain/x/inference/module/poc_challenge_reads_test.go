package inference

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/testutil/storetrace"
	"github.com/stretchr/testify/require"
)

// Evaluating a challenge segment reads its target participant once.
func TestDecideCurrentChallengeSegmentReadsTargetOnce(t *testing.T) {
	am, k, ctx := prepareChallengeEval(t, 400, 0, []challengeEvalModel{
		{id: "m1", weight: 100, count: 80, accept: true},
	})
	var trace bytes.Buffer
	traced := storetrace.Start(ctx, &trace)
	require.NoError(t, am.decideCurrentChallengeSegments(traced, 2, 500, 180, false))

	p, ok := k.GetParticipant(ctx, testutil.Executor)
	require.True(t, ok)
	require.NotNil(t, p.CurrentEpochStats.ConfirmationPoCRatio, "the segment was evaluated")

	m := k.Participants
	key, err := collections.EncodeKeyWithPrefix(m.GetPrefix(), m.KeyCodec(), sdk.MustAccAddressFromBech32(testutil.Executor))
	require.NoError(t, err)
	enc := base64.StdEncoding.EncodeToString(key)
	reads := 0
	for _, line := range strings.Split(trace.String(), "\n") {
		if strings.Contains(line, `"operation":"read"`) && strings.Contains(line, `"key":"`+enc+`"`) {
			reads++
		}
	}
	require.Equal(t, 1, reads)
}
