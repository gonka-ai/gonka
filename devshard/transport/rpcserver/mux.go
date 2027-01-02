package rpcserver

import (
	"math"
	"net/http"

	"connectrpc.com/connect"

	"devshard/transport"
	"devshard/transport/rpcpb/rpcpbconnect"
)

const maxRecvBytes = transport.DefaultRPCReadMaxBytes

type muxConfig struct {
	gossip  *GossipHandler
	payload *PayloadHandler
}

type MuxOption func(*muxConfig)

func WithGossipService(h *GossipHandler) MuxOption {
	return func(c *muxConfig) { c.gossip = h }
}

func WithPayloadService(h *PayloadHandler) MuxOption {
	return func(c *muxConfig) { c.payload = h }
}

// See devshard/docs/rpc-admission.md, "Services and size limits".
func NewMux(auth *PeerAuthHandler, session *SessionHandler, opts ...MuxOption) http.Handler {
	if auth == nil {
		panic("rpcserver.NewMux: PeerAuthHandler is required")
	}
	var cfg muxConfig
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	unaryOpts := []connect.HandlerOption{
		connect.WithReadMaxBytes(maxRecvBytes),
		transport.WithGzipReadCap(maxRecvBytes),
		connect.WithCompressMinBytes(transport.MinGzipBodyBytes),
		connect.WithInterceptors(&sessionInterceptor{auth: auth}, &rateLimitInterceptor{auth: auth}),
	}
	largeOpts := []connect.HandlerOption{
		connect.WithReadMaxBytes(transport.DefaultRPCLargeReadMaxBytes),
		transport.WithGzipReadCap(transport.DefaultRPCLargeReadMaxBytes),
		connect.WithCompressMinBytes(transport.MinGzipBodyBytes),
		connect.WithInterceptors(&sessionInterceptor{auth: auth}, &rateLimitInterceptor{auth: auth}),
	}
	payloadOpts := []connect.HandlerOption{
		connect.WithReadMaxBytes(int(transport.DefaultMaxBodySize)),
		transport.WithGzipReadCap(int(transport.DefaultMaxBodySize)),
		connect.WithSendMaxBytes(transport.DefaultRPCPayloadSendMaxBytes),
		connect.WithCompressMinBytes(transport.MinGzipBodyBytes),
		connect.WithInterceptors(&sessionInterceptor{auth: auth}, &rateLimitInterceptor{auth: auth}),
	}
	chatOpts := []connect.HandlerOption{
		connect.WithReadMaxBytes(int(transport.DefaultMaxBodySize)),
		transport.WithGzipReadCap(int(transport.DefaultMaxBodySize)),
		connect.WithInterceptors(&sessionInterceptor{auth: auth}, &rateLimitInterceptor{auth: auth}),
		connect.WithCompressMinBytes(math.MaxInt),
	}
	implemented := map[string]struct{}{
		rpcpbconnect.PeerAuthServiceAttachProcedure: {},
		rpcpbconnect.PeerAuthServiceWatchProcedure:  {},
	}
	mux := http.NewServeMux()
	mux.Handle(rpcpbconnect.NewPeerAuthServiceHandler(auth, unaryOpts...))
	if session != nil {
		mux.Handle(splitSessionService(session, unaryOpts, largeOpts, chatOpts))
		for _, proc := range sessionUnaryProcedures() {
			implemented[proc] = struct{}{}
		}
		implemented[rpcpbconnect.SessionServiceChatProcedure] = struct{}{}
	} else {
		mux.Handle(rpcpbconnect.NewSessionServiceHandler(&rpcpbconnect.UnimplementedSessionServiceHandler{}, unaryOpts...))
	}
	if cfg.gossip != nil {
		mux.Handle(splitGossipService(cfg.gossip, unaryOpts, largeOpts))
		implemented[rpcpbconnect.GossipServiceNonceProcedure] = struct{}{}
		implemented[rpcpbconnect.GossipServiceTxsProcedure] = struct{}{}
	} else {
		mux.Handle(rpcpbconnect.NewGossipServiceHandler(&rpcpbconnect.UnimplementedGossipServiceHandler{}, unaryOpts...))
	}
	if cfg.payload != nil {
		mux.Handle(rpcpbconnect.NewPayloadServiceHandler(cfg.payload, payloadOpts...))
		implemented[rpcpbconnect.PayloadServiceGetPayloadProcedure] = struct{}{}
	} else {
		mux.Handle(rpcpbconnect.NewPayloadServiceHandler(&rpcpbconnect.UnimplementedPayloadServiceHandler{}, payloadOpts...))
	}
	return handshakeGate(auth, mux, implemented)
}

