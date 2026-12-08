package rpcserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	devtest "devshard/internal/testutil"
	"devshard/observability"
	"devshard/signing"
	"devshard/transport"
	"devshard/transport/rpcpb/rpcpbconnect"
)

func keys(t *testing.T, n int) []*signing.Secp256k1Signer {
	t.Helper()
	out := make([]*signing.Secp256k1Signer, n)
	for i := range out {
		out[i] = devtest.MustGenerateKey(t)
	}
	return out
}

func waitCounter(t *testing.T, c prometheus.Collector, before, delta float64) {
	t.Helper()
	require.Eventually(t, func() bool {
		return promtest.ToFloat64(c)-before == delta
	}, 3*time.Second, 5*time.Millisecond, "want counter delta %v", delta)
}

func TestChat_KnownNonOwnerRefusedBeforeEnvelope(t *testing.T) {
	eachChatProto(t, testChatKnownNonOwnerRefusedBeforeEnvelope)
}

func testChatKnownNonOwnerRefusedBeforeEnvelope(t *testing.T, h2c bool) {
	owner := devtest.MustGenerateKey(t)
	e := startLimitEnvProto(t, h2c, PeerAuthConfig{
		Heartbeat:       time.Hour,
		ChatReadTimeout: time.Hour,
		ChatOwner: func(escrowID, peer string) ChatOwnerVerdict {
			if escrowID != testEscrowID {
				return ChatOwnerStranger
			}
			if peer == owner.Address() {
				return ChatOwnerYes
			}
			return ChatOwnerNo
		},
	}, stubLookup{core: ownerChatCore{owner: owner.Address()}})
	counter := observability.PeerRPCChatDroppedForTest(observability.PeerRPCChatDroppedNotOwner)
	before := promtest.ToFloat64(counter)

	members := keys(t, 4)
	for i, k := range members {
		token := e.attachPeer(t, k, []byte(fmt.Sprintf("chat-not-owner-attach-%06d", i))).SessionToken
		done, _ := stalledChat(t, e, token)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("a known non-owner must get its refusal while the upload is still open")
		}
		waitCounter(t, counter, before, float64(i+1))
		waitChatCounts(t, e.auth.limiter, 0, 0)
	}

	refused, err := e.session.Chat(context.Background(), withSession(connect.NewRequest(signedChat(t, members[0])), e.attachPeer(t, members[0], []byte("chat-not-owner-attach-again")).SessionToken))
	require.NoError(t, err)
	require.False(t, refused.Receive())
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(refused.Err()), "%v", refused.Err())
	_ = refused.Close()

	ownerToken := e.attachPeer(t, owner, []byte("chat-not-owner-owner-attach")).SessionToken
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	chat, err := e.session.Chat(ctx, withSession(connect.NewRequest(signedChat(t, owner)), ownerToken))
	require.NoError(t, err)
	require.True(t, chat.Receive(), "the owner is admitted: %v", chat.Err())
	cancel()
	_ = chat.Close()
	waitChatCounts(t, e.auth.limiter, 0, 0)
}

func TestChat_ColdAndWarmKeysFillingPendingDoNotRefuseOwner(t *testing.T) {
	owner := devtest.MustGenerateKey(t)
	members := keys(t, 4)
	e := startLimitEnv(t, PeerAuthConfig{
		Heartbeat:       time.Hour,
		ChatReadTimeout: time.Hour,
		ChatOwner: func(_, peer string) ChatOwnerVerdict {
			if peer == owner.Address() {
				return ChatOwnerYes
			}
			return ChatOwnerNo
		},
	}, stubLookup{core: ownerChatCore{owner: owner.Address()}})
	e.auth.limiter.maxPendingTotal = 4
	e.auth.limiter.maxPendingPerPeer = 1
	counter := observability.PeerRPCChatDroppedForTest(observability.PeerRPCChatDroppedNotOwner)
	before := promtest.ToFloat64(counter)

	n := 0
	for i, k := range members {
		token := e.attachPeer(t, k, []byte(fmt.Sprintf("chat-fill-member-attach-%04d", i))).SessionToken
		for j := 0; j < 4; j++ {
			_, _ = stalledChat(t, e, token)
			n++
			waitCounter(t, counter, before, float64(n))
		}
	}
	waitChatCounts(t, e.auth.limiter, 0, 0)

	ownerToken := e.attachPeer(t, owner, []byte("chat-fill-owner-attach-0001")).SessionToken
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	chat, err := e.session.Chat(ctx, withSession(connect.NewRequest(signedChat(t, owner)), ownerToken))
	require.NoError(t, err)
	require.True(t, chat.Receive(), "members cannot refuse the owner: %v", chat.Err())
	cancel()
	_ = chat.Close()
}

