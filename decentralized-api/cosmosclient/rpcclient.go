package cosmosclient

import (
	"context"
	"net"
	"net/http"
	"time"

	cmtthttp "github.com/cometbft/cometbft/rpc/client/http"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmtjson "github.com/cometbft/cometbft/rpc/jsonrpc/client"
)

// rpcDialTimeout bounds TCP/unix dials of the CometBFT HTTP client. A hung
// connect must fail so callers are not stuck before the first RPC byte.
const rpcDialTimeout = 5 * time.Second

type TendermintClient struct {
	ChainNodeUrl string
}

// NewRpcClient Can be used to query Block, Validators, and other data from the Cosmos SDK node.
func NewRpcClient(address string) (*cmtthttp.HTTP, error) {
	httpClient, err := cmtjson.DefaultHTTPClient(address)
	if err != nil {
		return nil, err
	}
	if tr, ok := httpClient.Transport.(*http.Transport); ok {
		dial := tr.Dial
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, rpcDialTimeout)
				defer cancel()
			}
			if dial == nil {
				d := net.Dialer{Timeout: rpcDialTimeout}
				return d.DialContext(ctx, network, addr)
			}
			type dialRes struct {
				conn net.Conn
				err  error
			}
			ch := make(chan dialRes, 1)
			go func() {
				conn, err := dial(network, addr)
				ch <- dialRes{conn, err}
			}()
			select {
			case r := <-ch:
				return r.conn, r.err
			case <-ctx.Done():
				go func() {
					r := <-ch
					if r.conn != nil {
						_ = r.conn.Close()
					}
				}()
				return nil, ctx.Err()
			}
		}
	}
	return cmtthttp.NewWithClient(address, "/websocket", httpClient)
}

func (c *TendermintClient) Status() (*coretypes.ResultStatus, error) {
	client, err := NewRpcClient(c.ChainNodeUrl)
	if err != nil {
		return nil, err
	}

	return client.Status(context.Background())
}
