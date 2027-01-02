package peerload

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"golang.org/x/time/rate"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/internal/leakcheck"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func cannedResponse(request *http.Request, status int, header http.Header, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(body)), Request: request}
}

// Test flow:
//  1. Link to a peer that answers every poll with the same valid envelope.
//  2. Poll twice.
//  3. Assert the first is accepted and the second refused as a replay.
func TestPollRefusesAReplayedEnvelope(t *testing.T) {
	clock := newFakeClock()
	registry := newFakeRegistry()
	plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), clock.now)
	id := PeerID{Address: secondAddress, Instance: "other"}
	encoded := peerEnvelope{Topic: loadTopicName, TopicVersion: loadTopicVersion, Origin: id.Address, Instance: id.Instance, Seq: 7, IssuedAtMS: clock.now().UnixMilli()}.marshal()
	link := plugin.poller.newLink(peerInstance{ID: id, Endpoint: "https://other.example:8443"})
	link.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return cannedResponse(request, http.StatusOK, http.Header{}, encoded), nil
	})

	if err := plugin.poller.poll(context.Background(), link, plugin.topic); err != nil {
		t.Fatalf("first poll = %v", err)
	}
	if err := plugin.poller.poll(context.Background(), link, plugin.topic); !errors.Is(err, errReplay) {
		t.Fatalf("second poll = %v, want errReplay", err)
	}
}

// Test flow:
//  1. Link to a peer that answers with a redirect.
//  2. Poll.
//  3. Assert one request was sent and the poll failed on the status.
func TestPollDoesNotFollowARedirect(t *testing.T) {
	registry := newFakeRegistry()
	plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), newFakeClock().now)
	link := plugin.poller.newLink(peerInstance{ID: PeerID{Address: secondAddress, Instance: "other"}, Endpoint: "https://other.example:8443"})
	requests := 0
	link.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		return cannedResponse(request, http.StatusFound, http.Header{"Location": {"https://internal.example:8443/"}}, nil), nil
	})

	err := plugin.poller.poll(context.Background(), link, plugin.topic)

	if err == nil || !strings.Contains(err.Error(), "status 302") {
		t.Fatalf("poll = %v, want the 302 status", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

// Test flow:
//  1. Register one peer declaring only another topic and one declaring the load topic at another version, and one declaring it at this version.
//  2. Run one poll round with a recording dialler.
//  3. Assert only the last was dialled.
func TestRoundPollsOnlyPeersDeclaringTheTopic(t *testing.T) {
	registry := newFakeRegistry()
	plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), newFakeClock().now)
	entryWith := func(instance, endpoint string, topics ...string) chain.RegistryInstance {
		entry := registryEntry(instance, newIdentity(t, PeerID{Address: secondAddress, Instance: instance}), endpoint)
		entry.Topics = topics
		return entry
	}
	registry.put(secondAddress, entryWith("other-topic", "https://other-topic.example:8443", "other@1"))
	registry.put(secondAddress, entryWith("other-version", "https://other-version.example:8443", "load@2"))
	registry.put(secondAddress, entryWith("declares", "https://declares.example:8443", "load@1"))
	var mu sync.Mutex
	var dialled []string
	plugin.poller.dial = func(_ context.Context, _, address string) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		dialled = append(dialled, address)
		return nil, errors.New("no dial")
	}
	plugin.ObserveChain([]string{secondAddress}, testHeight)
	plugin.refreshRegistry(context.Background())

	plugin.pollPeers(context.Background())

	if len(dialled) != 1 || dialled[0] != "declares.example:8443" {
		t.Fatalf("dialled %v, want only declares.example:8443", dialled)
	}
}

