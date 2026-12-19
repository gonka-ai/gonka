package scenarios

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Start a confirmation PoC preserving one participant, advance a block and check the selection and original trigger height.
//  2. End that episode and start a confirmation PoC at a later height without selecting anyone.
//  3. Verify that the second episode has no preservation snapshot.
func TestConfirmationPoCDoesNotInheritPreservedNodes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const preservedIndex = 0
		epoch := inferenceEpoch()
		blockchain := testFakeChain(epoch)
		blockchain.startConfirmationPoC(preservedIndex)
		blockchain.moveToHeight(epoch.blockHeight + 1)
		info := (fakePublicAPI{chain: blockchain}).epochInfo()
		event, active := info["active_confirmation_poc_event"].(map[string]any)
		require.True(t, active)
		require.Equal(t, epoch.blockHeight, event["trigger_height"])
		first, found, err := blockchain.PreservedNodes(t.Context())
		require.NoError(t, err)
		require.True(t, found)
		require.NotNil(t, first)
		require.Equal(t, epoch.blockHeight, first.EpisodeAnchorHeight)
		require.Len(t, first.Models, 1)
		require.Equal(t, testModelID, first.Models[0].ModelID)
		require.Len(t, first.Models[0].Participants, 1)
		require.Equal(t, blockchain.shape.participants[preservedIndex], first.Models[0].Participants[0].ParticipantID)

		blockchain.setConfirmationPoC(false)
		blockchain.moveToHeight(blockchain.snapshotEpoch().blockHeight + 1)
		blockchain.setConfirmationPoC(true)
		second, found, err := blockchain.PreservedNodes(t.Context())
		require.NoError(t, err)
		require.Falsef(t, found, "PreservedNodes(%d) = %+v, want no snapshot", blockchain.snapshotEpoch().blockHeight, second)
	})
}
