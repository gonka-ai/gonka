package rpcserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"

	"devshard/storage"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
)

const (
	rpcGetPayloadRoute = "rpc_get_payload"
	rpcOpenVideoRoute  = "rpc_open_video"
)

// GetPayloadFunc is HostManager.ServeRPCGetPayload. Lookup and group
// membership are already checked; srv is the resolved session.
type GetPayloadFunc func(ctx context.Context, srv SessionCore, peer string, req *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error)

// UnboundGetPayloadFunc serves GetPayload when this host has no session row.
// The implementation loads the chain roster; it must not CreateSession.
type UnboundGetPayloadFunc func(ctx context.Context, peer string, req *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error)

// OpenVideoFunc is HostManager.ServeOpenVideo. Lookup and group membership are already checked. send passes on one piece of the message; an error returned after it breaks the stream off.
type OpenVideoFunc func(ctx context.Context, srv SessionCore, req *rpcpb.OpenVideoRequest, send func(piece []byte) error) error

// PayloadHandler implements PayloadService. opening holds the peers with a running OpenVideo.
type PayloadHandler struct {
	rpcpbconnect.UnimplementedPayloadServiceHandler
	sessionResolver
	serve   GetPayloadFunc
	unbound UnboundGetPayloadFunc

	openVideo OpenVideoFunc
	opening   sync.Map
}

func NewPayloadHandler(lookup SessionLookup, serve GetPayloadFunc) *PayloadHandler {
	return &PayloadHandler{sessionResolver: newSessionResolver(lookup), serve: serve}
}

// SetUnboundGetPayload enables the chain-roster path when SessionServerExisting misses.
func (h *PayloadHandler) SetUnboundGetPayload(fn UnboundGetPayloadFunc) {
	if h == nil {
		return
	}
	h.unbound = fn
}

// SetOpenVideo enables OpenVideo, which is unimplemented without it.
func (h *PayloadHandler) SetOpenVideo(fn OpenVideoFunc) {
	h.openVideo = fn
}

// openVideoTime ends a call whose ML node hangs or whose caller has stopped reading.
const openVideoTime = 5 * time.Minute

// OpenVideo serves one call at a time per peer: an opening may be 512 MiB, and it keeps the ML node busy.
func (h *PayloadHandler) OpenVideo(ctx context.Context, req *connect.Request[rpcpb.OpenVideoRequest], stream *connect.ServerStream[rpcpb.OpenVideoChunk]) error {
	if h.openVideo == nil {
		return unimplementedCore()
	}
	peer, _, srv, err := h.resolve(ctx, rpcOpenVideoRoute)
	if err != nil {
		return err
	}
	if err := requireGroupMember(srv, peer); err != nil {
		return err
	}
	if _, isOpening := h.opening.LoadOrStore(peer, true); isOpening {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("the peer is already opening a video"))
	}
	defer h.opening.Delete(peer)

	ctx, cancel := context.WithTimeout(ctx, openVideoTime)
	defer cancel()
	// Ending the context does not wake a blocked write.
	if err := writeDeadline(ctx, time.Now().Add(openVideoTime)); err != nil {
		return err
	}
	defer func() { _ = writeDeadline(ctx, time.Time{}) }()
	return h.openVideo(ctx, srv, req.Msg, func(piece []byte) error {
		return stream.Send(&rpcpb.OpenVideoChunk{Data: piece})
	})
}

func (h *PayloadHandler) GetPayload(ctx context.Context, req *connect.Request[rpcpb.GetPayloadRequest]) (*connect.Response[rpcpb.GetPayloadResponse], error) {
	if h.serve == nil {
		return nil, unimplementedCore()
	}
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("nil request"))
	}
	if h.unbound == nil {
		return h.getPayloadBound(ctx, req)
	}
	return h.getPayloadWithRoster(ctx, req)
}

func (h *PayloadHandler) getPayloadBound(ctx context.Context, req *connect.Request[rpcpb.GetPayloadRequest]) (*connect.Response[rpcpb.GetPayloadResponse], error) {
	peer, _, srv, err := h.resolve(ctx, rpcGetPayloadRoute)
	if err != nil {
		return nil, err
	}
	if err := requireGroupMember(srv, peer); err != nil {
		return nil, err
	}
	return h.finishGetPayload(ctx, srv, peer, req)
}

func (h *PayloadHandler) getPayloadWithRoster(ctx context.Context, req *connect.Request[rpcpb.GetPayloadRequest]) (*connect.Response[rpcpb.GetPayloadResponse], error) {
	peer, escrow, err := requirePeer(ctx)
	if err != nil {
		return nil, err
	}
	if h.lookup == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("session lookup not configured"))
	}
	srv, serr := h.lookup.SessionServerExisting(escrow)
	if serr == nil && srv != nil {
		recordRPCSessionResolution(ctx, rpcGetPayloadRoute, escrow, nil)
		if !srv.AllowsSender(peer) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("peer is not a known participant"))
		}
		if err := requireGroupMember(srv, peer); err != nil {
			return nil, err
		}
		return h.finishGetPayload(ctx, srv, peer, req)
	}
	if serr != nil && !errors.Is(serr, storage.ErrSessionNotFound) {
		recordRPCSessionResolution(ctx, rpcGetPayloadRoute, escrow, serr)
		return nil, mapAllowError(serr)
	}
	recordRPCSessionResolution(ctx, rpcGetPayloadRoute, escrow, storage.ErrSessionNotFound)
	resp, err := h.unbound(ctx, peer, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (h *PayloadHandler) finishGetPayload(ctx context.Context, srv SessionCore, peer string, req *connect.Request[rpcpb.GetPayloadRequest]) (*connect.Response[rpcpb.GetPayloadResponse], error) {
	resp, err := h.serve(ctx, srv, peer, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}