// Test flow:
//  1. Link to a peer and store a snapshot of it.
//  2. Change its key, its endpoint or its protocol on chain, and refresh.
//  3. Assert the link was replaced and the snapshot forgotten.
func TestChangedEntryReplacesTheLink(t *testing.T) {
	id := PeerID{Address: secondAddress, Instance: "other"}
	for name, change := range map[string]func(t *testing.T, entry *chain.RegistryInstance){
		"key": func(t *testing.T, entry *chain.RegistryInstance) {
			*entry = registryEntry(id.Instance, newIdentity(t, id), entry.Endpoint)
		},
		"endpoint": func(_ *testing.T, entry *chain.RegistryInstance) { entry.Endpoint = "https://moved.example:8443" },
		"protocol": func(_ *testing.T, entry *chain.RegistryInstance) { entry.Protocol = protocolVersion + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			registry := newFakeRegistry()
			clock := newFakeClock()
			plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), clock.now)
			entry := registryEntry(id.Instance, newIdentity(t, id), "https://other.example:8443")
			registry.put(secondAddress, entry)
			plugin.ObserveChain([]string{secondAddress}, testHeight)
			plugin.refreshRegistry(context.Background())
			link := plugin.poller.links[id]
			if link == nil {
				t.Fatal("no link after the first refresh")
			}
			plugin.view.Store(id, hostRow(1, 0), clock.now().UnixMilli())

			change(t, &entry)
			registry.put(secondAddress, entry)
			plugin.refreshRegistry(context.Background())

			if plugin.poller.links[id] == link {
				t.Fatal("the link survived the changed entry")
			}
			if _, kept := plugin.view.LastSeenSeconds()[id]; kept {
				t.Fatal("the snapshot survived the changed entry")
			}
		})
	}
}

// Test flow:
//  1. Start a listener whose allowlist leaves out the dialling address, and link the dialling instance to it over real TLS 1.3.
//  2. Poll, so the dialling side finishes its handshake and the listener then refuses its certificate.
//  3. Assert neither side counts accepted, the listener counts not_allowed, the poll failure is reported, and no snapshot arrives.
func TestPollDoesNotCountAHandshakeTheListenerRefused(t *testing.T) {
	registry := newFakeRegistry()
	clock := newFakeClock()
	listening := newLoopbackInstance(t, PeerID{Address: secondAddress, Instance: "listening"}, registry, clock, oneHostLoad(1), fixedWindows(1000, 100))
	dialling := newLoopbackInstance(t, PeerID{Address: firstAddress, Instance: "dialling"}, registry, clock, oneHostLoad(1), fixedWindows(1000, 100))
	t.Cleanup(func() { _ = dialling.listener.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		listening.plugin.Wait()
	})
	allowlist := []string{secondAddress}
	listening.plugin.ObserveChain(allowlist, testHeight)
	if err := listening.plugin.Start(ctx); err != nil {
		t.Fatal(err)
	}
	listening.plugin.refreshRegistry(ctx)
	dialling.plugin.ObserveChain(allowlist, testHeight)
	dialling.plugin.refreshRegistry(ctx)

	dialling.plugin.pollPeers(ctx)

	if got := dialling.dialer.count(listening.address); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}
	if got := dialling.plugin.HandshakeCounts()[HandshakeAccepted]; got != 0 {
		t.Errorf("dialling accepted = %d, want 0 for a refused certificate", got)
	}
	if got := listening.plugin.HandshakeCounts()[HandshakeAccepted]; got != 0 {
		t.Errorf("listening accepted = %d, want 0", got)
	}
	if got := listening.plugin.HandshakeCounts()[HandshakeNotAllowed]; got != 1 {
		t.Errorf("listening not_allowed = %d, want 1", got)
	}
	if len(dialling.failures.messages) != 1 {
		t.Errorf("reported failures = %v, want one", dialling.failures.messages)
	}
	if seen := dialling.plugin.View().LastSeenSeconds(); len(seen) != 0 {
		t.Errorf("last seen = %v, want none", seen)
	}
}

// Test flow:
//  1. Register one peer that declares the load topic and close the poller.
//  2. Run a registry refresh and a poll round, the way the loops still may after the context ends.
//  3. Assert nothing was dialled.
func TestClosedPollerLinksNoPeerAgain(t *testing.T) {
	registry := newFakeRegistry()
	plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), newFakeClock().now)
	registry.put(secondAddress, registryEntry("other", newIdentity(t, PeerID{Address: secondAddress, Instance: "other"}), "https://other.example:8443"))
	dials := 0
	plugin.poller.dial = func(context.Context, string, string) (net.Conn, error) {
		dials++
		return nil, errors.New("no dial")
	}
	plugin.ObserveChain([]string{secondAddress}, testHeight)
	plugin.poller.Close()

	plugin.refreshRegistry(context.Background())
	plugin.pollPeers(context.Background())

	if dials != 0 {
		t.Fatalf("dials = %d after the poller closed, want 0", dials)
	}
}

