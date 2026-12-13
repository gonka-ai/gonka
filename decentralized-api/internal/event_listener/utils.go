package event_listener

import (
	"common/logging"
	"context"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal/event_listener/chainevents"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/gorilla/websocket"
	"github.com/productscience/inference/x/inference/types"
)

// subscribeToEvents sends the subscribe request and waits for its reply. CometBFT
// rejects a subscription once max_subscription_clients is reached; that reply
// must not be mistaken for a live subscription.
func subscribeToEvents(ws *websocket.Conn, id uint32, query string) error {
	subscribeMsg := fmt.Sprintf(`{"jsonrpc": "2.0", "method": "subscribe", "id": "%d", "params": ["%s"]}`, id, query)
	if err := ws.WriteMessage(websocket.TextMessage, []byte(subscribeMsg)); err != nil {
		return fmt.Errorf("send subscribe: %w", err)
	}
	if err := ws.SetReadDeadline(time.Now().Add(subscribeReplyTimeout)); err != nil {
		return err
	}
	_, reply, err := ws.ReadMessage()
	if err != nil {
		return fmt.Errorf("read subscribe reply: %w", err)
	}
	var resp chainevents.JSONRPCResponse
	if err := json.Unmarshal(reply, &resp); err != nil {
		return fmt.Errorf("decode subscribe reply: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("subscribe rejected: %s %s", resp.Error.Message, resp.Error.Data)
	}
	return nil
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

func getStatus(chainNodeUrl string) (*coretypes.ResultStatus, error) {
	client, err := cosmosclient.NewRpcClient(chainNodeUrl)
	if err != nil {
		return nil, err
	}

	return client.Status(context.Background())
}
