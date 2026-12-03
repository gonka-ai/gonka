package rpcserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"devshard/observability"
	"devshard/transport/rpcpb/rpcpbconnect"
)

// chatGate is one Chat's admission state. handshakeGate counts the Chat as
// pending and arms the read deadline before Connect reads the envelope.
// The stream slot and the weight are taken by admitChat, after the owner
// check, so a slot member or an unread envelope never holds a Chat slot.
type chatGate struct {
	auth *PeerAuthHandler
	peer string

	ticket      *pendingTicket
	pending     bool
	pendingOnce sync.Once
	deadline    time.Time
	read        bool

	w      http.ResponseWriter
	wMu    sync.Mutex
	closed bool

	// releaseSlot frees the Chat stream slot. releaseOnce makes the send
	// path and Chat's defer safe to both call it.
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

// openChatGate runs in handshakeGate, before Connect reads the envelope.
// The caller must defer finish.
func openChatGate(ctx context.Context, auth *PeerAuthHandler, w http.ResponseWriter) (*chatGate, error) {
	escrow := EscrowIDFromContext(ctx)
	lane := laneOwner
	if auth.cfg.ChatOwner != nil {
		switch auth.chatOwner(escrow, PeerFromContext(ctx)) {
		case ChatOwnerNo:
			_ = setReadDeadline(w, time.Now())
			observability.IncPeerRPCChatDropped(observability.PeerRPCChatDroppedNotOwner)
			recordChatNoReceipt(ctx, rpcChatRoute, escrow, observability.ReasonOwnerErr)
			return nil, permissionDenied("restricted to escrow owner")
		case ChatOwnerStranger:
			lane = laneStranger
		}
	}
	peer := PeerFromContext(ctx)
	g := &chatGate{auth: auth, peer: peer, w: w}
	if d := auth.cfg.ChatReadTimeout; d > 0 {
		g.deadline = time.Now().Add(d)
		_ = setReadDeadline(w, g.deadline)
	}
	ticket, err := auth.limiter.acquirePendingChat(ctx, peer, lane, g.evict)
	if err != nil {
		_ = setReadDeadline(w, time.Now())
		observability.IncPeerRPCChatDropped(observability.PeerRPCChatDroppedPendingCap)
		return nil, err
	}
	g.ticket = ticket
	g.pending = true
	return g, nil
}

// finish runs when the Chat request ends. A Chat that never reached
// SessionHandler.Chat after its read deadline is a read timeout.
func (g *chatGate) finish() {
	g.wMu.Lock()
	g.closed = true
	g.wMu.Unlock()
	g.releasePending()
	if !g.read && !g.wasCut() && !g.deadline.IsZero() && !time.Now().Before(g.deadline) {
		observability.IncPeerRPCChatDropped(observability.PeerRPCChatDroppedReadTimeout)
	}
}

func (g *chatGate) releasePending() {
	if !g.pending {
		return
	}
	g.pendingOnce.Do(func() { g.auth.limiter.releasePendingChat(g.ticket) })
}

func (g *chatGate) wasCut() bool {
	return g != nil && g.pending && g.auth.limiter.pendingCut(g.ticket)
}

func (g *chatGate) evict() {
	g.wMu.Lock()
	defer g.wMu.Unlock()
	if g.closed {
		return
	}
	_ = setReadDeadline(g.w, time.Now())
}

func chatCutError(ctx context.Context, err error) error {
	if err != nil && chatGateFromContext(ctx).wasCut() {
		return chatPreempted()
	}
	return err
}

func chatPreempted() error {
	return rateLimitExhausted("too many pending chats", time.Second)
}

type chatGateBody struct {
	io.ReadCloser
	gate *chatGate
}

func (b *chatGateBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && b.gate.wasCut() {
		return n, chatPreempted()
	}
	return n, err
}

// chatEnvelopeRead marks that Connect has read the envelope, so finish does
// not count this Chat as a read timeout. The read deadline can stay armed:
// it only fails reads of a body that is already at EOF.
func chatEnvelopeRead(ctx context.Context) error {
	g := chatGateFromContext(ctx)
	if g == nil {
		return nil
	}
	g.read = true
	if g.pending && !g.auth.limiter.pinPendingChat(g.ticket) {
		return chatPreempted()
	}
	return nil
}

// admitChat takes the Chat stream slot, then the weight, for a peer that
// passed the owner check. A stream-cap refusal does not spend weight.
// release frees the slot. Chat calls it when the handler returns, and
// sendChatFrame calls it when the stream stops accepting frames. Both are
// safe: the slot is released once.
func admitChat(ctx context.Context) (release func(), err error) {
	g := chatGateFromContext(ctx)
	if g == nil || g.auth == nil {
		return func() {}, nil
	}
	auth := g.auth
	peer := PeerFromContext(ctx)
	procedure := rpcpbconnect.SessionServiceChatProcedure
	if g.pending && !auth.limiter.claimPendingChat(g.ticket) {
		return nil, chatPreempted()
	}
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

// releaseChatSlot frees this Chat's stream slot. A second call is a no-op,
// so a failed send and the handler's defer do not drop a sibling's slot.
func (g *chatGate) releaseChatSlot() {
	if g == nil || g.releaseSlot == nil {
		return
	}
	g.releaseOnce.Do(g.releaseSlot)
}

// sendChatFrame bounds one ChatFrame send by ChatSendTimeout. The deadline
// is cleared after Send so time spent waiting on the model is not counted.
// A failed Send is a stream that will not deliver another frame. The Chat
// slot is released then. ServeInference may keep running the generation.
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
