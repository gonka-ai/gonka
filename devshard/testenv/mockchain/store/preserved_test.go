package store

import (
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestPreservedSnapshotDoesNotShareMutableNodes(t *testing.T) {
	snapshot := &inferencetypes.PreservedNodesSnapshot{EpisodeAnchorHeight: 150, ModelPreservedNodes: []*inferencetypes.ModelPreservedNodes{
		{ModelId: "m", Participants: []*inferencetypes.ParticipantPreservedNodes{{ParticipantId: "p", NodeIds: []string{"n"}}}},
	}}
	st := New()
	st.SetPreservedNodesSnapshot(snapshot)
	snapshot.ModelPreservedNodes[0].Participants[0].NodeIds[0] = "changed"
	read := st.GetPreservedNodesSnapshot()
	require.Equal(t, "n", read.ModelPreservedNodes[0].Participants[0].NodeIds[0])
	read.ModelPreservedNodes[0].Participants[0].NodeIds[0] = "changed again"
	require.Equal(t, "n", st.GetPreservedNodesSnapshot().ModelPreservedNodes[0].Participants[0].NodeIds[0])
	replacement := New()
	replacement.Replace(st)
	st.SetPreservedNodesSnapshot(nil)
	require.NotNil(t, replacement.GetPreservedNodesSnapshot())
	replacement.Replace(New())
	require.Nil(t, replacement.GetPreservedNodesSnapshot())
}
