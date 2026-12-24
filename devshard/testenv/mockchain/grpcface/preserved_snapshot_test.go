package grpcface_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockchain/seed"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestPreservedSnapshotAdminToGRPC(t *testing.T) {
	st := seed.Defaults()
	client := startTestServer(t, st).InferenceQueryClient()
	admin := httptest.NewServer(adminface.NewServer(st, nil, nil).Handler())
	defer admin.Close()
	read := func() *inferencetypes.QueryPreservedNodesSnapshotResponse {
		result, err := client.PreservedNodesSnapshot(context.Background(), &inferencetypes.QueryPreservedNodesSnapshotRequest{})
		require.NoError(t, err)
		return result
	}
	post := func(body string, wantStatus int) {
		response, err := http.Post(admin.URL+"/testenv/preserved-snapshot", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, wantStatus, response.StatusCode)
	}
	require.False(t, read().Found)
	post(`{"snapshot":{"episode_anchor_height":150,"model_preserved_nodes":[{"model_id":"m","participants":[{"participant_id":"p0","node_ids":["n0"]}]}]}}`, http.StatusOK)
	result := read()
	require.True(t, result.Found)
	require.Equal(t, []string{"n0"}, result.Snapshot.ModelPreservedNodes[0].Participants[0].NodeIds)
	for _, body := range []string{`{`, `{"snapshot":{"episode_anchor_height":0}}`, `{"snapshot":{"episode_anchor_height":150,"model_preserved_nodes":[null]}}`, `{"snapshot":{"episode_anchor_height":150,"model_preserved_nodes":[{"model_id":"m","participants":[{"participant_id":"p0","node_ids":[""]}]}]}}`} {
		post(body, http.StatusBadRequest)
		require.Equal(t, int64(150), read().Snapshot.EpisodeAnchorHeight)
	}
	post(`{"snapshot":{"episode_anchor_height":200,"model_preserved_nodes":[]}}`, http.StatusOK)
	require.True(t, read().Found, "an explicitly empty preserved set differs from a missing snapshot")
	post(`{"snapshot":null}`, http.StatusOK)
	require.False(t, read().Found)
	require.Nil(t, read().Snapshot)
}