type stalledResult struct {
	status int
	body   string
}

func stalledChatResult(t *testing.T, e limitEnv, token []byte) <-chan stalledResult {
	t.Helper()
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, e.url+rpcpbconnect.SessionServiceChatProcedure, pr)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/connect+proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	SetSessionHeader(req.Header, token)
	ch := make(chan stalledResult, 1)
	go func() {
		resp, err := e.client.Do(req)
		if err != nil {
			ch <- stalledResult{body: err.Error()}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ch <- stalledResult{status: resp.StatusCode, body: string(b)}
	}()
	t.Cleanup(func() { _ = pw.Close() })
	return ch
}

func requirePreemptedResponse(t *testing.T, ch <-chan stalledResult) {
	t.Helper()
	select {
	case r := <-ch:
		require.Contains(t, r.body, "resource_exhausted", "status %d: %s", r.status, r.body)
		require.Contains(t, r.body, "too many pending chats", "a cut Chat is a quota refusal the client refunds")
	case <-time.After(3 * time.Second):
		t.Fatal("a cut Chat must end while its upload is still open")
	}
}

func TestChat_OwnerPreemptsUnreadNonOwnerChats(t *testing.T) {
	eachChatProto(t, testChatOwnerPreemptsUnreadNonOwnerChats)
}

func testChatOwnerPreemptsUnreadNonOwnerChats(t *testing.T, h2c bool) {
	owner := devtest.MustGenerateKey(t)
	strangers := keys(t, 2)
	e := startLimitEnvProto(t, h2c, PeerAuthConfig{
		Heartbeat:       time.Hour,
		ChatReadTimeout: time.Hour,
		ChatOwner: func(_, peer string) ChatOwnerVerdict {
			if peer == owner.Address() {
				return ChatOwnerYes
			}
			return ChatOwnerStranger
		},
	}, stubLookup{core: ownerChatCore{owner: owner.Address()}})
	e.auth.limiter.maxPendingTotal = 2
	preempted := observability.PeerRPCChatDroppedForTest(observability.PeerRPCChatDroppedPreempted)
	before := promtest.ToFloat64(preempted)

	var stalls []<-chan stalledResult
	for i, k := range strangers {
		token := e.attachPeer(t, k, []byte(fmt.Sprintf("chat-preempt-stranger-%04d", i))).SessionToken
		stalls = append(stalls, stalledChatResult(t, e, token))
		waitChatCounts(t, e.auth.limiter, i+1, 0)
	}

	third := devtest.MustGenerateKey(t)
	thirdToken := e.attachPeer(t, third, []byte("chat-preempt-stranger-extra")).SessionToken
	refused, err := e.session.Chat(context.Background(), withSession(connect.NewRequest(signedChat(t, third)), thirdToken))
	require.NoError(t, err)
	require.False(t, refused.Receive())
	requireResourceExhausted(t, refused.Err(), "too many pending chats")
	_ = refused.Close()

	ownerToken := e.attachPeer(t, owner, []byte("chat-preempt-owner-0000001")).SessionToken
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	chat, err := e.session.Chat(ctx, withSession(connect.NewRequest(signedChat(t, owner)), ownerToken))
	require.NoError(t, err)
	require.True(t, chat.Receive(), "a full pool of lower-ranked Chats must not refuse a proven owner: %v", chat.Err())
	requirePreemptedResponse(t, stalls[0])
	select {
	case r := <-stalls[1]:
		t.Fatalf("only the oldest stranger is cut: %+v", r)
	default:
	}
	waitCounter(t, preempted, before, 1)
	cancel()
	_ = chat.Close()
	waitChatCounts(t, e.auth.limiter, 1, 0)
}