// See devshard/docs/rpc-admission.md, "Services and size limits".
func splitSessionService(session *SessionHandler, unaryOpts, largeOpts, chatOpts []connect.HandlerOption) (string, http.Handler) {
	pattern, small := rpcpbconnect.NewSessionServiceHandler(session, unaryOpts...)
	_, large := rpcpbconnect.NewSessionServiceHandler(session, largeOpts...)
	_, chat := rpcpbconnect.NewSessionServiceHandler(session, chatOpts...)
	largeSet := make(map[string]struct{}, len(sessionLargeProcedures()))
	for _, p := range sessionLargeProcedures() {
		largeSet[p] = struct{}{}
	}
	return pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == rpcpbconnect.SessionServiceChatProcedure {
			chat.ServeHTTP(w, r)
			return
		}
		if _, ok := largeSet[r.URL.Path]; ok {
			large.ServeHTTP(w, r)
			return
		}
		small.ServeHTTP(w, r)
	})
}

func splitGossipService(gossip *GossipHandler, unaryOpts, largeOpts []connect.HandlerOption) (string, http.Handler) {
	pattern, small := rpcpbconnect.NewGossipServiceHandler(gossip, unaryOpts...)
	_, large := rpcpbconnect.NewGossipServiceHandler(gossip, largeOpts...)
	return splitByProcedure(pattern, small, large, rpcpbconnect.GossipServiceTxsProcedure)
}

func splitByProcedure(pattern string, small, large http.Handler, largeProcs ...string) (string, http.Handler) {
	largeSet := make(map[string]struct{}, len(largeProcs))
	for _, p := range largeProcs {
		largeSet[p] = struct{}{}
	}
	return pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := largeSet[r.URL.Path]; ok {
			large.ServeHTTP(w, r)
			return
		}
		small.ServeHTTP(w, r)
	})
}

func sessionLargeProcedures() []string {
	return []string{
		rpcpbconnect.SessionServiceVerifyTimeoutProcedure,
		rpcpbconnect.SessionServiceVerifyErrorMissProcedure,
		rpcpbconnect.SessionServiceChallengeReceiptProcedure,
	}
}

func sessionUnaryProcedures() []string {
	return []string{
		rpcpbconnect.SessionServiceSeedHeightSyncProcedure,
		rpcpbconnect.SessionServiceRepairHeightSyncProcedure,
		rpcpbconnect.SessionServiceVerifyTimeoutProcedure,
		rpcpbconnect.SessionServiceVerifyErrorMissProcedure,
		rpcpbconnect.SessionServiceChallengeReceiptProcedure,
		rpcpbconnect.SessionServiceGetDiffsProcedure,
		rpcpbconnect.SessionServiceGetMempoolProcedure,
		rpcpbconnect.SessionServiceGetStateProcedure,
		rpcpbconnect.SessionServiceGetSignaturesProcedure,
	}
}

func AllProcedurePaths() []string {
	return []string{
		rpcpbconnect.PeerAuthServiceAttachProcedure,
		rpcpbconnect.PeerAuthServiceWatchProcedure,
		rpcpbconnect.SessionServiceChatProcedure,
		rpcpbconnect.SessionServiceSeedHeightSyncProcedure,
		rpcpbconnect.SessionServiceRepairHeightSyncProcedure,
		rpcpbconnect.SessionServiceVerifyTimeoutProcedure,
		rpcpbconnect.SessionServiceVerifyErrorMissProcedure,
		rpcpbconnect.SessionServiceChallengeReceiptProcedure,
		rpcpbconnect.SessionServiceGetDiffsProcedure,
		rpcpbconnect.SessionServiceGetMempoolProcedure,
		rpcpbconnect.SessionServiceGetStateProcedure,
		rpcpbconnect.SessionServiceGetSignaturesProcedure,
		rpcpbconnect.GossipServiceNonceProcedure,
		rpcpbconnect.GossipServiceTxsProcedure,
		rpcpbconnect.PayloadServiceGetPayloadProcedure,
	}
}
