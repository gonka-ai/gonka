package transport

import (
	"context"
	"time"

	"devshard/heightsync"
	"devshard/host"
	"devshard/signing"
)

// See devshard/docs/peer-connections.md, "Which calls go over Connect".
type HostPeerClient interface {
	host.ExecutorClient
	HeightSyncRepair(ctx context.Context, req *heightsync.RepairRequest) (*heightsync.RepairResponse, error)
	CloneWithSigner(signer signing.Signer, timeout time.Duration) HostPeerClient
	Close()
}

func HTTPPeerClients(peers map[int]*HTTPClient) map[int]HostPeerClient {
	if peers == nil {
		return nil
	}
	out := make(map[int]HostPeerClient, len(peers))
	for k, v := range peers {
		out[k] = v
	}
	return out
}

func (c *HTTPClient) CloneWithSigner(signer signing.Signer, timeout time.Duration) HostPeerClient {
	return c.cloneWithSigner(signer, timeout)
}

func (c *RPCClient) CloneWithSigner(signer signing.Signer, timeout time.Duration) HostPeerClient {
	return c.cloneWithSigner(signer, timeout)
}

var (
	_ HostPeerClient = (*HTTPClient)(nil)
	_ HostPeerClient = (*RPCClient)(nil)

	_ host.ChallengeCatchUpPreparer   = (*HTTPClient)(nil)
	_ host.ChallengeCatchUpPreparer   = (*RPCClient)(nil)
	_ host.ChallengeReceiptWireSender = (*HTTPClient)(nil)
	_ host.ChallengeReceiptWireSender = (*RPCClient)(nil)
)