func TestChat_TicketCutAfterEnvelopeReadStopsTheChat(t *testing.T) {
	ctx := context.Background()
	l := newChannelLimiter(transport.ChannelLimitConfig{}.WithDefaults(), time.Now)
	l.maxPendingTotal = 1
	cut := &chatGate{auth: &PeerAuthHandler{limiter: l}, peer: "gonka1a"}
	tk, err := l.acquirePendingChat(ctx, "gonka1a", laneStranger, cut.evict)
	require.NoError(t, err)
	cut.ticket, cut.pending = tk, true
	_, err = l.acquirePendingChat(ctx, "gonka1owner", laneOwner, nil)
	require.NoError(t, err)
	require.True(t, cut.wasCut())
	err = chatEnvelopeRead(withChatGate(ctx, cut))
	requireResourceExhausted(t, err, "too many pending chats")
}

func TestChat_ResolvingChatCutStopsBeforeInference(t *testing.T) {
	ctx := context.Background()
	l := newChannelLimiter(transport.ChannelLimitConfig{}.WithDefaults(), time.Now)
	l.maxPendingTotal = 1
	auth := &PeerAuthHandler{limiter: l}
	resolving := &chatGate{auth: auth, peer: "gonka1a"}
	tk, err := l.acquirePendingChat(ctx, "gonka1a", laneStranger, resolving.evict)
	require.NoError(t, err)
	resolving.ticket, resolving.pending = tk, true
	gctx := withPeer(withChatGate(ctx, resolving), "gonka1a")
	require.NoError(t, chatEnvelopeRead(gctx))

	owner, err := l.acquirePendingChat(ctx, "gonka1owner", laneOwner, nil)
	require.NoError(t, err, "a Chat still resolving its escrow does not hold off a proven owner")
	require.True(t, resolving.wasCut())
	_, err = admitChat(gctx)
	requireResourceExhausted(t, err, "too many pending chats")
	require.Equal(t, chatPreempted().Error(), chatCutError(gctx, errors.New("lookup failed")).Error())
	l.streamMu.Lock()
	require.Equal(t, 1, l.drainingChats)
	l.streamMu.Unlock()
	resolving.finish()
	l.streamMu.Lock()
	require.Zero(t, l.drainingChats, "a cut Chat stops counting once its request ends")
	l.streamMu.Unlock()
	l.releasePendingChat(owner)
	p, c := chatCounts(l)
	require.Zero(t, p)
	require.Zero(t, c, "the cut Chat never took a stream slot")

	l.maxDrainingChats = 0
	again := &chatGate{auth: auth, peer: "gonka1b"}
	tk, err = l.acquirePendingChat(ctx, "gonka1b", laneStranger, again.evict)
	require.NoError(t, err)
	again.ticket, again.pending = tk, true
	require.NoError(t, chatEnvelopeRead(withChatGate(ctx, again)))
	_, err = l.acquirePendingChat(ctx, "gonka1owner", laneOwner, nil)
	require.Error(t, err, "cut Chats still finishing their lookup are bounded")
	again.finish()
}

func TestChannelLimit_OwnerNeverCutsItsOwnChat(t *testing.T) {
	ctx := context.Background()
	l := newChannelLimiter(transport.ChannelLimitConfig{}.WithDefaults(), time.Now)
	l.maxPendingTotal = 2
	var evicted []string
	note := func(name string) func() { return func() { evicted = append(evicted, name) } }
	_, err := l.acquirePendingChat(ctx, "gonka1gateway", laneStranger, note("own"))
	require.NoError(t, err)
	_, err = l.acquirePendingChat(ctx, "gonka1other", laneStranger, note("other"))
	require.NoError(t, err)
	_, err = l.acquirePendingChat(ctx, "gonka1gateway", laneOwner, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"other"}, evicted)
	_, err = l.acquirePendingChat(ctx, "gonka1gateway", laneOwner, nil)
	require.Error(t, err, "with only its own Chats left the owner is refused")
	require.Equal(t, []string{"other"}, evicted)
}

type blockingOwnerLookup struct {
	stubLookup
	blocked string
	entered chan struct{}
	release chan struct{}
}

func (b blockingOwnerLookup) SessionForOwner(id, addr string) (SessionCore, error) {
	if addr == b.blocked {
		b.entered <- struct{}{}
		<-b.release
	}
	return b.stubLookup.SessionForOwner(id, addr)
}