// Test flow:
//  1. Link to a peer whose listener accepts connections and never answers the handshake, and assert the link's default is pollRequestTimeout before shortening it.
//  2. Poll three rounds and assert each reports a failed poll.
//  3. Assert the listener sees every poller-side connection closed and the poller's goroutines are gone.
func TestPollRoundsAgainstASilentPeerLeaveNoConnectionOrGoroutine(t *testing.T) {
	const (
		rounds = pollFailureLogBurst
		bound  = 10 * time.Second
	)
	defer leakcheck.VerifyNoneStarted(t)()
	synctest.Test(t, func(t *testing.T) {
		silent := newMemoryListener()
		defer func() { _ = silent.Close() }()
		registry := newFakeRegistry()
		plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), time.Now)
		id := PeerID{Address: secondAddress, Instance: "silent"}
		registry.put(secondAddress, registryEntry(id.Instance, newIdentity(t, id), peerEndpoint))
		plugin.poller.dial = silent.dial
		failures := &failureLog{}
		plugin.poller.report = failures.report
		plugin.ObserveChain([]string{secondAddress}, testHeight)
		plugin.refreshRegistry(t.Context())
		link := plugin.poller.links[id]
		if link == nil {
			t.Fatal("no link after the refresh")
		}
		if link.transport.TLSHandshakeTimeout != pollRequestTimeout {
			t.Fatalf("TLSHandshakeTimeout = %v, want %v", link.transport.TLSHandshakeTimeout, pollRequestTimeout)
		}
		link.transport.TLSHandshakeTimeout = pollRequestTimeout / 2

		for range rounds {
			plugin.pollPeers(t.Context())
		}

		if len(failures.messages) != rounds {
			t.Fatalf("reported failures = %v, want %d", failures.messages, rounds)
		}
		for range rounds {
			accepted, err := silent.Accept()
			if err != nil {
				t.Fatalf("Accept() = %v, want a connection from each round", err)
			}
			if err := accepted.SetReadDeadline(time.Now().Add(bound)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, accepted); errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("the poller kept its side of the connection open for %v", bound)
			}
			_ = accepted.Close()
		}
	})
}

type connCount struct{ accepted, open atomic.Int64 }

type countedConn struct {
	net.Conn
	once  sync.Once
	count *connCount
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.count.open.Add(-1) })
	return c.Conn.Close()
}

type countedListener struct {
	*memoryListener
	count *connCount
}

func (l countedListener) Accept() (net.Conn, error) {
	conn, err := l.memoryListener.Accept()
	if err != nil {
		return nil, err
	}
	l.count.accepted.Add(1)
	l.count.open.Add(1)
	return &countedConn{Conn: conn, count: l.count}, nil
}

func listenCounted() (countedListener, *connCount) {
	count := &connCount{}
	return countedListener{memoryListener: newMemoryListener(), count: count}, count
}

func peerTLSConfig(peer transportIdentity) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{peer.Certificate}, NextProtos: []string{http2Protocol}}
}

func servePeer(t *testing.T, listener net.Listener, peer transportIdentity, converse func(io.ReadWriter)) {
	t.Helper()
	var serving sync.WaitGroup
	var mu sync.Mutex
	var held []net.Conn
	serving.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
			serving.Go(func() {
				secured := tls.Server(conn, peerTLSConfig(peer))
				if secured.Handshake() == nil {
					converse(secured)
				}
				_ = secured.Close()
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		for _, conn := range held {
			_ = conn.Close()
		}
		mu.Unlock()
		serving.Wait()
	})
}

func stall(connection io.ReadWriter) { _, _ = io.Copy(io.Discard, connection) }

