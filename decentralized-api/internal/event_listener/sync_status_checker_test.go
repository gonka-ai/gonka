package event_listener

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"common/nodemanager/gen"
	"decentralized-api/apiconfig"
	"decentralized-api/nodemanager"

	"github.com/knadh/koanf/providers/rawbytes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSyncStatusChecker_HungStatusStallsWaitingGetHostEvents(t *testing.T) {
	origPoll := syncStatusPollInterval
	origDeadline := hostEventRPCDeadline
	syncStatusPollInterval = 20 * time.Millisecond
	hostEventRPCDeadline = 80 * time.Millisecond
	t.Cleanup(func() {
		syncStatusPollInterval = origPoll
		hostEventRPCDeadline = origDeadline
	})

	var hang atomic.Bool
	var polls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		if hang.Load() {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		writeCometStatus(t, w, r, 10)
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	cm := configManagerWithNodeURL(t, srv.URL)
	bo := NewBlockObserverWithClient(cm, newMockTmHTTPClient(0))
	bo.currentBlockHeight.Store(10)
	ring := apiconfig.NewHostEventRing(64, 1)
	feed := &HostEventFeed{bo: bo, ring: ring}
	feed.emitted.Store(10)
	el := &EventListener{
		configManager: cm,
		blockObserver: bo,
		feed:          feed,
	}
	el.nodeCaughtUp.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go el.startSyncStatusChecker(ctx)

	require.Eventually(t, func() bool { return polls.Load() >= 1 }, time.Second, 10*time.Millisecond)
	require.False(t, feed.Stalled())

	rpc := nodemanager.NewServer(nil, nil, nil,
		nodemanager.WithHostEventRing(ring),
		nodemanager.WithHostEventStatus(feed),
	)
	done := make(chan error, 1)
	go func() {
		_, err := rpc.GetHostEvents(context.Background(), &gen.GetHostEventsRequest{
			Subscribe:      []gen.HostEventKind{gen.HostEventKind_HOST_EVENT_KIND_BLOCK},
			Generation:     1,
			MaxWaitSeconds: 5,
		})
		done <- err
	}()

	hang.Store(true)

	select {
	case err := <-done:
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Contains(t, err.Error(), "height 11")
	case <-time.After(6 * time.Second):
		t.Fatal("GetHostEvents stayed blocked after the stub node stopped answering Status")
	}
	require.True(t, feed.Stalled())
	require.Equal(t, int64(10), feed.TipHeight())
	require.Equal(t, int64(10), feed.EmittedHeight())
}

func configManagerWithNodeURL(t *testing.T, url string) *apiconfig.ConfigManager {
	t.Helper()
	cm := &apiconfig.ConfigManager{
		KoanProvider: rawbytes.Provider([]byte("chain_node:\n  url: " + url + "\n")),
	}
	require.NoError(t, cm.Load())
	require.Equal(t, url, cm.GetChainNodeConfig().Url)
	return cm
}

func writeCometStatus(t *testing.T, w http.ResponseWriter, r *http.Request, height int64) {
	t.Helper()
	id := json.RawMessage(`1`)
	if r.Method == http.MethodPost {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal(body, &req) == nil && len(req.ID) > 0 {
			id = req.ID
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, err := w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":{"sync_info":{"latest_block_height":"` + strconv.FormatInt(height, 10) + `","earliest_block_height":"1","catching_up":false}}}`))
	require.NoError(t, err)
}