func TestChat_OwnerCutsChatResolvingItsEscrow(t *testing.T) {
	eachChatProto(t, testChatOwnerCutsChatResolvingItsEscrow)
}

func testChatOwnerCutsChatResolvingItsEscrow(t *testing.T, h2c bool) {
	owner := devtest.MustGenerateKey(t)
	stranger := devtest.MustGenerateKey(t)
	lookup := blockingOwnerLookup{
		stubLookup: stubLookup{core: ownerChatCore{owner: owner.Address()}},
		blocked:    stranger.Address(),
		entered:    make(chan struct{}, 1),
		release:    make(chan struct{}),
	}
	e := startLimitEnvProto(t, h2c, PeerAuthConfig{
		Heartbeat:       time.Hour,
		ChatReadTimeout: time.Hour,
		ChatOwner: func(_, peer string) ChatOwnerVerdict {
			if peer == owner.Address() {
				return ChatOwnerYes
			}
			return ChatOwnerStranger
		},
	}, lookup)
	e.auth.limiter.maxPendingTotal = 1
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(lookup.release) }) }
	t.Cleanup(unblock)

	strangerToken := e.attachPeer(t, stranger, []byte("chat-resolving-stranger-01")).SessionToken
	done := make(chan error, 1)
	go func() {
		s, err := e.session.Chat(context.Background(), withSession(connect.NewRequest(signedChat(t, stranger)), strangerToken))
		if err != nil {
			done <- err
			return
		}
		s.Receive()
		done <- s.Err()
		_ = s.Close()
	}()
	select {
	case <-lookup.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the stranger Chat must reach owner resolution")
	}

	ownerToken := e.attachPeer(t, owner, []byte("chat-resolving-owner-00001")).SessionToken
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	chat, err := e.session.Chat(ctx, withSession(connect.NewRequest(signedChat(t, owner)), ownerToken))
	require.NoError(t, err)
	require.True(t, chat.Receive(), "a Chat stuck resolving its escrow must not refuse a proven owner: %v", chat.Err())

	unblock()
	select {
	case err := <-done:
		requireResourceExhausted(t, err, "too many pending chats")
	case <-time.After(3 * time.Second):
		t.Fatal("the cut Chat must end once its lookup returns")
	}
	cancel()
	_ = chat.Close()
	waitChatCounts(t, e.auth.limiter, 0, 0)
	e.auth.limiter.streamMu.Lock()
	require.Zero(t, e.auth.limiter.drainingChats)
	e.auth.limiter.streamMu.Unlock()
}

