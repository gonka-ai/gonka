package event_listener

import (
	"common/logging"
	"context"
	"decentralized-api/cosmosclient"
	"fmt"
	"log"
	"net/url"
	"sync"

	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/gorilla/websocket"
	"github.com/productscience/inference/x/inference/types"
)

func subscribeToEvents(ws *websocket.Conn, id uint32, query string) {
	subscribeMsg := fmt.Sprintf(`{"jsonrpc": "2.0", "method": "subscribe", "id": "%d", "params": ["%s"]}`, id, query)
	if err := ws.WriteMessage(websocket.TextMessage, []byte(subscribeMsg)); err != nil {
		logging.Error("Failed to subscribe to a websocket", types.EventProcessing, "error", err)
		log.Fatalf("Failed to subscribe to a websocket. %v", err)
	}
}

func getWebsocketUrl(chainNodeUrl string) string {
	u, err := url.Parse(chainNodeUrl)
	if err != nil {
		logging.Error("Error parsing URL", types.EventProcessing, "error", err)
		return ""
	}

	u.Scheme = "ws"
	u.Path = "/websocket"

	return u.String()
}

// statusClients keeps one RPC client per node URL: each new client is a new
// transport, so every status poll (per block and every 5s) opened a TCP connection.
var statusClients sync.Map

func getStatus(chainNodeUrl string) (*coretypes.ResultStatus, error) {
	c, ok := statusClients.Load(chainNodeUrl)
	if !ok {
		client, err := cosmosclient.NewRpcClient(chainNodeUrl)
		if err != nil {
			return nil, err
		}
		c, _ = statusClients.LoadOrStore(chainNodeUrl, client)
	}

	ctx, cancel := context.WithTimeout(context.Background(), hostEventRPCDeadline)
	defer cancel()
	return c.(*rpchttp.HTTP).Status(ctx)
}