func answerLoadPolls(id PeerID, sequence *atomic.Uint64) func(io.ReadWriter) {
	return func(connection io.ReadWriter) {
		preface := make([]byte, len(http2.ClientPreface))
		if _, err := io.ReadFull(connection, preface); err != nil {
			return
		}
		framer := http2.NewFramer(connection, connection)
		if framer.WriteSettings() != nil {
			return
		}
		for {
			frame, err := framer.ReadFrame()
			if err != nil {
				return
			}
			switch received := frame.(type) {
			case *http2.SettingsFrame:
				if !received.IsAck() && framer.WriteSettingsAck() != nil {
					return
				}
			case *http2.PingFrame:
				if !received.IsAck() && framer.WritePing(true, received.Data) != nil {
					return
				}
			case *http2.HeadersFrame:
				var block bytes.Buffer
				if hpack.NewEncoder(&block).WriteField(hpack.HeaderField{Name: ":status", Value: "200"}) != nil {
					return
				}
				body := peerEnvelope{Topic: loadTopicName, TopicVersion: loadTopicVersion, Origin: id.Address, Instance: id.Instance, Seq: sequence.Add(1), IssuedAtMS: time.Now().UnixMilli()}.marshal()
				if framer.WriteHeaders(http2.HeadersFrameParam{StreamID: received.StreamID, BlockFragment: block.Bytes(), EndHeaders: true}) != nil || framer.WriteData(received.StreamID, true, body) != nil {
					return
				}
			}
		}
	}
}

func linkToPeer(t *testing.T, dial DialFunc, peer transportIdentity, id PeerID, now func() time.Time) (*Plugin, *peerLink, *failureLog) {
	t.Helper()
	registry := newFakeRegistry()
	plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), now)
	registry.put(secondAddress, registryEntry(id.Instance, peer, peerEndpoint))
	plugin.poller.dial = dial
	failures := &failureLog{}
	plugin.poller.report = failures.report
	plugin.ObserveChain([]string{secondAddress}, testHeight)
	plugin.refreshRegistry(t.Context())
	link := plugin.poller.links[id]
	if link == nil {
		t.Fatal("no link after the refresh")
	}
	t.Cleanup(plugin.poller.Close)
	return plugin, link, failures
}

// Test flow:
//  1. Link to a peer that completes the TLS handshake and then never answers, and assert the link pings an idle connection and gives up on an unanswered ping at pollRequestTimeout.
//  2. Shorten the request timeout and the ping timeouts, lift the failure log's allowance so every round reports, then poll enough rounds for the unfixed transport to dial past its stream limit.
//  3. Wait out the ping timeouts and assert every connection the poller opened is closed by the peer's side, so none stays open.
func TestPollRoundsAgainstAPeerThatStallsAfterTheHandshakeLeaveNoOpenConnection(t *testing.T) {
	const (
		rounds       = 300
		pingTimeout  = 50 * time.Millisecond
		requestLimit = 5 * time.Millisecond
	)
	defer leakcheck.VerifyNoneStarted(t)()
	synctest.Test(t, func(t *testing.T) {
		listener, count := listenCounted()
		id := PeerID{Address: secondAddress, Instance: "stalled"}
		peer := newIdentity(t, id)
		servePeer(t, listener, peer, stall)
		plugin, link, failures := linkToPeer(t, listener.dial, peer, id, time.Now)
		if link.transport.HTTP2 == nil || link.transport.HTTP2.SendPingTimeout != pollRequestTimeout || link.transport.HTTP2.PingTimeout != pollRequestTimeout {
			t.Fatalf("HTTP2 = %+v, want SendPingTimeout and PingTimeout of %v", link.transport.HTTP2, pollRequestTimeout)
		}
		link.transport.HTTP2.SendPingTimeout = pingTimeout
		link.transport.HTTP2.PingTimeout = pingTimeout
		link.client.Timeout = requestLimit
		link.failureLogAllowance = rate.NewLimiter(rate.Inf, 1)

		for range rounds {
			plugin.pollPeers(t.Context())
		}
		time.Sleep(2*pingTimeout + requestLimit)
		synctest.Wait()

		if len(failures.messages) != rounds {
			t.Fatalf("reported failures = %d, want %d", len(failures.messages), rounds)
		}
		if got := count.open.Load(); got != 0 {
			t.Fatalf("open connections = %d of %d accepted after the ping timeouts, want 0", got, count.accepted.Load())
		}
	})
}

