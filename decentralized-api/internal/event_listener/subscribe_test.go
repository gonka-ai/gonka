package event_listener

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// fakeNode answers the first subscribe the way CometBFT does.
func fakeNode(t *testing.T, reply string) string {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteMessage(websocket.TextMessage, []byte(reply))
		_, _, _ = c.ReadMessage()
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/websocket"
}

func dialFake(t *testing.T, reply string) *websocket.Conn {
	ws, _, err := websocket.DefaultDialer.Dial(fakeNode(t, reply), nil)
	require.NoError(t, err)
	t.Cleanup(func() { ws.Close() })
	return ws
}

func TestSubscribeToEventsAccepted(t *testing.T) {
	ws := dialFake(t, `{"jsonrpc":"2.0","id":"1","result":{}}`)
	require.NoError(t, subscribeToEvents(ws, 1, "tm.event='NewBlock'"))
}

func TestSubscribeToEventsRejectedWhenNodeIsFull(t *testing.T) {
	ws := dialFake(t, `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error","data":"max_subscription_clients 100 reached"}}`)
	err := subscribeToEvents(ws, 1, "tm.event='NewBlock'")
	require.Error(t, err)
	require.Contains(t, err.Error(), "max_subscription_clients")
}
