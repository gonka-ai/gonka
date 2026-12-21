package loadtest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	commonchain "common/chain"
	gatewaychain "devshard/cmd/gateway/chain"
	"devshard/testenv/gatewayphase"
	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockchain/grpcface"
	"devshard/testenv/mockchain/seed"
	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Exercise runner HTTP writes and the real observer's gRPC reads while its participant cache stays warm.
func TestPoCSnapshotUpdatesWithCachedParticipants(t *testing.T) {
	ctx := context.Background()
	st := seed.Defaults()
	admin := httptest.NewServer(adminface.NewServer(st, nil, nil).Handler())
	defer admin.Close()
	grpcServer, listener, err := grpcface.NewInProcessServer(grpcface.Deps{Store: st})
	require.NoError(t, err)
	defer grpcServer.Stop()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	e := echo.New()
	schedule := gatewayphase.NewSchedule(nil)
	gatewayphase.Mount(e.Group(""), gatewayphase.Config{Schedule: schedule, Source: func(context.Context) (gatewayphase.State, error) {
		epoch := st.GetEpoch()
		return gatewayphase.State{BlockHeight: st.GetBlockHeight(), EpochIndex: epoch.Index, PoCStartBlockHeight: epoch.PocStartBlockHeight,
			Participants: []gatewayphase.Participant{
				{Address: "p0", Models: []string{"test-model"}}, {Address: "p1", Models: []string{"test-model"}},
			}}, nil
	}})
	var participantReads atomic.Int64
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/epochs/current/participants" {
			participantReads.Add(1)
		}
		e.ServeHTTP(w, r)
	}))
	defer public.Close()
	observer, err := gatewaychain.NewPhaseObserver(gatewaychain.ObserverConfig{PublicAPIBaseURL: public.URL,
		Chain: gatewaychain.NewGRPCChain(commonchain.NewFromConn(conn), "gonka-test"), PollInterval: 100 * time.Millisecond, VersionsPollInterval: time.Hour})
	require.NoError(t, err)
	observer.Start(ctx)
	defer observer.Stop()
	require.Eventually(t, func() bool { return len(observer.Snapshot().CurrentWeights) == 2 }, 5*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 1, participantReads.Load())

	mocks := httpMockControl{client: public.Client(), chainURL: admin.URL, dapiURL: public.URL}
	for i, kind := range []string{"poc", "cpoc"} {
		preserved := []string{"p0", "p1"}[i]
		st.SetBlockHeight(int64(200 + i*100))
		event := plannedEvent{Event: Event{Params: map[string]any{"kind": kind}}, pocModels: []string{"test-model"}, pocPreserved: []string{preserved}}
		apply, revert := pocWindowSteps(event, mocks)
		require.NoError(t, apply(ctx))
		snapshot := st.GetPreservedNodesSnapshot()
		require.Equal(t, int64(200+i*100), snapshot.EpisodeAnchorHeight)
		assertPreserved := func() bool {
			state := observer.Snapshot()
			return state.RequestsBlocked && len(state.Preserved) == 1 && state.Preserved[0] == preserved && state.CurrentWeights[preserved] == 10_000_000
		}
		require.Eventually(t, assertPreserved, 5*time.Second, 20*time.Millisecond)
		if i == 0 {
			wrong := *snapshot
			wrong.EpisodeAnchorHeight--
			require.NoError(t, mocks.ChainPreservedSnapshot(ctx, &wrong))
			require.Eventually(t, func() bool {
				state := observer.Snapshot()
				return state.RequestsBlocked && state.CurrentWeights["p0"] == 0 && state.CurrentWeights["p1"] == 0
			}, 5*time.Second, 20*time.Millisecond)
			require.NoError(t, mocks.ChainPreservedSnapshot(ctx, snapshot))
			require.Eventually(t, assertPreserved, 5*time.Second, 20*time.Millisecond)
		}

		// Moving blocks must not change the episode anchor, especially the cPoC trigger height.
		st.SetBlockHeight(int64(210 + i*100))
		require.Never(t, func() bool { return !assertPreserved() }, 300*time.Millisecond, 20*time.Millisecond)
		require.NoError(t, revert(ctx))
		require.Nil(t, st.GetPreservedNodesSnapshot())
		require.Eventually(t, func() bool {
			state := observer.Snapshot()
			return !state.RequestsBlocked && len(state.CurrentWeights) == 2
		}, 5*time.Second, 20*time.Millisecond)
		require.EqualValues(t, 1, participantReads.Load(), "PoC snapshots must work without refetching participants")
	}
}

func TestPoCSnapshotPublicationAndCleanupOrder(t *testing.T) {
	f := &fakeEventCalls{}
	event := plannedEvent{Event: Event{Params: map[string]any{}}, pocModels: []string{"m"}, pocPreserved: []string{"p0"}, pocHosts: []string{"h1"}}
	apply, revert := pocWindowSteps(event, f)
	require.NoError(t, apply(context.Background()))
	calls := f.Calls()
	require.Equal(t, "chain_height", calls[0])
	require.True(t, strings.HasPrefix(calls[1], "preserved_snapshot {"))
	var payload inferencetypes.PreservedNodesSnapshot
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(calls[1], "preserved_snapshot ")), &payload))
	require.Equal(t, gatewayphase.ParticipantNodeID("p0"), payload.ModelPreservedNodes[0].Participants[0].NodeIds[0])
	require.True(t, strings.HasPrefix(calls[len(calls)-1], "phase ["))
	require.NoError(t, revert(context.Background()))
	cleanup := f.Calls()[len(calls):]
	require.Equal(t, []string{"phase null", "challenge h1 false", "preserved_snapshot null"}, cleanup)

	f = &fakeEventCalls{fail: map[string]error{"phase null": errors.New("phase reset failed")}}
	_, revert = pocWindowSteps(event, f)
	require.ErrorContains(t, revert(context.Background()), "phase reset failed")
	require.NotContains(t, f.Calls(), "preserved_snapshot null")
}