// Test flow:
//  1. Link to a healthy peer that answers every poll with a fresh envelope over HTTP/2.
//  2. Shorten the ping interval and the ping timeout so idle pings go out between polls and an unanswered one closes the connection, and poll ten rounds with a pause in between.
//  3. Assert every poll succeeded and the peer saw exactly one connection, still open.
func TestPollRoundsAgainstAHealthyPeerReuseOneConnection(t *testing.T) {
	const (
		rounds       = 10
		pingInterval = 20 * time.Millisecond
		pause        = 30 * time.Millisecond
	)
	defer leakcheck.VerifyNoneStarted(t)()
	synctest.Test(t, func(t *testing.T) {
		listener, count := listenCounted()
		id := PeerID{Address: secondAddress, Instance: "healthy"}
		peer := newIdentity(t, id)
		var sequence atomic.Uint64
		servePeer(t, listener, peer, answerLoadPolls(id, &sequence))
		plugin, link, failures := linkToPeer(t, listener.dial, peer, id, time.Now)
		link.transport.HTTP2.SendPingTimeout = pingInterval
		link.transport.HTTP2.PingTimeout = pingInterval

		for range rounds {
			plugin.pollPeers(t.Context())
			time.Sleep(pause)
		}

		if len(failures.messages) != 0 {
			t.Fatalf("reported failures = %v, want none", failures.messages)
		}
		if got := count.accepted.Load(); got != 1 {
			t.Fatalf("connections accepted = %d, want 1", got)
		}
		if got := count.open.Load(); got != 1 {
			t.Fatalf("connections open = %d, want 1", got)
		}
	})
}

// Test flow:
//  1. Link to two peers that fail every poll, under a clock the test moves.
//  2. Poll more rounds than the allowance's burst and assert each peer reported exactly the burst, each its own.
//  3. Move the clock one interval and assert each peer reported one more.
//  4. Let one peer answer once and assert its snapshot is stored, then fail it again past a full refill and assert it reported a burst's worth again.
func TestPollFailuresAreReportedWithinAnAllowancePerPeer(t *testing.T) {
	const rounds = pollFailureLogBurst + 4
	registry := newFakeRegistry()
	clock := newFakeClock()
	plugin := newTestPlugin(t, registry, registry.registrar(firstAddress), clock.now)
	first := PeerID{Address: secondAddress, Instance: "first"}
	second := PeerID{Address: thirdAddress, Instance: "second"}
	registry.put(secondAddress, registryEntry(first.Instance, newIdentity(t, first), "https://first.example:8443"))
	registry.put(thirdAddress, registryEntry(second.Instance, newIdentity(t, second), "https://second.example:8443"))
	failures := &failureLog{}
	plugin.poller.report = failures.report
	plugin.ObserveChain([]string{secondAddress, thirdAddress}, testHeight)
	plugin.refreshRegistry(t.Context())
	reportedFor := func(id PeerID) int {
		failures.mu.Lock()
		defer failures.mu.Unlock()
		reported := 0
		for _, err := range failures.messages {
			if strings.Contains(err.Error(), "peer "+id.String()) {
				reported++
			}
		}
		return reported
	}

	for range rounds {
		plugin.pollPeers(t.Context())
	}
	for _, id := range []PeerID{first, second} {
		if got := reportedFor(id); got != pollFailureLogBurst {
			t.Fatalf("reported failures of %s = %d over %d rounds, want the burst of %d", id, got, rounds, pollFailureLogBurst)
		}
	}

	clock.advance(pollFailureLogInterval)
	plugin.pollPeers(t.Context())
	plugin.pollPeers(t.Context())
	for _, id := range []PeerID{first, second} {
		if got := reportedFor(id); got != pollFailureLogBurst+1 {
			t.Fatalf("reported failures of %s = %d after one interval, want %d", id, got, pollFailureLogBurst+1)
		}
	}

	link := plugin.poller.links[first]
	link.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		envelope := peerEnvelope{Topic: loadTopicName, TopicVersion: loadTopicVersion, Origin: first.Address, Instance: first.Instance, Seq: 1, IssuedAtMS: clock.now().UnixMilli()}
		return cannedResponse(request, http.StatusOK, http.Header{}, envelope.marshal()), nil
	})
	plugin.pollPeers(t.Context())
	if _, seen := plugin.view.LastSeenSeconds()[first]; !seen {
		t.Fatal("the answering peer left no snapshot")
	}
	link.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("no route") })
	clock.advance(pollFailureLogBurst * pollFailureLogInterval)
	for range rounds {
		plugin.pollPeers(t.Context())
	}
	if got := reportedFor(first); got != pollFailureLogBurst+1+pollFailureLogBurst {
		t.Fatalf("reported failures of %s after a full refill = %d, want %d", first, got, pollFailureLogBurst+1+pollFailureLogBurst)
	}
}
