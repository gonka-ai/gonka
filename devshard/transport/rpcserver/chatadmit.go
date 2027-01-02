package rpcserver

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"devshard/observability"
	"devshard/transport/rpcpb/rpcpbconnect"
)

// See devshard/docs/rpc-admission.md, "Streams and Chats".
type chatGate struct {
	auth *PeerAuthHandler
	peer string

	pending     bool
	pendingOnce sync.Once
	deadline    time.Time
	read        bool

	releaseSlot func()
	releaseOnce sync.Once
}

type chatGateKey struct{}

func withChatGate(ctx context.Context, g *chatGate) context.Context {
	return context.WithValue(ctx, chatGateKey{}, g)
}

func chatGateFromContext(ctx context.Context) *chatGate {
	g, _ := ctx.Value(chatGateKey{}).(*chatGate)
	return g
}

func openChatGate(ctx context.Context, auth *PeerAuthHandler, w http.ResponseWriter) (*chatGate, error) {
	peer := PeerFromContext(ctx)
	if err := auth.limiter.acquirePendingChat(ctx, peer); err != nil {
		observability.IncPeerRPCChatDropped(observability.PeerRPCChatDroppedPendingCap)
		return nil, err
	}
	g := &chatGate{auth: auth, peer: peer, pending: true}
	if d := auth.cfg.ChatReadTimeout; d > 0 {
		g.deadline = time.Now().Add(d)
		_ = setReadDeadline(w, g.deadline)
	}
	return g, nil
}

func (g *chatGate) finish() {
	g.releasePending()
	if !g.read && !g.deadline.IsZero() && !time.Now().Before(g.deadline) {
		observability.IncPeerRPCChatDropped(observability.PeerRPCChatDroppedReadTimeout)
	}
}

func (g *chatGate) releasePending() {
	if !g.pending {
		return
	}
	g.pendingOnce.Do(func() { g.auth.limiter.releasePendingChat(g.peer) })
}

func chatEnvelopeRead(ctx context.Context) {
	if g := chatGateFromContext(ctx); g != nil {
		g.read = true
	}
}

// See devshard/docs/rpc-admission.md, "Streams and Chats".
func admitChat(ctx context.Context) (release func(), err error) {
	g := chatGateFromContext(ctx)
	if g == nil || g.auth == nil {
		return func() {}, nil
	}
	auth := g.auth
	peer := PeerFromContext(ctx)
	procedure := rpcpbconnect.SessionServiceChatProcedure
	if err := auth.limiter.acquireStream(ctx, peer, procedure); err != nil {
		auth.observeRPC(ctx, procedure, peer, true, true, false, false)
		return nil, err
	}
	if err := auth.limiter.charge(ctx, peer, procedure); err != nil {
		auth.limiter.releaseStream(peer, procedure)
		auth.observeRPC(ctx, procedure, peer, true, false, false, false)
		return nil, err
	}
	auth.observeRPC(ctx, procedure, peer, false, false, false, false)
	g.releasePending()
	g.releaseSlot = func() { auth.limiter.releaseStream(peer, procedure) }
	return g.releaseChatSlot, nil
}

func (g *chatGate) releaseChatSlot() {
	if g == nil || g.releaseSlot == nil {
		return
	}
	g.releaseOnce.Do(g.releaseSlot)
}

func sendChatFrame(ctx context.Context, send func() error) error {
	g := chatGateFromContext(ctx)
	if g == nil || g.auth == nil || g.auth.cfg.ChatSendTimeout <= 0 {
		err := send()
		if err != nil {
			g.releaseChatSlot()
		}
		return err
	}
	d := g.auth.cfg.ChatSendTimeout
	start := time.Now()
	if err := writeDeadline(ctx, start.Add(d)); err != nil {
		return err
	}
	if err := send(); err != nil {
		if time.Since(start) >= d {
			observability.IncPeerRPCChatDropped(observability.PeerRPCChatDroppedSendTimeout)
		}
		g.releaseChatSlot()
		return err
	}
	return writeDeadline(ctx, time.Time{})
}

func setReadDeadline(w http.ResponseWriter, deadline time.Time) error {
	if w == nil {
		return nil
	}
	err := http.NewResponseController(w).SetReadDeadline(deadline)
	if err == nil || errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}