type deadlineRecorder struct {
	http.ResponseWriter
	limiter *channelLimiter
	mu      sync.Mutex
	last    time.Time
	late    bool
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	queued := 0
	if q := d.limiter.pendingUnread[laneStranger]; q != nil {
		queued = q.Len()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if t.After(time.Now()) && queued > 0 {
		d.late = true
	}
	d.last = t
	return nil
}

func TestChat_CutDeadlineIsNotOverwrittenByTheReadDeadline(t *testing.T) {
	auth := newTestAuth(PeerAuthConfig{
		ChatReadTimeout: time.Hour,
		ChatOwner: func(_, peer string) ChatOwnerVerdict {
			if peer == "gonka1owner" {
				return ChatOwnerYes
			}
			return ChatOwnerStranger
		},
	})
	auth.limiter.maxPendingTotal = 1
	ctx := WithEscrowID(context.Background(), testEscrowID)
	victimW := &deadlineRecorder{ResponseWriter: httptest.NewRecorder(), limiter: auth.limiter}
	victim, err := openChatGate(withPeer(ctx, "gonka1stranger"), auth, victimW)
	require.NoError(t, err)
	t.Cleanup(victim.finish)
	victimW.mu.Lock()
	require.False(t, victimW.late, "the read deadline is armed before the ticket can be cut")
	victimW.mu.Unlock()

	owner, err := openChatGate(withPeer(ctx, "gonka1owner"), auth, &deadlineRecorder{ResponseWriter: httptest.NewRecorder(), limiter: auth.limiter})
	require.NoError(t, err)
	t.Cleanup(owner.finish)
	victimW.mu.Lock()
	defer victimW.mu.Unlock()
	require.False(t, victimW.last.After(time.Now()), "the cut deadline is the last one set on the victim")
}

func TestChannelLimit_PendingPoolKeepsUpstreamLimitsAndRanks(t *testing.T) {
	l := newChannelLimiter(transport.ChannelLimitConfig{}.WithDefaults(), time.Now)
	ctx := context.Background()
	require.Equal(t, 512, l.maxPendingPerPeer)
	require.Equal(t, 2048, l.maxPendingTotal)

	var evicted []string
	note := func(name string) func() { return func() { evicted = append(evicted, name) } }
	var tickets []*pendingTicket
	for i := 0; i < maxPendingChatsPerPeer; i++ {
		tk, err := l.acquirePendingChat(ctx, "gonka1coldowner", laneStranger, note(fmt.Sprintf("cold-%d", i)))
		require.NoError(t, err, "an owner the child does not know yet keeps the upstream burst (%d)", i)
		tickets = append(tickets, tk)
	}
	_, err := l.acquirePendingChat(ctx, "gonka1coldowner", laneOwner, nil)
	require.Error(t, err, "the per-signer cap spans both ranks")

	l.maxPendingTotal = maxPendingChatsPerPeer
	_, err = l.acquirePendingChat(ctx, "gonka1stranger", laneStranger, nil)
	require.Error(t, err, "a stranger never cuts anyone")
	o1, err := l.acquirePendingChat(ctx, "gonka1owner", laneOwner, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"cold-0"}, evicted, "the oldest stranger goes first")

	l.maxPendingTotal = 1
	for _, tk := range tickets {
		l.releasePendingChat(tk)
	}
	_, err = l.acquirePendingChat(ctx, "gonka1owner2", laneOwner, nil)
	require.Error(t, err, "a pool full of proven owners refuses another owner")
	l.releasePendingChat(o1)
	l.releasePendingChat(o1)
	p, _ := chatCounts(l)
	require.Zero(t, p, "released and cut tickets release once")
}

func TestChat_CutIsVisibleBeforeTheCallbackRuns(t *testing.T) {
	ctx := context.Background()
	l := newChannelLimiter(transport.ChannelLimitConfig{}.WithDefaults(), time.Now)
	l.maxPendingTotal = 1
	victim := &chatGate{auth: &PeerAuthHandler{limiter: l}, peer: "gonka1a"}
	entered := make(chan struct{})
	hold := make(chan struct{})
	tk, err := l.acquirePendingChat(ctx, "gonka1a", laneStranger, func() {
		close(entered)
		<-hold
	})
	require.NoError(t, err)
	victim.ticket, victim.pending = tk, true
	gctx := withChatGate(ctx, victim)
	require.NoError(t, chatEnvelopeRead(gctx))

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = l.acquirePendingChat(ctx, "gonka1owner", laneOwner, nil)
	}()
	<-entered
	err = chatCutError(gctx, permissionDenied("lookup failed"))
	requireResourceExhausted(t, err, "too many pending chats")
	close(hold)
	<-done
}

func TestChat_CutChatCountsOnceAsPreempted(t *testing.T) {
	ctx := context.Background()
	l := newChannelLimiter(transport.ChannelLimitConfig{}.WithDefaults(), time.Now)
	l.maxPendingTotal = 1
	victim := &chatGate{auth: &PeerAuthHandler{limiter: l}, peer: "gonka1a", deadline: time.Now().Add(-time.Second)}
	tk, err := l.acquirePendingChat(ctx, "gonka1a", laneStranger, nil)
	require.NoError(t, err)
	victim.ticket, victim.pending = tk, true
	preempted := observability.PeerRPCChatDroppedForTest(observability.PeerRPCChatDroppedPreempted)
	timeout := observability.PeerRPCChatDroppedForTest(observability.PeerRPCChatDroppedReadTimeout)
	p0, r0 := promtest.ToFloat64(preempted), promtest.ToFloat64(timeout)
	_, err = l.acquirePendingChat(ctx, "gonka1owner", laneOwner, nil)
	require.NoError(t, err)
	victim.finish()
	require.Equal(t, 1.0, promtest.ToFloat64(preempted)-p0)
	require.Zero(t, promtest.ToFloat64(timeout)-r0, "a cut Chat past its read deadline is not also a read timeout")
}
