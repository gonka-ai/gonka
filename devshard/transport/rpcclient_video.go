package transport

import (
	"context"
	"errors"
	"fmt"

	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
)

// openVideoReadMaxBytes bounds one piece of a video's opening. The other host sends at most 1 MiB in each.
const openVideoReadMaxBytes = 2 << 20

// OpenVideo asks the peer to open one step of its video and passes the message to write in pieces, which are not kept. Only a nil error means that the message is whole; ErrPeerPayloadUnanswered means that the peer gave no session. It never repeats the call: the caller knows whether write got anything.
func (c *RPCClient) OpenVideo(ctx context.Context, req *rpcpb.OpenVideoRequest, write func(piece []byte) error) error {
	if !c.Uses(EndpointPayload) {
		return errors.New("open video: rpc endpoint not opted in")
	}
	readyCtx, cancelReady := context.WithTimeout(ctx, chatReadyTimeout)
	defer cancelReady()
	if err := c.WaitReady(readyCtx); err != nil {
		if readyCtx.Err() != nil {
			return fmt.Errorf("open video: %w", ErrPeerPayloadUnanswered)
		}
		return fmt.Errorf("open video: %w", err)
	}
	isGRPC := c.grpcOn()
	client := rpcpbconnect.NewPayloadServiceClient(c.conn.httpFor(isGRPC), c.conn.cfg.connectBase(c.escrowID), maybeGRPC(connectClientOptions(openVideoReadMaxBytes), isGRPC)...)
	err := c.withPeerBudget(ctx, rpcpbconnect.PayloadServiceOpenVideoProcedure, func() error {
		request, err := tokenRequest(ctx, c, req)
		if err != nil {
			return err
		}
		stream, err := client.OpenVideo(ctx, request)
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		for stream.Receive() {
			if err := write(stream.Msg().GetData()); err != nil {
				return err
			}
		}
		return stream.Err()
	})
	if err != nil {
		return fmt.Errorf("open video: %w", err)
	}
	return nil
}
